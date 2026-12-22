package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/greevex/aixchange/internal/store"
)

// Страницы организации: только администраторам сервиса; правила сохраняются, журнал показывает и выгружает
// действия, карточка человека закрывает доступ; ссылка MCP и стоп-кран — у самого человека.
func TestOrgPages(t *testing.T) {
	ctx := context.Background()
	e := newTeamEnv(t)
	alice, dave := e.login("alice"), e.login("dave")
	if err := e.st.SetAccount(ctx, "alice", "team", -1, true, false); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/admin/org", "/admin/audit", "/admin/audit.csv", "/admin/people/bob"} {
		if w := e.do("GET", p, dave, nil); w.Code != http.StatusForbidden {
			t.Errorf("%s участнику: %d", p, w.Code)
		}
	}
	c := e.csrf(alice)
	e.do("POST", "/admin/org", alice, url.Values{"csrf": {c}, "name": {"  Рога  и копыта "}, "token_days": {"90"}, "token_days_max": {"365"}, "approve_all": {"1"}, "audit_days": {"30"}})
	mustContain(t, e.flash(alice, "/admin/org"), "правила сохранены", "Рога и копыта", `value="90"`)
	if me := e.do("GET", "/me", dave, nil).Body.String(); strings.Contains(me, `<option value="0"`) || !strings.Contains(me, `<option value="90" selected`) {
		t.Error("сроки в форме не по правилам организации")
	}
	// ссылка MCP
	w := e.do("POST", "/me/mcp", dave, url.Values{"csrf": {e.csrf(dave)}, "agent": {"claude"}, "days": {"30"}})
	body := w.Body.String()
	mustContain(t, body, "/mcp/k/axd_", "@claude:dave")
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Error("страница с ключом кешируется")
	}
	if w := e.do("POST", "/me/mcp", dave, url.Values{"csrf": {e.csrf(dave)}, "agent": {"claude"}, "days": {"0"}}); w.Code != http.StatusSeeOther {
		t.Errorf("бессрочная при потолке 365: %d", w.Code)
	}
	// стоп-кран у себя
	if code, msg := e.fetch("/me/agents/ctl", dave, url.Values{"project": {"claude"}, "do": {"stop"}}); code != 200 || !strings.Contains(msg, "остановлен") {
		t.Fatalf("стоп: %d %s", code, msg)
	}
	mustContain(t, e.do("GET", "/admin/people/dave", alice, nil).Body.String(), "стоп · dave", "MCP claude")
	// уход
	e.do("POST", "/admin/people/dave/offboard", alice, url.Values{"csrf": {c}})
	mustContain(t, e.flash(alice, "/admin/people/dave"), "доступ закрыт", "отключён")
	if w := e.do("GET", "/inbox", dave, nil); w.Code != http.StatusSeeOther {
		t.Errorf("сессия ушедшего: %d", w.Code)
	}
	if e.do("POST", "/admin/people/alice/offboard", alice, url.Values{"csrf": {c}}); e.st.AccountDisabled(ctx, "alice") {
		t.Fatal("администратор уволил себя")
	}
	// журнал
	mustContain(t, e.do("GET", "/admin/audit?who=dave", alice, nil).Body.String(), "вошёл на сайт", "агент остановлен", "уход человека", "выдан токен")
	if b := e.do("GET", "/admin/audit?action=login", alice, nil).Body.String(); strings.Contains(b, "<td title=\"agent.stop\"") {
		t.Error("отбор по действию не работает")
	}
	w = e.do("GET", "/admin/audit.csv?who=dave", alice, nil)
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/csv") || !strings.Contains(w.Body.String(), "agent.stop") || strings.Contains(w.Body.String(), "axd_") {
		t.Errorf("выгрузка: %s", w.Body.String())
	}
	if rows, _ := e.st.ListAudit(ctx, store.AuditFilter{Action: "audit.export"}); len(rows) != 1 || rows[0].Actor != "alice" {
		t.Errorf("выгрузка в журнале: %+v", rows)
	}
}
