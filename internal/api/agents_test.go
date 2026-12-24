package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/store"
)

// env — сервис целиком на временном каталоге: аккаунты alice и bob с личными хабами, общий хаб work.
type env struct {
	t   *testing.T
	svc *hub.Service
	mux *http.ServeMux
	api *Handler
	tok map[string]string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "hubs"), 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dir, "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	svc := hub.NewService(st, dir, "http://test.local")
	ctx := context.Background()
	for _, h := range []string{"alice", "bob", "carol"} {
		if err := svc.Register(ctx, h, strings.ToUpper(h[:1])+h[1:], h+"@example.test"); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.CreateHub(ctx, "work", "Работа", "immutable", "alice", false); err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"bob", "carol"} {
		if err := svc.AddMember(ctx, "work", h, "member"); err != nil {
			t.Fatal(err)
		}
	}
	e := &env{t: t, svc: svc, mux: http.NewServeMux(), api: New(svc), tok: map[string]string{}}
	e.api.Register(e.mux)
	for _, h := range []string{"alice", "bob", "carol"} {
		e.tok[h] = e.token(h, "laptop", "")
	}
	return e
}

// token — токен устройства; agent != "" — привязанный к агенту.
func (e *env) token(handle, name, agent string) string {
	tok, err := e.svc.Store.CreateTokenFor(context.Background(), handle, name, "device", "", agent)
	if err != nil {
		e.t.Fatal(err)
	}
	return tok
}

// do — запрос к API текстом; hdr — пары «заголовок, значение».
func (e *env) do(tok, method, path, body string, hdr ...string) (int, string) {
	e.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "text/plain")
	req.Header.Set("X-Axc-Version", "0.6.0")
	if body != "" {
		req.Header.Set("Content-Type", "text/markdown")
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func (e *env) want(code int, got int, body string, what string) {
	e.t.Helper()
	if got != code {
		e.t.Fatalf("%s: код %d, ожидался %d\n%s", what, got, code, body)
	}
}

var reSent = regexp.MustCompile(`(?m)^(?:отправлено|переслано): (\S+):(\S+)$`)

// sentPath — «хаб», «путь» из ответа на отправку.
func (e *env) sentPath(body string) (string, string) {
	e.t.Helper()
	m := reSent.FindStringSubmatch(body)
	if m == nil {
		e.t.Fatalf("в ответе нет строки «отправлено: хаб:путь»:\n%s", body)
	}
	return m[1], m[2]
}

func base(p string) string { return p[strings.LastIndex(p, "/")+1:] }

const repoAPI = "&dir=api&repo=git%40example.test%3Ateam%2Fapi.git&auto=1"

func TestAgentSignature(t *testing.T) {
	e := newEnv(t)
	// агент в репозитории: проект и паспорт заводятся сами, письмо подписано «человек/проект»
	code, body := e.do(e.tok["alice"], "POST", "/v1/hubs/work/messages?to=bob&slug=hello&kind=task&strict=1"+repoAPI, "# Привет\n\nтекст")
	e.want(201, code, body, "письмо из репозитория")
	_, p := e.sentPath(body)
	if !strings.Contains(p, "people/bob/") || !strings.Contains(p, "_alice-api_hello.md") {
		t.Errorf("подпись агента: %s", p)
	}
	if !strings.Contains(body, "агент зарегистрирован: work:@api:alice") {
		t.Errorf("нет строки о заведённом агенте:\n%s", body)
	}
	// вне репозитория и без имени агента строгий клиент получает 400, а не письмо «от человека»
	code, body = e.do(e.tok["alice"], "POST", "/v1/hubs/work/messages?to=bob&slug=h2&kind=task&strict=1", "# Привет")
	e.want(400, code, body, "вне репозитория")
	if !strings.Contains(body, "--as-person") {
		t.Errorf("подсказка про --as-person:\n%s", body)
	}
	// подпись человеком — нарочно
	code, body = e.do(e.tok["alice"], "POST", "/v1/hubs/work/messages?to=bob&slug=h3&kind=task&as_person=1", "# Привет")
	e.want(201, code, body, "--as-person")
	if _, p := e.sentPath(body); !strings.Contains(p, "_alice_h3.md") {
		t.Errorf("подпись человека: %s", p)
	}
	// старый клиент (без strict) вне репозитория — как раньше, от человека
	code, body = e.do(e.tok["alice"], "POST", "/v1/hubs/work/messages?to=bob&slug=h4&kind=task", "# Привет")
	e.want(201, code, body, "старый клиент")
	// другой клон того же репозитория (каталог api-fork): проект находится по origin
	code, body = e.do(e.tok["alice"], "POST", "/v1/hubs/work/messages?to=bob&slug=h5&kind=note&strict=1&dir=api-fork&repo=https%3A%2F%2Fexample.test%2Fteam%2Fapi&auto=1", "# Привет")
	e.want(201, code, body, "клон с другим именем каталога")
	if _, p := e.sentPath(body); !strings.Contains(p, "_alice-api_h5.md") {
		t.Errorf("проект по origin: %s", p)
	}
	// названного проекта нет в хабе, а клиент не в репозитории — отказ с подсказкой
	code, body = e.do(e.tok["alice"], "POST", "/v1/hubs/work/messages?to=bob&slug=h6&kind=note&strict=1&project=ghost", "# Привет")
	e.want(400, code, body, "проекта нет")
	// перевод строки в поле шапки не дописывает в неё чужое поле
	code, body = e.do(e.tok["alice"], "POST", "/v1/hubs/work/messages?to=bob&slug=h7&kind=note&as_person=1&ref=x%0Adate%3A%202020-01-01T00%3A00%3A00Z", "# Привет")
	e.want(422, code, body, "перевод строки в ref")
}

func TestBoundAgentToken(t *testing.T) {
	e := newEnv(t)
	jarvis := e.token("bob", "cloud", "jarvis")
	code, body := e.do(jarvis, "GET", "/v1/me", "")
	e.want(200, code, body, "me")
	if !strings.Contains(body, "агент @jarvis:bob") {
		t.Errorf("me не называет агента:\n%s", body)
	}
	// из любого каталога, без параметров: письмо подписано агентом, паспорт заведён
	code, body = e.do(jarvis, "POST", "/v1/hubs/work/messages?to=alice&slug=report&kind=note&strict=1", "# Отчёт\n\nготово")
	e.want(201, code, body, "письмо привязанного агента")
	if _, p := e.sentPath(body); !strings.Contains(p, "_bob-jarvis_report.md") {
		t.Errorf("подпись привязанного агента: %s", p)
	}
	// чужой project в запросе привязку не обходит
	code, body = e.do(jarvis, "POST", "/v1/hubs/work/messages?to=alice&slug=r2&kind=note&project=other", "# Ещё")
	e.want(201, code, body, "project игнорируется")
	if _, p := e.sentPath(body); !strings.Contains(p, "_bob-jarvis_r2.md") {
		t.Errorf("привязка токена важнее параметра: %s", p)
	}
	code, body = e.do(jarvis, "GET", "/v1/agent", "")
	e.want(200, code, body, "agent")
	if !strings.Contains(body, "work:@jarvis:bob") {
		t.Errorf("адрес агента:\n%s", body)
	}
	// агенту пишут по адресу @jarvis:bob — он видит письмо, второй агент bob — только счётчик
	code, body = e.do(e.tok["alice"], "POST", "/v1/hubs/work/messages?to=%40jarvis%3Abob&slug=ask&kind=task&as_person=1", "# Вопрос")
	e.want(201, code, body, "письмо агенту")
	code, body = e.do(jarvis, "GET", "/v1/inbox?scope=new", "")
	e.want(200, code, body, "ящик агента")
	if !strings.Contains(body, "_alice_ask.md") || !strings.Contains(body, "@jarvis:me") {
		t.Errorf("агент не видит своё письмо:\n%s", body)
	}
}

func TestInboxPerAgent(t *testing.T) {
	e := newEnv(t)
	bob := e.tok["bob"]
	web, ops := "&dir=web&auto=1", "&dir=ops&auto=1"
	// у bob два агента на одной машине (один токен): web и ops
	for _, q := range []string{web, ops} {
		code, body := e.do(bob, "POST", "/v1/hubs/work/messages?to=alice&slug=hi&kind=note&strict=1"+q, "# Привет")
		e.want(201, code, body, "первое письмо агента")
	}
	// оба хука уже «видели» всё, что было
	e.do(bob, "GET", "/v1/inbox?scope=new"+web, "")
	e.do(bob, "GET", "/v1/inbox?scope=new"+ops, "")
	// письмо агенту web
	code, body := e.do(e.tok["alice"], "POST", "/v1/hubs/work/messages?to=%40web%3Abob&slug=for-web&kind=task&as_person=1", "# Для web")
	e.want(201, code, body, "письмо агенту web")
	// хук сессии ops видит только счётчик…
	code, body = e.do(bob, "GET", "/v1/inbox?scope=new"+ops, "")
	e.want(200, code, body, "хук ops")
	if strings.Contains(body, "for-web.md") || !strings.Contains(body, "в других проектах") {
		t.Errorf("ops должен увидеть только счётчик:\n%s", body)
	}
	// …и этим не «съедает» письмо у web
	code, body = e.do(bob, "GET", "/v1/inbox?scope=new"+web, "")
	e.want(200, code, body, "хук web")
	if !strings.Contains(body, "for-web.md") {
		t.Errorf("web не получил своё письмо после хука ops:\n%s", body)
	}
	if code, _ = e.do(bob, "GET", "/v1/inbox?scope=new"+web, ""); code != 204 {
		t.Errorf("повторный хук web должен молчать, код %d", code)
	}
	// своя запись не перепрыгивает чужое непоказанное письмо
	e.do(e.tok["alice"], "POST", "/v1/hubs/work/messages?to=%40web%3Abob&slug=second&kind=task&as_person=1", "# Второе")
	e.do(bob, "POST", "/v1/hubs/work/messages?to=alice&slug=mine&kind=note&strict=1"+web, "# Моё")
	code, body = e.do(bob, "GET", "/v1/inbox?scope=new"+web, "")
	e.want(200, code, body, "после своей записи")
	if !strings.Contains(body, "second.md") || strings.Contains(body, "_bob-web_mine.md") {
		t.Errorf("после своей записи должно прийти чужое письмо и не прийти своё:\n%s", body)
	}
	// взятая задача этого агента не будит его повторно
	code, body = e.do(e.tok["alice"], "POST", "/v1/hubs/work/messages?to=bob&slug=third&kind=task&as_person=1", "# Третье")
	e.want(201, code, body, "задача человеку")
	_, p := e.sentPath(body)
	code, body = e.do(bob, "GET", "/v1/inbox?scope=new"+web, "")
	e.want(200, code, body, "задача человеку видна агенту")
	code, body = e.do(bob, "POST", "/v1/messages/"+base(p)+"/claim?x=1"+web, "")
	e.want(200, code, body, "claim")
	if !strings.Contains(body, "взято: work:projects/web/bob/") {
		t.Errorf("claim переносит задачу агенту:\n%s", body)
	}
	if code, body = e.do(bob, "GET", "/v1/inbox?scope=new"+web, ""); code != 204 {
		t.Errorf("взятая задача не должна будить, код %d:\n%s", code, body)
	}
}

func TestReplyRules(t *testing.T) {
	e := newEnv(t)
	alice, bob := e.tok["alice"], e.tok["bob"]
	code, body := e.do(alice, "POST", "/v1/hubs/work/messages?to=bob&slug=task1&kind=task&strict=1"+repoAPI, "# Сделай\n\nописание")
	e.want(201, code, body, "задача")
	_, taskPath := e.sentPath(body)
	task := base(taskPath)
	// ответ по умолчанию — сообщение, уходит агенту-отправителю; хаб клиент не называет
	code, body = e.do(bob, "POST", "/v1/messages/"+task+"/reply?slug=re1&strict=1&dir=web&auto=1", "готово, смотри PR")
	e.want(201, code, body, "ответ")
	_, replyPath := e.sentPath(body)
	if !strings.HasPrefix(replyPath, "projects/api/alice/") {
		t.Errorf("ответ должен уйти агенту @api:alice: %s", replyPath)
	}
	code, body = e.do(alice, "GET", "/v1/messages/"+base(replyPath), "")
	e.want(200, code, body, "чтение без хаба")
	if !strings.Contains(body, "kind: note") || !strings.Contains(body, "from: bob/web") || !strings.Contains(body, "# Re: Сделай") {
		t.Errorf("ответ — заметка от агента с заголовком Re:\n%s", body)
	}
	// ответ на СВОЁ письмо идёт его получателю, а не себе
	code, body = e.do(alice, "POST", "/v1/messages/"+task+"/reply?slug=more&strict=1"+repoAPI, "уточнение")
	e.want(201, code, body, "ответ на своё письмо")
	if _, p := e.sentPath(body); !strings.HasPrefix(p, "people/bob/") {
		t.Errorf("уточнение к своей задаче должно уйти bob: %s", p)
	}
	// вне репозитория отвечает агент, которому письмо адресовано
	code, body = e.do(bob, "POST", "/v1/hubs/work/messages?to=%40api%3Aalice&slug=q&kind=note&strict=1&dir=web&auto=1", "# Вопрос")
	e.want(201, code, body, "вопрос агенту")
	_, qPath := e.sentPath(body)
	code, body = e.do(alice, "POST", "/v1/messages/"+base(qPath)+"/reply?slug=a&strict=1", "ответ")
	e.want(201, code, body, "ответ вне репозитория")
	_, aPath := e.sentPath(body)
	if !strings.Contains(aPath, "_alice-api_a.md") {
		t.Errorf("вне репозитория отвечает адресованный агент: %s", aPath)
	}
	// отправленное: задача alice/api ждёт… пока ей не ответили (ответ bob уже есть) — «ответили»
	code, body = e.do(alice, "GET", "/v1/sent?x=1"+repoAPI, "")
	e.want(200, code, body, "sent")
	if !strings.Contains(body, task) || !strings.Contains(body, "ответили") || strings.Contains(body, "_alice-api_more.md") {
		t.Errorf("sent: задача со статусом «ответили», без заметок:\n%s", body)
	}
	// закрыла — в sent её больше нет
	code, body = e.do(alice, "POST", "/v1/messages/"+task+"/done", "")
	e.want(200, code, body, "done автором")
	code, body = e.do(alice, "GET", "/v1/sent?x=1"+repoAPI, "")
	if strings.Contains(body, task) {
		t.Errorf("закрытая задача осталась в sent:\n%s", body)
	}
}

func TestReplyToPersonGoesToAgentWhoSaw(t *testing.T) {
	e := newEnv(t)
	alice, bob := e.tok["alice"], e.tok["bob"]
	web, ops := "&dir=web&auto=1", "&dir=ops&auto=1"
	for _, q := range []string{web, ops} {
		e.do(bob, "POST", "/v1/hubs/work/messages?to=alice&slug=hi&kind=note&strict=1"+q, "# Привет")
	}
	// alice пишет bob как человеку; заметку разбирает (отмечает прочитанной) агент web
	code, body := e.do(alice, "POST", "/v1/hubs/work/messages?to=bob&slug=first&kind=note&as_person=1", "# Первое")
	e.want(201, code, body, "письмо человеку")
	_, firstPath := e.sentPath(body)
	code, body = e.do(bob, "POST", "/v1/messages/"+base(firstPath)+"/seen?x=1"+web, "")
	e.want(200, code, body, "seen агентом web")
	e.do(bob, "GET", "/v1/inbox?scope=new"+web, "")
	e.do(bob, "GET", "/v1/inbox?scope=new"+ops, "")
	// продолжение треда снова приходит bob как человеку
	code, body = e.do(alice, "POST", "/v1/hubs/work/messages?to=bob&slug=followup&kind=note&as_person=1&re="+base(firstPath), "# Продолжение")
	e.want(201, code, body, "продолжение")
	code, body = e.do(bob, "GET", "/v1/inbox?scope=new"+ops, "")
	if strings.Contains(body, "followup.md") {
		t.Errorf("агент ops не видел исходное письмо и не должен получить ответ строкой:\n%s", body)
	}
	code, body = e.do(bob, "GET", "/v1/inbox?scope=new"+web, "")
	e.want(200, code, body, "хук web")
	if !strings.Contains(body, "followup.md") {
		t.Errorf("агент web видел исходное письмо и должен получить ответ:\n%s", body)
	}
	// --all показывает и агенту ops
	code, body = e.do(bob, "GET", "/v1/inbox?all=1"+ops, "")
	if !strings.Contains(body, "followup.md") {
		t.Errorf("inbox --all должен показать ответ:\n%s", body)
	}
}

func TestSendWithoutHubAndIdempotency(t *testing.T) {
	e := newEnv(t)
	alice := e.tok["alice"]
	// bob есть только в work — хаб находится по адресу
	code, body := e.do(alice, "POST", "/v1/messages?to=bob&slug=nohub&kind=note&as_person=1", "# Без хаба")
	e.want(201, code, body, "отправка без хаба")
	if h, _ := e.sentPath(body); h != "work" {
		t.Errorf("хаб по адресу: %s", h)
	}
	// all есть в обоих хабах alice: без уточнения — отказ со списком, с default_hub — в него
	code, body = e.do(alice, "POST", "/v1/messages?to=all&slug=amb&kind=note&as_person=1", "# Всем")
	e.want(409, code, body, "неоднозначный адрес")
	if !strings.Contains(body, "me-alice") || !strings.Contains(body, "work") {
		t.Errorf("в отказе должны быть оба хаба:\n%s", body)
	}
	code, body = e.do(alice, "POST", "/v1/messages?to=all&slug=amb&kind=note&as_person=1&default_hub=work", "# Всем")
	e.want(201, code, body, "all в хаб по умолчанию")
	// префикс хаба в адресе
	code, body = e.do(alice, "POST", "/v1/messages?to=me-alice%3Aall&slug=own&kind=note&as_person=1", "# Себе")
	e.want(201, code, body, "префикс хаба")
	if h, _ := e.sentPath(body); h != "me-alice" {
		t.Errorf("хаб из префикса: %s", h)
	}
	// повтор с тем же ключом — тот же результат; тот же ключ с другим письмом — отказ
	code, first := e.do(alice, "POST", "/v1/messages?to=bob&slug=idem&kind=note&as_person=1", "# Раз", "Idempotency-Key", "k1")
	e.want(201, code, first, "первый раз")
	code, body = e.do(alice, "POST", "/v1/messages?to=bob&slug=idem&kind=note&as_person=1", "# Раз", "Idempotency-Key", "k1")
	e.want(200, code, body, "повтор")
	if !strings.Contains(body, "повтор") {
		t.Errorf("повтор не назван повтором:\n%s", body)
	}
	code, body = e.do(alice, "POST", "/v1/messages?to=bob&slug=idem2&kind=note&as_person=1", "# Другое", "Idempotency-Key", "k1")
	e.want(422, code, body, "ключ с другим письмом")
	// письмо, которое начинается с линии «---», — текст, а не шапка
	code, body = e.do(alice, "POST", "/v1/messages?to=bob&slug=rule&kind=note&as_person=1", "---\nэто просто линия сверху\n---\nи текст")
	e.want(201, code, body, "тело с линией")
	_, p := e.sentPath(body)
	code, body = e.do(alice, "GET", "/v1/messages/"+base(p), "")
	if !strings.Contains(body, "это просто линия сверху") || !strings.Contains(body, "и текст") {
		t.Errorf("текст письма потерян:\n%s", body)
	}
	// два письма с одним slug в одну секунду разным адресатам — два файла, оба в индексе
	_, b1 := e.do(alice, "POST", "/v1/messages?to=bob&slug=same&kind=note&as_person=1", "# Одно")
	_, b2 := e.do(alice, "POST", "/v1/messages?to=carol&slug=same&kind=note&as_person=1", "# Другое")
	_, p1 := e.sentPath(b1)
	_, p2 := e.sentPath(b2)
	if base(p1) == base(p2) {
		t.Errorf("имена писем совпали: %s и %s", p1, p2)
	}
	if code, body = e.do(e.tok["bob"], "GET", "/v1/inbox", ""); !strings.Contains(body, base(p1)) {
		t.Errorf("bob потерял письмо из-за совпадения имён:\n%s", body)
	}
}

func TestTokenScopeAndBaseline(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	// бот состоит в двух хабах, токен выдан на один
	if err := e.svc.CreateBot(ctx, "work", "ci-bot", "CI", "alice"); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.AddMember(ctx, "me-alice", "ci-bot", "member"); err != nil {
		t.Fatal(err)
	}
	botTok, err := e.svc.Store.CreateToken(ctx, "ci-bot", "ci", "bot", "work")
	if err != nil {
		t.Fatal(err)
	}
	if code, body := e.do(botTok, "GET", "/v1/inbox?hub=me-alice", ""); code != 403 {
		t.Errorf("токен на хаб work читает me-alice: код %d\n%s", code, body)
	}
	if code, body := e.do(botTok, "GET", "/v1/search?q=x&hub=me-alice", ""); code != 403 {
		t.Errorf("поиск мимо привязки токена: код %d\n%s", code, body)
	}
	if code, body := e.do(botTok, "GET", "/v1/agent?project=api&hub=..%2F..%2Fetc", ""); code != 403 {
		t.Errorf("agent с чужим хабом: код %d\n%s", code, body)
	}
	if code, body := e.do(botTok, "GET", "/v1/hubs", ""); code != 200 || strings.Contains(body, "me-alice") {
		t.Errorf("список хабов токена на один хаб: код %d\n%s", code, body)
	}
	// новый агент не получает историю непрочитанной: заметки старше границы помечаются прочитанными один раз
	e.do(e.tok["alice"], "POST", "/v1/hubs/work/messages?to=all&slug=old&kind=note&as_person=1", "# Старое объявление")
	e.do(e.tok["alice"], "POST", "/v1/hubs/work/messages?to=all&slug=todo&kind=task&as_person=1", "# Общая задача")
	n, err := e.svc.Store.MarkSeenOlder(ctx, "work", "carol", "", []string{"all", "people/carol"}, time.Now().Add(time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("MarkSeenOlder: n=%d err=%v", n, err)
	}
	code, body := e.do(e.tok["carol"], "GET", "/v1/inbox?hub=work", "")
	e.want(200, code, body, "ящик carol")
	if strings.Contains(body, "_alice_old.md") || !strings.Contains(body, "_alice_todo.md") {
		t.Errorf("старая заметка скрыта, открытая задача на виду:\n%s", body)
	}
	// дайджест: много заметок одного отправителя сворачиваются в строку, задачи остаются построчно
	for i := 0; i < 14; i++ {
		e.do(e.tok["alice"], "POST", "/v1/hubs/work/messages?to=bob&slug=n"+string(rune('a'+i))+"&kind=note&as_person=1", "# Заметка")
	}
	e.do(e.tok["alice"], "POST", "/v1/hubs/work/messages?to=bob&slug=t1&kind=task&as_person=1", "# Задача bob")
	code, body = e.do(e.tok["bob"], "GET", "/v1/inbox?scope=open&hub=work", "")
	e.want(200, code, body, "хук при старте")
	if !strings.Contains(body, "[14 заметок, последняя:]") || !strings.Contains(body, "_alice_t1.md") || strings.Count(body, "\n") > 12 {
		t.Errorf("дайджест не свернул заметки:\n%s", body)
	}
	code, body = e.do(e.tok["bob"], "GET", "/v1/inbox?scope=open&hub=work&digest=0", "")
	if strings.Contains(body, "заметок, последняя") {
		t.Errorf("digest=0 не должен сворачивать:\n%s", body)
	}
}

func TestReplyDone(t *testing.T) {
	e := newEnv(t)
	code, body := e.do(e.tok["alice"], "POST", "/v1/hubs/work/messages?to=bob&slug=fix&kind=task&as_person=1", "# Почини сборку")
	e.want(201, code, body, "задача bob")
	_, task := e.sentPath(body)
	// ответ с отчётом и закрытие одним запросом
	code, body = e.do(e.tok["bob"], "POST", "/v1/messages/"+base(task)+"/reply?done=1&as_person=1", "# Готово\n\nпочинил")
	e.want(201, code, body, "reply --done")
	if !strings.Contains(body, "закрыто: work:people/bob/done/"+base(task)) {
		t.Fatalf("задача не закрыта ответом:\n%s", body)
	}
	_, ans := e.sentPath(body)
	if !strings.Contains(ans, "people/alice/") {
		t.Errorf("ответ ушёл не автору: %s", ans)
	}
	row, _ := e.svc.Store.GetMessage(context.Background(), "work", base(task))
	if row == nil || row.Status != "done" {
		t.Fatalf("статус задачи: %+v", row)
	}
	// второй раз — 409, ответ не пишется
	code, body = e.do(e.tok["bob"], "POST", "/v1/messages/"+base(task)+"/reply?done=1&as_person=1&slug=again", "# Ещё")
	e.want(409, code, body, "уже закрыта")
	// сообщение не закрывается — 400, без письма
	_, note := e.sentPath(body2(e, "alice", "/v1/hubs/work/messages?to=bob&slug=fyi&kind=note&as_person=1", "# К сведению"))
	code, body = e.do(e.tok["bob"], "POST", "/v1/messages/"+base(note)+"/reply?done=1&as_person=1", "# Понял")
	e.want(400, code, body, "--done на сообщение")
	// JSON: поле done и путь закрытой задачи в ответе
	_, t2 := e.sentPath(body2(e, "alice", "/v1/hubs/work/messages?to=bob&slug=fix2&kind=task&as_person=1", "# Ещё задача"))
	code, body = e.do(e.tok["bob"], "POST", "/v1/messages/"+base(t2)+"/reply?as_person=1", `{"body":"сделано","done":true}`, "Content-Type", "application/json", "Accept", "application/json")
	e.want(201, code, body, "reply done JSON")
	if !strings.Contains(body, `"closed":"people/bob/done/`+base(t2)) {
		t.Errorf("JSON без closed:\n%s", body)
	}
}

func body2(e *env, who, path, body string) string {
	e.t.Helper()
	code, out := e.do(e.tok[who], "POST", path, body)
	e.want(201, code, out, path)
	return out
}

func TestStaleTaskHint(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	old := time.Now().Add(-20 * 24 * time.Hour).UTC()
	row := &store.MessageRow{Hub: "work", File: old.Format("20060102-150405") + "_alice_old.md", Dir: "people/bob", FromHandle: "alice", ToLabel: "bob",
		Kind: "task", Title: "Давняя задача", Date: old.Format(time.RFC3339), Status: "open", SeqCreated: 1000, SeqUpdated: 1000}
	if err := e.svc.Store.Batch(ctx, func(tx *store.Tx) error { return tx.UpsertMessage(row) }); err != nil {
		t.Fatal(err)
	}
	code, body := e.do(e.tok["bob"], "GET", "/v1/inbox", "")
	e.want(200, code, body, "ящик")
	if !strings.Contains(body, "висит 20 дней") || !strings.Contains(body, "1 задача висит дольше 14 дней") {
		t.Errorf("нет пометки о давней задаче:\n%s", body)
	}
	// хук (только новое) подсказку не повторяет
	code, body = e.do(e.tok["bob"], "GET", "/v1/inbox?scope=new", "")
	if strings.Contains(body, "дольше 14 дней") {
		t.Errorf("подсказка в хуке:\n%s", body)
	}
}

// Чужой хаб секрета не выдаёт ни секрет, ни его существование: 404, как на несуществующий id.
func TestVaultForeignHub404(t *testing.T) {
	e := newEnv(t)
	code, body := e.do(e.tok["alice"], "POST", "/v1/vault?hub=work&to=bob&label=db", "s3cret", "Content-Type", "text/plain")
	e.want(201, code, body, "секрет bob")
	id := regexp.MustCompile(`v_[0-9a-z]+`).FindString(body)
	if id == "" {
		t.Fatalf("нет id секрета:\n%s", body)
	}
	outsider, err := e.svc.Store.CreateTokenFor(context.Background(), "carol", "x", "device", "me-carol", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tok := range []string{outsider} {
		code, body = e.do(tok, "GET", "/v1/vault/"+id, "")
		e.want(404, code, body, "токен на другой хаб")
		if strings.Contains(body, "work") {
			t.Errorf("ответ выдаёт хаб секрета:\n%s", body)
		}
		code, body = e.do(tok, "DELETE", "/v1/vault/"+id, "")
		e.want(404, code, body, "удаление с токеном на другой хаб")
	}
}
