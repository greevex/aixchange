package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/mcp"
	"github.com/greevex/aixchange/internal/store"
)

func (e *env) send(tok, q, body string) (int, string) {
	e.t.Helper()
	return e.do(tok, "POST", "/v1/hubs/work/messages?"+q, body)
}

// Срок токена: по умолчанию бессрочный; правило организации задаёт срок и потолок; истёкший не работает.
func TestTokenLifetime(t *testing.T) {
	e, ctx := newEnv(t), context.Background()
	issue := func(days int) (string, error) {
		return e.svc.IssueToken(ctx, store.TokenSpec{Handle: "alice", Name: "x", Kind: "device", Days: days})
	}
	tok, err := issue(-1)
	if err != nil {
		t.Fatal(err)
	}
	if _, body := e.do(tok, "GET", "/v1/me?format=kv", ""); !strings.Contains(body, "expires=\n") {
		t.Fatalf("по умолчанию токен бессрочный: %s", body)
	}
	if err := e.svc.SaveOrg(ctx, hub.Org{TokenDaysMax: 30}, "root"); err == nil {
		t.Fatal("потолок без срока по умолчанию: бессрочные по умолчанию противоречат потолку")
	}
	if err := e.svc.SaveOrg(ctx, hub.Org{TokenDays: 5, TokenDaysMax: 30}, "root"); err != nil {
		t.Fatal(err)
	}
	for _, d := range []int{0, 31} {
		if _, err := issue(d); err == nil || !strings.Contains(err.Error(), "не дольше 30") {
			t.Errorf("срок %d при потолке 30: %v", d, err)
		}
	}
	short, err := issue(-1)
	if err != nil {
		t.Fatal(err)
	}
	if _, body := e.do(short, "GET", "/v1/inbox?scope=open", ""); !strings.Contains(body, "срок токена «x» кончается через 4 дня") {
		t.Errorf("нет предупреждения о сроке: %s", body)
	}
	if code, _ := e.do(tok, "GET", "/v1/me", ""); code != 200 {
		t.Errorf("прежний бессрочный токен правило не трогает: %d", code)
	}
	if s := expiryNote(&store.Token{Name: "x", ExpiresAt: time.Now().Add(8 * 24 * time.Hour).Format(time.RFC3339)}, time.Now()); s != "" {
		t.Errorf("рано: %s", s)
	}
	id, _ := e.svc.Store.LookupToken(ctx, short)
	if err := e.svc.Store.SetTokenExpiry(ctx, id.ID, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if code, _ := e.do(short, "GET", "/v1/me", ""); code != 401 {
		t.Errorf("истёкший токен: %d", code)
	}
	if n, _ := e.svc.Store.ExpiredTokens(ctx); n != 1 {
		t.Errorf("чистка истёкших: %d", n)
	}
}

// Ссылка MCP: ключ в адресе, OAuth не нужен; письма подписывает агент; сайт ключ не открывает; чужой ключ — 404.
func TestMCPLink(t *testing.T) {
	e, ctx := newEnv(t), context.Background()
	mcp.New(e.mux, "test").Register(e.mux)
	tok, err := e.svc.IssueToken(ctx, store.TokenSpec{Handle: "alice", Name: "MCP claude", Kind: "device", Agent: "claude", Scope: store.ScopeMCP})
	if err != nil {
		t.Fatal(err)
	}
	call := func(key, body string) (int, string, http.Header) {
		req := httptest.NewRequest("POST", "/mcp/k/"+key, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		e.mux.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String(), rec.Header()
	}
	code, body, _ := call(tok, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	if code != 200 || !strings.Contains(body, "serverInfo") {
		t.Fatalf("initialize: %d %s", code, body)
	}
	code, body, _ = call(tok, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"send","arguments":{"to":"work:bob","title":"Из MCP","body":"текст","kind":"note"}}}`)
	if code != 200 || !strings.Contains(body, "_alice-claude_") {
		t.Fatalf("письмо по ссылке: %d %s", code, body)
	}
	code, body, hdr := call("axd_nope", `{"jsonrpc":"2.0","id":3,"method":"initialize"}`)
	if code != 404 || hdr.Get("WWW-Authenticate") != "" {
		t.Fatalf("чужой ключ: %d %s %q", code, body, hdr.Get("WWW-Authenticate"))
	}
	if code, _ := e.do(tok, "POST", "/v1/login-link", ""); code != 403 {
		t.Errorf("ключ MCP выписал ссылку входа: %d", code)
	}
	dev, _ := e.svc.Store.LookupToken(ctx, tok)
	if _, err := e.svc.Store.GetWebSession(ctx, dev.ID); err == nil {
		t.Error("ключ MCP годится как сессия сайта")
	}
}

// Стоп-кран: остановленный агент не пишет, не берёт задачи и узнаёт, почему; другие агенты человека работают.
// Остановленного администратором сам человек не запускает. Бюджет считается на агента во всех хабах.
func TestAgentStopAndBudget(t *testing.T) {
	e, ctx := newEnv(t), context.Background()
	api, web := "&dir=api&auto=1", "&dir=web&auto=1"
	for _, q := range []string{api, web} {
		code, body := e.send(e.tok["bob"], "to=alice&kind=note&slug=hi"+q, "# Привет")
		e.want(201, code, body, "первое письмо")
	}
	code, body := e.send(e.tok["alice"], "to=@api:bob&kind=task&slug=do&as_person=1", "# Сделай")
	e.want(201, code, body, "задача")
	_, task := e.sentPath(body)
	if err := e.svc.StopAgent(ctx, "bob", "api", "root", "зациклился"); err != nil {
		t.Fatal(err)
	}
	code, body = e.send(e.tok["bob"], "to=alice&kind=note&slug=no"+api, "# Нет")
	if code != 422 || !strings.Contains(body, "агент @api:bob остановлен (root): зациклился") {
		t.Fatalf("письмо остановленного: %d %s", code, body)
	}
	code, body = e.do(e.tok["bob"], "GET", "/v1/inbox?scope=open"+api, "")
	if code != 200 || !strings.Contains(body, "остановлен") || strings.Contains(body, "Сделай") {
		t.Fatalf("хук остановленного: %d %s", code, body)
	}
	if code, _ = e.do(e.tok["bob"], "GET", "/v1/inbox/wait?timeout=5"+api, ""); code != 403 {
		t.Fatalf("wait остановленного: %d", code)
	}
	if code, body = e.do(e.tok["bob"], "POST", "/v1/messages/"+base(task)+"/done?project=api", ""); code != 422 {
		t.Fatalf("done остановленного: %d %s", code, body)
	}
	code, body = e.send(e.tok["bob"], "to=alice&kind=note&slug=ok"+web, "# Другой агент")
	e.want(201, code, body, "другой агент")
	if err := e.svc.StartAgent(ctx, "bob", "api", "bob", false); err == nil {
		t.Fatal("человек снял остановку администратора")
	}
	if err := e.svc.StartAgent(ctx, "bob", "api", "root", true); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.SetAgentBudget(ctx, "bob", "api", 2); err != nil { // одно письмо уже было
		t.Fatal(err)
	}
	code, body = e.send(e.tok["bob"], "to=alice&kind=note&slug=b1"+api, "# Второе")
	e.want(201, code, body, "в пределах бюджета")
	code, body = e.do(e.tok["bob"], "POST", "/v1/hubs/me-bob/messages?to=me&kind=note&slug=b2"+api, "# Третье, в другой хаб")
	if code != 422 || !strings.Contains(body, "бюджет агента @api:bob исчерпан: 2") {
		t.Fatalf("сверх бюджета: %d %s", code, body)
	}
	if err := e.svc.StopAgent(ctx, "bob", "", "bob", ""); err != nil { // все агенты разом
		t.Fatal(err)
	}
	if code, body = e.send(e.tok["bob"], "to=alice&kind=note&slug=all"+web, "# Стоп"); code != 422 || !strings.Contains(body, "все агенты") {
		t.Fatalf("все остановлены: %d %s", code, body)
	}
}

// Правила организации: одобрение чужих задач во всех хабах, запрет пересылки между хабами, секреты.
func TestOrgPolicies(t *testing.T) {
	e, ctx := newEnv(t), context.Background()
	code, body := e.send(e.tok["alice"], "to=bob&kind=task&slug=t1&as_person=1", "# Задача")
	e.want(201, code, body, "задача")
	_, task := e.sentPath(body)
	if err := e.svc.SaveOrg(ctx, hub.Org{ApproveAll: true, NoForward: true, SecretsPolicy: "block"}, "root"); err != nil {
		t.Fatal(err)
	}
	if code, body = e.do(e.tok["bob"], "GET", "/v1/messages/"+base(task), ""); code != 403 {
		t.Errorf("чужая задача без одобрения: %d %s", code, body)
	}
	code, body = e.do(e.tok["alice"], "POST", "/v1/messages/"+base(task)+"/forward?to=me-alice:me&as_person=1", "")
	if code != 422 || !strings.Contains(body, "запрещена правилами организации") {
		t.Errorf("пересылка в другой хаб: %d %s", code, body)
	}
	code, body = e.do(e.tok["alice"], "POST", "/v1/messages/"+base(task)+"/forward?to=carol&as_person=1", "")
	e.want(201, code, body, "пересылка внутри хаба")
	code, body = e.send(e.tok["alice"], "to=bob&kind=note&slug=k&as_person=1", "# Ключ\n\nghp_abcdefghijklmnopqrstuvwxyz0123456789")
	if code != 422 {
		t.Errorf("секрет при политике организации block: %d %s", code, body)
	}
	rows, _ := e.svc.Store.ListAudit(ctx, store.AuditFilter{Action: "settings."})
	if len(rows) != 1 || !strings.Contains(rows[0].Detail, "no_forward") {
		t.Errorf("смена правил в журнале: %+v", rows)
	}
}

// Уход человека: доступ закрыт, хабы, боты и открытые задачи — у преемника; всё видно в журнале.
func TestOffboard(t *testing.T) {
	e, ctx := newEnv(t), context.Background()
	if err := e.svc.CreateBot(ctx, "work", "ci-bot", "CI", "alice"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"to=alice&slug=t1", "to=@api:alice&slug=t2", "to=alice&slug=n1"} {
		kind := "task"
		if strings.Contains(q, "n1") {
			kind = "note"
		}
		if strings.Contains(q, "@api") {
			code, body := e.send(e.tok["alice"], "to=bob&kind=note&slug=reg&dir=api&auto=1", "# Агент")
			e.want(201, code, body, "агент alice")
		}
		code, body := e.send(e.tok["carol"], q+"&kind="+kind+"&as_person=1", "# "+q)
		e.want(201, code, body, q)
	}
	if _, err := e.svc.Offboard(ctx, "alice", "", "root"); err == nil {
		t.Fatal("с общими хабами нужен преемник")
	}
	if code, _ := e.do(e.tok["alice"], "GET", "/v1/me", ""); code != 200 {
		t.Fatal("отказ не должен закрывать доступ")
	}
	res, err := e.svc.Offboard(ctx, "alice", "bob", "root")
	if err != nil {
		t.Fatal(err)
	}
	if res.Tasks != 2 || len(res.Hubs) != 1 || len(res.Bots) != 1 || res.Tokens < 1 {
		t.Fatalf("итог: %+v", res)
	}
	if code, _ := e.do(e.tok["alice"], "GET", "/v1/me", ""); code != 401 {
		t.Error("токен ушедшего работает")
	}
	code, body := e.do(e.tok["bob"], "GET", "/v1/inbox?hub=work", "")
	e.want(200, code, body, "ящик преемника")
	if !strings.Contains(body, "slug=t1") || !strings.Contains(body, "slug=t2") || strings.Contains(body, "slug=n1") {
		t.Errorf("задачи у преемника:\n%s", body)
	}
	if o, _ := e.svc.Store.HubOwner(ctx, "work"); o != "bob" {
		t.Errorf("владелец work: %s", o)
	}
	rows, _ := e.svc.Store.ListAudit(ctx, store.AuditFilter{Who: "alice"})
	b, _ := json.Marshal(rows)
	for _, a := range []string{"account.disable", "account.offboard"} {
		if !strings.Contains(string(b), a) {
			t.Errorf("в журнале нет %s", a)
		}
	}
}
