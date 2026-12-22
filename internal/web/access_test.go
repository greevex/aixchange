package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greevex/aixchange/internal/api"
	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/mail"
	"github.com/greevex/aixchange/internal/ratelimit"
	"github.com/greevex/aixchange/internal/reqlog"
	"github.com/greevex/aixchange/internal/store"
)

type sentMail struct{ To, Subject, Body string }

// fakeMail — почта в памяти: запоминает письма, по желанию отказывает.
type fakeMail struct {
	mu   sync.Mutex
	sent []sentMail
	fail error
}

func (f *fakeMail) Send(_ context.Context, to, subject, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.sent = append(f.sent, sentMail{to, subject, body})
	return nil
}
func (f *fakeMail) Describe() string    { return "fake" }
func (f *fakeMail) Status() mail.Status { return mail.Status{} }

func (f *fakeMail) setFail(err error) {
	f.mu.Lock()
	f.fail = err
	f.mu.Unlock()
}

func (f *fakeMail) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

// wait ждёт, пока писем станет n (восстановление шлёт их в фоне), и возвращает последнее.
func (f *fakeMail) wait(t *testing.T, n int) sentMail {
	t.Helper()
	for i := 0; i < 300; i++ {
		f.mu.Lock()
		if len(f.sent) >= n {
			m := f.sent[n-1]
			f.mu.Unlock()
			return m
		}
		f.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("письмо №%d не пришло (есть %d)", n, f.count())
	return sentMail{}
}

// fakeTG — Telegram-бот в памяти: запоминает сообщения аккаунтам и администраторам.
type fakeTG struct {
	mu     sync.Mutex
	to     []string // «логин: текст»
	admins []string
}

func (f *fakeTG) Name() string { return "testbot" }
func (f *fakeTG) SendTo(_ context.Context, handle, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.to = append(f.to, handle+": "+text)
	return nil
}
func (f *fakeTG) NotifyAdmins(_ context.Context, text string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.admins = append(f.admins, text)
	return 1
}

// waitFor ждёт сообщение с подстрокой (уведомления уходят в фоне).
func (f *fakeTG) waitFor(t *testing.T, list *[]string, want string) {
	t.Helper()
	for i := 0; i < 300; i++ {
		f.mu.Lock()
		for _, m := range *list {
			if strings.Contains(m, want) {
				f.mu.Unlock()
				return
			}
		}
		f.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	t.Fatalf("нет сообщения с «%s»: %q", want, *list)
}

type accessEnv struct {
	t    *testing.T
	st   *store.Store
	h    *Handler
	mux  *http.ServeMux
	mail *fakeMail
	reqN int
}

// newAccessEnv — сервис с админом alice и участником bob; withMail включает почту.
func newAccessEnv(t *testing.T, withMail bool) *accessEnv {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	svc := hub.NewService(st, dir, "http://x.test")
	for _, a := range [][3]string{{"alice", "Alice", "alice@example.org"}, {"bob", "Боб", "bob@example.org"}} {
		if err := svc.Register(ctx, a[0], a[1], a[2]); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SetAccount(ctx, "alice", "free", -1, true, false); err != nil {
		t.Fatal(err)
	}
	e := &accessEnv{t: t, st: st, h: New(svc, []byte("test-secret-test-secret-test-secret"), "http://x.test"), mux: http.NewServeMux()}
	if withMail {
		e.mail = &fakeMail{}
		e.h.Mail = e.mail
	}
	e.h.Register(e.mux)
	api.New(svc).Register(e.mux)
	return e
}

type jar map[string]string

// do выполняет запрос от имени браузера с cookie из jar и обновляет jar по ответу.
// У каждого запроса свой адрес клиента (как за своим nginx: соединение с loopback, адрес в X-Forwarded-For):
// общий лимит попыток входа тестам не мешает.
func (e *accessEnv) do(method, path string, j jar, form url.Values, hdr ...string) *httptest.ResponseRecorder {
	e.t.Helper()
	var body *strings.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	} else {
		body = strings.NewReader("")
	}
	r := httptest.NewRequest(method, path, body)
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	e.reqN++
	r.RemoteAddr = "127.0.0.1:40000"
	r.Header.Set("X-Forwarded-For", fmt.Sprintf("198.51.%d.%d", e.reqN/250%250, e.reqN%250+1))
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	for k, v := range j {
		r.AddCookie(&http.Cookie{Name: k, Value: v})
	}
	w := httptest.NewRecorder()
	reqlog.Middleware(e.mux, ratelimit.ClientIP, func(string) string { return "-" }).ServeHTTP(w, r) // как у настоящего сервера: журнал знает, кто действует
	if j != nil {
		for _, c := range w.Result().Cookies() {
			if c.MaxAge < 0 || c.Value == "" {
				delete(j, c.Name)
			} else {
				j[c.Name] = c.Value
			}
		}
	}
	return w
}

// login открывает сессию токеном устройства (как человек на странице входа).
func (e *accessEnv) login(handle string) jar {
	e.t.Helper()
	tok, err := e.st.CreateToken(context.Background(), handle, "browser", "device", "")
	if err != nil {
		e.t.Fatal(err)
	}
	j := jar{}
	if w := e.loginWith(j, tok, ""); w.Code != http.StatusSeeOther || j[cookieName] == "" {
		e.t.Fatalf("вход токеном %s: %d", handle, w.Code)
	}
	return j
}

// loginWith — форма входа токеном как в браузере: страница входа (метка формы в cookie), затем POST.
func (e *accessEnv) loginWith(j jar, tok, next string) *httptest.ResponseRecorder {
	e.t.Helper()
	m := reNonce.FindStringSubmatch(e.do("GET", "/login", j, nil).Body.String())
	if m == nil || j[formCookie] != m[1] {
		e.t.Fatalf("на странице входа нет метки формы или cookie: %q / %q", m, j[formCookie])
	}
	return e.do("POST", "/login", j, url.Values{"token": {tok}, "k": {m[1]}, "next": {next}})
}

var (
	reCSRF  = regexp.MustCompile(`name="csrf" (?:value|content)="([0-9a-f]+)"`)
	reLink  = regexp.MustCompile(`/login/k/([a-z2-7]{30,})`)
	reNonce = regexp.MustCompile(`name="k" value="([0-9a-f]+)"`)
	reConf  = regexp.MustCompile(`/me/email/([a-z2-7]{30,})`)
)

func (e *accessEnv) csrf(j jar) string {
	e.t.Helper()
	m := reCSRF.FindStringSubmatch(e.do("GET", "/me", j, nil).Body.String())
	if m == nil {
		e.t.Fatal("нет csrf на странице /me")
	}
	return m[1]
}

// flash — сообщение после действия: оно едет в cookie и показывается на следующей странице.
func (e *accessEnv) flash(j jar, page string) string {
	e.t.Helper()
	return e.do("GET", page, j, nil).Body.String()
}

// useLink проходит вход по ссылке как новый браузер: страница подтверждения, затем кнопка.
func (e *accessEnv) useLink(code string) (jar, *httptest.ResponseRecorder) {
	e.t.Helper()
	j := jar{}
	w := e.do("GET", "/login/k/"+code, j, nil)
	if w.Code != http.StatusOK {
		return j, w
	}
	m := reNonce.FindStringSubmatch(w.Body.String())
	if m == nil || j[linkCookie] != m[1] {
		e.t.Fatalf("на странице подтверждения нет метки формы или cookie: %q / %q", m, j[linkCookie])
	}
	return j, e.do("POST", "/login/k/"+code, j, url.Values{"k": {m[1]}})
}

func mustContain(t *testing.T, body string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(body, w) {
			t.Errorf("нет «%s» в:\n%s", w, body)
		}
	}
}

// Админ выписывает одноразовую ссылку входа для существующего аккаунта: человек входит без токена,
// второй раз ссылка не работает, страница подтверждения код не гасит, чужая форма вход не подтвердит.
func TestAdminLoginLink(t *testing.T) {
	ctx := context.Background()
	e := newAccessEnv(t, false)
	tg := &fakeTG{}
	e.h.Telegram = tg
	admin, bobJar := e.login("alice"), e.login("bob")
	csrf := e.csrf(admin)

	if w := e.do("POST", "/admin/users/bob/login-link", bobJar, url.Values{"csrf": {e.csrf(bobJar)}}); w.Code != http.StatusForbidden {
		t.Fatalf("не админ выписал ссылку входа: %d", w.Code)
	}
	if w := e.do("POST", "/admin/users/bob/login-link", admin, url.Values{}); w.Code != http.StatusForbidden {
		t.Fatalf("без csrf: %d", w.Code)
	}
	w := e.do("POST", "/admin/users/bob/login-link", admin, url.Values{"csrf": {csrf}})
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("ссылка входа: %d, Cache-Control %q", w.Code, w.Header().Get("Cache-Control"))
	}
	mustContain(t, w.Body.String(), "Вход для bob", "показана один раз", "http://x.test/login/k/")
	code := reLink.FindStringSubmatch(w.Body.String())[1]
	mustContain(t, e.do("GET", "/admin", admin, nil).Body.String(), "Ссылки входа", "<td>от админа</td>", `action="/admin/users/bob/login-link"`)

	// предпросмотр мессенджера или почтовый сканер: GET — и код цел
	for i := 0; i < 2; i++ {
		if w := e.do("GET", "/login/k/"+code, jar{}, nil); w.Code != http.StatusOK {
			t.Fatalf("страница подтверждения: %d", w.Code)
		} else {
			mustContain(t, w.Body.String(), "Войти как bob", "выписал администратор")
		}
	}
	// чужой сайт шлёт форму без метки из cookie — входа нет, код цел
	w = e.do("POST", "/login/k/"+code, jar{}, url.Values{"k": {"0123456789abcdef0123456789abcdef"}})
	if w.Code != http.StatusSeeOther || !strings.HasSuffix(w.Header().Get("Location"), "/login/k/"+code+"?retry=1") {
		t.Fatalf("форма без cookie: %d → %s", w.Code, w.Header().Get("Location"))
	}
	mustContain(t, e.do("GET", "/login/k/"+code+"?retry=1", jar{}, nil).Body.String(), "Вход не подтвердился")

	j, w := e.useLink(code)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/me#access" || j[cookieName] == "" {
		t.Fatalf("вход по ссылке: %d → %s, сессия %q", w.Code, w.Header().Get("Location"), j[cookieName])
	}
	if _, left := j[linkCookie]; left {
		t.Error("метка формы должна гаситься после входа")
	}
	mustContain(t, e.flash(j, "/me"), "Ты вошёл по одноразовой ссылке", "Как вернуться на сайт", "<h1>bob</h1>")
	// след: админы узнают и о выписанной ссылке, и о том, что ею воспользовались; владелец аккаунта — о входе
	tg.waitFor(t, &tg.admins, "alice выписал ссылку входа для bob")
	tg.waitFor(t, &tg.admins, "bob вошёл на сайт по ссылке входа от администратора alice")
	tg.waitFor(t, &tg.to, "bob: В аккаунт bob вошли на сайте по одноразовой ссылке")
	if s, _ := e.st.ListWebSessions(ctx, "bob"); len(s) != 2 || (!strings.HasPrefix(s[0].Name, "ссылка входа от администратора alice") && !strings.HasPrefix(s[1].Name, "ссылка входа от администратора alice")) {
		t.Errorf("вход по ссылке — своя веб-сессия (вторая у bob после входа токеном): %+v", s)
	}
	if id, _ := e.st.FindTokenID(ctx, "bob", "web"); id != "" {
		t.Error("общего токена устройства «web» больше нет: у каждого входа своя сессия")
	}
	if _, w := e.useLink(code); w.Code != http.StatusGone {
		t.Fatalf("повторное использование ссылки: %d", w.Code)
	}
	if strings.Contains(e.do("GET", "/admin", admin, nil).Body.String(), "<td>от админа</td>") {
		t.Error("использованная ссылка не должна числиться живой")
	}

	// новая ссылка гасит прежнюю; отмена из админки гасит и её
	first := reLink.FindStringSubmatch(e.do("POST", "/admin/users/bob/login-link", admin, url.Values{"csrf": {csrf}}).Body.String())[1]
	second := reLink.FindStringSubmatch(e.do("POST", "/admin/users/bob/login-link", admin, url.Values{"csrf": {csrf}}).Body.String())[1]
	if w := e.do("GET", "/login/k/"+first, jar{}, nil); w.Code != http.StatusGone {
		t.Fatalf("прежняя ссылка должна погаснуть: %d", w.Code)
	}
	if w := e.do("POST", "/admin/users/bob/login-link", admin, url.Values{"csrf": {csrf}, "do": {"revoke"}}); w.Code != http.StatusSeeOther {
		t.Fatalf("отмена: %d", w.Code)
	}
	mustContain(t, e.flash(admin, "/admin"), "ссылки входа для bob отменены: 1")
	if w := e.do("GET", "/login/k/"+second, jar{}, nil); w.Code != http.StatusGone {
		t.Fatalf("отменённая ссылка: %d", w.Code)
	}

	// боту и отключённому аккаунту ссылку не выписывают; отключили после — ссылка не пускает
	if err := e.st.CreateBot(ctx, "ci-bot", "CI", "alice"); err != nil {
		t.Fatal(err)
	}
	e.do("POST", "/admin/users/ci-bot/login-link", admin, url.Values{"csrf": {csrf}})
	mustContain(t, e.flash(admin, "/admin"), "ci-bot — бот")
	third := reLink.FindStringSubmatch(e.do("POST", "/admin/users/bob/login-link", admin, url.Values{"csrf": {csrf}}).Body.String())[1]
	if err := e.st.SetAccount(ctx, "bob", "free", -1, false, true); err != nil {
		t.Fatal(err)
	}
	if _, w := e.useLink(third); w.Code != http.StatusForbidden {
		t.Fatalf("отключённый аккаунт вошёл по ссылке: %d", w.Code)
	}
	e.do("POST", "/admin/users/bob/login-link", admin, url.Values{"csrf": {csrf}})
	mustContain(t, e.flash(admin, "/admin"), "аккаунт bob отключён")
	e.do("POST", "/admin/users/ghost/login-link", admin, url.Values{"csrf": {csrf}})
	mustContain(t, e.flash(admin, "/admin"), "аккаунта ghost нет")
	// письмом без настроенной почты — понятный отказ
	_ = e.st.SetAccount(ctx, "bob", "free", -1, false, false)
	e.do("POST", "/admin/users/bob/login-link", admin, url.Values{"csrf": {csrf}, "do": {"mail"}})
	mustContain(t, e.flash(admin, "/admin"), "почта на сервере не настроена")
}

// Восстановление по почте: письмо со ссылкой на адрес аккаунта, один и тот же ответ для любого ввода,
// не больше трёх неоткрытых писем в час на аккаунт.
func TestRecoverByMail(t *testing.T) {
	e := newAccessEnv(t, true)
	mustContain(t, e.do("GET", "/login", nil, nil).Body.String(), `href="/login/recover"`, "Ссылка на почту")
	mustContain(t, e.do("GET", "/login/recover", nil, nil).Body.String(), "Прислать ссылку на почту", "axc web", "Через администратора")

	w := e.do("POST", "/login/recover", nil, url.Values{"who": {"bob"}})
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login/recover?sent=1" {
		t.Fatalf("запрос ссылки: %d → %s", w.Code, w.Header().Get("Location"))
	}
	mustContain(t, e.do("GET", "/login/recover?sent=1", nil, nil).Body.String(), "письмо со ссылкой для входа уже в пути")
	m := e.mail.wait(t, 1)
	if m.To != "bob@example.org" || m.Subject != "Вход в aixchange" {
		t.Fatalf("письмо: %+v", m)
	}
	mustContain(t, m.Body, "Логин bob:", "http://x.test/login/k/", "одноразовая и действует час", "попросили на странице входа")
	j, w := e.useLink(reLink.FindStringSubmatch(m.Body)[1])
	if w.Code != http.StatusSeeOther || j[cookieName] == "" {
		t.Fatalf("вход по ссылке из письма: %d", w.Code)
	}
	mustContain(t, e.flash(j, "/me"), "<h1>bob</h1>")

	// неизвестный логин, бот, пустой ввод — ответ тот же, писем нет
	if err := e.st.CreateBot(context.Background(), "ci-bot", "CI", "alice"); err != nil {
		t.Fatal(err)
	}
	for _, who := range []string{"nobody", "ci-bot", "nobody@example.org", "не логин"} {
		if w := e.do("POST", "/login/recover", nil, url.Values{"who": {who}}); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login/recover?sent=1" {
			t.Fatalf("«%s»: %d → %s", who, w.Code, w.Header().Get("Location"))
		}
	}
	time.Sleep(150 * time.Millisecond)
	if n := e.mail.count(); n != 1 {
		t.Fatalf("писем неизвестным быть не должно: %d", n)
	}

	// по почте без учёта регистра и по логину в другом регистре; четвёртое неоткрытое письмо за час не уходит
	for i, who := range []string{"BOB@Example.org", "Bob", "bob"} {
		e.do("POST", "/login/recover", nil, url.Values{"who": {who}})
		if m := e.mail.wait(t, 2+i); m.To != "bob@example.org" {
			t.Fatalf("письмо %d: %+v", 2+i, m)
		}
	}
	e.do("POST", "/login/recover", nil, url.Values{"who": {"bob"}})
	time.Sleep(150 * time.Millisecond)
	if n := e.mail.count(); n != 4 {
		t.Fatalf("лимит писем на аккаунт: писем %d, ждали 4", n)
	}
	// второе письмо из трёх всё ещё открывает вход (человек мог открыть не последнее)
	if _, w := e.useLink(reLink.FindStringSubmatch(e.mail.wait(t, 3).Body)[1]); w.Code != http.StatusSeeOther {
		t.Fatalf("вход по не последнему письму: %d", w.Code)
	}
	// а после входа остальные письма гаснут
	if _, w := e.useLink(reLink.FindStringSubmatch(e.mail.wait(t, 4).Body)[1]); w.Code != http.StatusGone {
		t.Fatalf("письмо после входа по другому: %d", w.Code)
	}

	// админ шлёт ссылку письмом: другой срок и пояснение; сбой почты виден админу и не оставляет живой ссылки
	admin := e.login("alice")
	csrf := e.csrf(admin)
	if w := e.do("POST", "/admin/users/bob/login-link", admin, url.Values{"csrf": {csrf}, "do": {"mail"}}); w.Code != http.StatusSeeOther {
		t.Fatalf("письмо от админа: %d", w.Code)
	}
	mustContain(t, e.flash(admin, "/admin"), "письмо со ссылкой входа для bob ушло на bob@example.org")
	mustContain(t, e.mail.wait(t, 5).Body, "отправил администратор alice", "действует 24 часа")
	e.mail.setFail(errors.New("550 mailbox unavailable"))
	e.do("POST", "/admin/users/bob/login-link", admin, url.Values{"csrf": {csrf}, "do": {"mail"}})
	mustContain(t, e.flash(admin, "/admin"), "письмо для bob не ушло: 550 mailbox unavailable")
	if links, _ := e.st.ListLoginLinks(context.Background()); len(links) != 1 {
		t.Fatalf("после сбоя почты живой остаётся только ссылка из ушедшего письма: %+v", links)
	}
	e.do("POST", "/admin/mail/test", admin, url.Values{"csrf": {csrf}})
	mustContain(t, e.flash(admin, "/admin"), "письмо не ушло: 550 mailbox unavailable")
	e.mail.setFail(nil)
	e.do("POST", "/admin/mail/test", admin, url.Values{"csrf": {csrf}})
	mustContain(t, e.flash(admin, "/admin"), "проверочное письмо ушло на alice@example.org")
	if m := e.mail.wait(t, 6); m.To != "alice@example.org" || m.Subject != "Проверка почты aixchange" {
		t.Fatalf("проверочное письмо: %+v", m)
	}
}

// Без почты страница восстановления честно говорит, какие способы остались, и писем не обещает.
func TestRecoverWithoutMail(t *testing.T) {
	e := newAccessEnv(t, false)
	body := e.do("GET", "/login/recover", nil, nil).Body.String()
	mustContain(t, body, "Письма с этого сервера не отправляются", "axc web", "Через администратора")
	if strings.Contains(body, "Прислать ссылку на почту") {
		t.Error("без почты формы быть не должно")
	}
	if w := e.do("POST", "/login/recover", nil, url.Values{"who": {"bob"}}); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login/recover" {
		t.Fatalf("без почты: %d → %s", w.Code, w.Header().Get("Location"))
	}
	if links, _ := e.st.ListLoginLinks(context.Background()); len(links) != 0 {
		t.Fatalf("без почты ссылки не выписываются: %+v", links)
	}
	admin := e.login("alice")
	mustContain(t, e.do("GET", "/admin", admin, nil).Body.String(), "Почта не настроена", "AIXCHANGE_SMTP_HOST")
	e.do("POST", "/admin/mail/test", admin, url.Values{"csrf": {e.csrf(admin)}})
	mustContain(t, e.flash(admin, "/admin"), "почта не настроена")
}

// Смена почты: новый адрес действует только после ссылки из письма, открытой самим владельцем;
// прежний адрес узнаёт о смене. Без почтового канала адрес сохраняется сразу.
func TestEmailChange(t *testing.T) {
	ctx := context.Background()
	e := newAccessEnv(t, true)
	bob, alice := e.login("bob"), e.login("alice")
	csrf := e.csrf(bob)
	email := func() string {
		a, _ := e.st.GetAccount(ctx, "bob")
		return a.Email
	}

	e.do("POST", "/me/email", bob, url.Values{"csrf": {csrf}, "email": {"не почта"}})
	mustContain(t, e.flash(bob, "/me"), "это не похоже на почту")
	e.do("POST", "/me/email", bob, url.Values{"csrf": {csrf}, "email": {"BOB@example.org"}})
	mustContain(t, e.flash(bob, "/me"), "почта уже такая")
	if w := e.do("POST", "/me/email", bob, url.Values{"email": {"new@example.org"}}); w.Code != http.StatusForbidden {
		t.Fatalf("без csrf: %d", w.Code)
	}

	e.do("POST", "/me/email", bob, url.Values{"csrf": {csrf}, "email": {"new@example.org"}})
	page := e.flash(bob, "/me")
	mustContain(t, page, "на new@example.org ушло письмо", "ждёт", "new@example.org")
	if email() != "bob@example.org" {
		t.Fatalf("до подтверждения почта прежняя, а стала %q", email())
	}
	m := e.mail.wait(t, 1)
	if m.To != "new@example.org" || m.Subject != "Подтверди почту в aixchange" {
		t.Fatalf("письмо подтверждения: %+v", m)
	}
	code := reConf.FindStringSubmatch(m.Body)[1]
	if _, w := e.useLink(code); w.Code != http.StatusGone {
		t.Fatalf("по подтверждению почты войти нельзя: %d", w.Code)
	}
	if w := e.do("GET", "/me/email/"+code, jar{}, nil); w.Code != http.StatusSeeOther || !strings.HasPrefix(w.Header().Get("Location"), "/login") {
		t.Fatalf("без входа подтверждение ведёт на вход: %d → %s", w.Code, w.Header().Get("Location"))
	}
	if w := e.do("GET", "/me/email/"+code, alice, nil); w.Code != http.StatusForbidden {
		t.Fatalf("чужой аккаунт подтвердил почту: %d", w.Code)
	}
	if email() != "bob@example.org" {
		t.Fatalf("почта не должна смениться чужим подтверждением: %q", email())
	}
	if w := e.do("GET", "/me/email/"+code, bob, nil); w.Code != http.StatusSeeOther {
		t.Fatalf("подтверждение: %d", w.Code)
	}
	mustContain(t, e.flash(bob, "/me"), "почта подтверждена: new@example.org")
	if email() != "new@example.org" {
		t.Fatalf("почта после подтверждения: %q", email())
	}
	if m := e.mail.wait(t, 2); m.To != "bob@example.org" || m.Subject != "Почта в aixchange изменена" {
		t.Fatalf("прежний адрес должен узнать о смене: %+v", m)
	}
	if w := e.do("GET", "/me/email/"+code, bob, nil); w.Code != http.StatusGone {
		t.Fatalf("повторное подтверждение: %d", w.Code)
	}

	// письмо не ушло — почта прежняя и ничего не ждёт
	e.mail.setFail(errors.New("boom"))
	e.do("POST", "/me/email", bob, url.Values{"csrf": {csrf}, "email": {"third@example.org"}})
	page = e.flash(bob, "/me")
	mustContain(t, page, "письмо на third@example.org не ушло")
	if l, _ := e.st.LatestLoginLink(ctx, "bob", "email"); l != nil || email() != "new@example.org" {
		t.Fatalf("после сбоя: ждёт %+v, почта %q", l, email())
	}
	e.mail.setFail(nil)

	// убрать почту можно без письма
	e.do("POST", "/me/email", bob, url.Values{"csrf": {csrf}, "email": {""}})
	mustContain(t, e.flash(bob, "/me"), "почта убрана")
	if email() != "" {
		t.Fatalf("почта должна быть пустой: %q", email())
	}

	// админ правит почту в строке аккаунта: сразу, без письма; поле не прислали — почта не трогается
	csrfA := e.csrf(alice)
	e.do("POST", "/admin/users/bob", alice, url.Values{"csrf": {csrfA}, "plan": {"free"}, "invite_quota": {"-1"}, "email": {"fixed@example.org"}})
	if email() != "fixed@example.org" {
		t.Fatalf("почта от админа: %q", email())
	}
	e.do("POST", "/admin/users/bob", alice, url.Values{"csrf": {csrfA}, "plan": {"free"}, "invite_quota": {"-1"}})
	if email() != "fixed@example.org" {
		t.Fatalf("форма без поля почты не должна её стирать: %q", email())
	}
	e.do("POST", "/admin/users/bob", alice, url.Values{"csrf": {csrfA}, "plan": {"free"}, "invite_quota": {"-1"}, "email": {"кривая"}})
	mustContain(t, e.flash(alice, "/admin"), "не похожа на адрес")

	// без почтового канала подтверждать нечем — адрес сохраняется сразу
	e2 := newAccessEnv(t, false)
	bob2 := e2.login("bob")
	e2.do("POST", "/me/email", bob2, url.Values{"csrf": {e2.csrf(bob2)}, "email": {"direct@example.org"}})
	mustContain(t, e2.flash(bob2, "/me"), "почта сохранена: direct@example.org")
	if a, _ := e2.st.GetAccount(ctx, "bob"); a.Email != "direct@example.org" {
		t.Fatalf("почта без канала: %q", a.Email)
	}
}

// Выход: тому, кому нечем вернуться, сначала показывают, что он теряет; с почтой или Telegram — выходит сразу.
func TestLogoutGuard(t *testing.T) {
	e := newAccessEnv(t, false) // ни почты, ни Telegram
	bob := e.login("bob")
	mustContain(t, e.do("GET", "/me", bob, nil).Body.String(), "Сейчас вернуться будет нечем", "Письма с этого сервера не отправляются")
	csrf := e.csrf(bob)
	w := e.do("POST", "/logout", bob, url.Values{"csrf": {csrf}})
	if w.Code != http.StatusOK || bob[cookieName] == "" {
		t.Fatalf("выход без способа вернуться должен спросить: %d", w.Code)
	}
	mustContain(t, w.Body.String(), "Вернуться будет нечем", "Всё равно выйти", `name="force" value="1"`, `name="csrf"`, "axc web")
	if w := e.do("GET", "/me", bob, nil); w.Code != http.StatusOK {
		t.Fatalf("сессия должна остаться: %d", w.Code)
	}
	// без метки формы «всё равно выйти» не срабатывает: чужая форма не разлогинит
	if w := e.do("POST", "/logout", bob, url.Values{"force": {"1"}}); w.Code != http.StatusOK || bob[cookieName] == "" {
		t.Fatalf("выход без csrf: %d, cookie %q", w.Code, bob[cookieName])
	}
	if w := e.do("POST", "/logout", bob, url.Values{"force": {"1"}, "csrf": {csrf}}); w.Code != http.StatusSeeOther || bob[cookieName] != "" {
		t.Fatalf("всё равно выйти: %d, cookie %q", w.Code, bob[cookieName])
	}
	if w := e.do("POST", "/logout", jar{}, url.Values{}); w.Code != http.StatusSeeOther {
		t.Fatalf("выход без сессии: %d", w.Code)
	}

	e2 := newAccessEnv(t, true) // почта есть и адрес указан — вернуться есть чем
	bob2 := e2.login("bob")
	body := e2.do("GET", "/me", bob2, nil).Body.String()
	if strings.Contains(body, "Сейчас вернуться будет нечем") {
		t.Error("с почтой предупреждения быть не должно")
	}
	mustContain(t, body, "ссылка придёт на <b>bob@example.org</b>")
	// кнопка «выйти» в шапке без метки — страница подтверждения, сессия цела
	w = e2.do("POST", "/logout", bob2, url.Values{})
	if w.Code != http.StatusOK || bob2[cookieName] == "" {
		t.Fatalf("выход без метки должен спросить: %d", w.Code)
	}
	mustContain(t, w.Body.String(), "Выйти из aixchange?", `name="csrf"`)
	if w := e2.do("POST", "/logout", bob2, url.Values{"csrf": {e2.csrf(bob2)}}); w.Code != http.StatusSeeOther || bob2[cookieName] != "" {
		t.Fatalf("выход с почтой: %d", w.Code)
	}
	// почту убрали — снова нечем
	if err := e2.st.SetAccountEmail(context.Background(), "bob", ""); err != nil {
		t.Fatal(err)
	}
	bob3 := e2.login("bob")
	if w := e2.do("POST", "/logout", bob3, url.Values{"csrf": {e2.csrf(bob3)}}); w.Code != http.StatusOK {
		t.Fatalf("без адреса выход должен спросить: %d", w.Code)
	}
}

// Устройство человека просит ссылку входа на сайт (axc web): токен бота и частый запрос — отказ.
func TestDeviceLoginLink(t *testing.T) {
	ctx := context.Background()
	e := newAccessEnv(t, false)
	tok, _ := e.st.CreateToken(ctx, "bob", "laptop", "device", "")
	w := e.do("POST", "/v1/login-link", nil, nil, "Authorization", "Bearer "+tok, "Accept", "text/plain")
	if w.Code != http.StatusOK {
		t.Fatalf("ссылка от устройства: %d %s", w.Code, w.Body.String())
	}
	lines := strings.Split(strings.TrimSpace(w.Body.String()), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "http://x.test/login/k/") || !strings.Contains(lines[1], "как bob") {
		t.Fatalf("ответ: %q", w.Body.String())
	}
	code := reLink.FindStringSubmatch(lines[0])[1]
	mustContain(t, e.do("GET", "/login/k/"+code, jar{}, nil).Body.String(), "выдал твой подключённый агент")
	j, w := e.useLink(code)
	if w.Code != http.StatusSeeOther || j[cookieName] == "" {
		t.Fatalf("вход по ссылке устройства: %d", w.Code)
	}
	mustContain(t, e.flash(j, "/me"), "<h1>bob</h1>")

	w = e.do("POST", "/v1/login-link?format=json", nil, nil, "Authorization", "Bearer "+tok)
	mustContain(t, w.Body.String(), `"url":"http://x.test/login/k/`, `"expires_in":600`, `"handle":"bob"`)

	if w := e.do("POST", "/v1/login-link", nil, nil, "Accept", "text/plain"); w.Code != http.StatusUnauthorized {
		t.Fatalf("без токена: %d", w.Code)
	}
	if err := e.st.CreateBot(ctx, "ci-bot", "CI", "bob"); err != nil {
		t.Fatal(err)
	}
	botTok, _ := e.st.CreateToken(ctx, "ci-bot", "ci", "bot", "me-bob")
	if w := e.do("POST", "/v1/login-link", nil, nil, "Authorization", "Bearer "+botTok, "Accept", "text/plain"); w.Code != http.StatusForbidden {
		t.Fatalf("токен бота получил ссылку входа: %d %s", w.Code, w.Body.String())
	}
	last := 0
	for i := 0; i < 6; i++ {
		last = e.do("POST", "/v1/login-link", nil, nil, "Authorization", "Bearer "+tok, "Accept", "text/plain").Code
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("частые запросы ссылки должны упереться в лимит: %d", last)
	}
}

// Уведомления почтой: включение подтверждает адрес, отписка — по ссылке из письма: открытие страницы ничего не
// меняет, кнопка (или почтовая программа, без cookie и Origin) выключает; чужая подпись не подходит.
func TestMailNotifySettings(t *testing.T) {
	ctx := context.Background()
	e := newAccessEnv(t, true)
	bob := e.login("bob")
	mustContain(t, e.do("GET", "/me", bob, nil).Body.String(), "Уведомления почтой")
	e.do("POST", "/me/mail", bob, url.Values{"csrf": {e.csrf(bob)}, "mode": {"daily"}})
	m := e.mail.wait(t, 1)
	mustContain(t, e.do("GET", "/me", bob, nil).Body.String(), "Почта не подтверждена")
	i := strings.Index(m.Body, "/me/email/")
	if m.To != "bob@example.org" || i < 0 {
		t.Fatalf("письмо: %+v", m)
	}
	e.do("GET", strings.Fields(m.Body[i:])[0], bob, nil)
	if p := e.st.MailPref(ctx, "bob"); !p.Confirmed || p.Mode != "daily" {
		t.Fatalf("после подтверждения: %+v", p)
	}
	off := strings.TrimPrefix(e.h.MailOffURL("bob"), "http://x.test")
	mustContain(t, e.do("GET", off, jar{}, nil).Body.String(), "Выключить уведомления?")
	if e.st.MailPref(ctx, "bob").Mode != "daily" {
		t.Error("открытие ссылки отписало")
	}
	forged := strings.Replace(off, "/bob.", "/alice.", 1)
	if w := e.do("POST", forged, jar{}, url.Values{"List-Unsubscribe": {"One-Click"}}); w.Code != http.StatusNotFound {
		t.Errorf("чужая подпись: %d", w.Code)
	}
	if w := e.do("POST", off, jar{}, url.Values{"List-Unsubscribe": {"One-Click"}}); w.Code != 200 || e.st.MailPref(ctx, "bob").Mode != "" {
		t.Errorf("отписка: %d %+v", w.Code, e.st.MailPref(ctx, "bob"))
	}
	// без почты на сервере настройки нет
	e2 := newAccessEnv(t, false)
	if strings.Contains(e2.do("GET", "/me", e2.login("bob"), nil).Body.String(), "Уведомления почтой") {
		t.Error("настройка видна без почты")
	}
}
