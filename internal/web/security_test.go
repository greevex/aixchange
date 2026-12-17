package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greevex/aixchange/internal/store"
)

// Негативные тесты веб-слоя: вход не тем токеном, права в хабе, вебхуки, редиректы, межсайтовые запросы,
// сессии, приглашения.

// newTeamEnv — сервис из newAccessEnv и общий хаб team: владелец alice, админы bob и carol, участник dave.
func newTeamEnv(t *testing.T) *accessEnv {
	t.Helper()
	ctx := context.Background()
	e := newAccessEnv(t, false)
	for _, h := range []string{"carol", "dave"} {
		if err := e.h.svc.Register(ctx, h, h, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.h.svc.CreateHub(ctx, "team", "Team", "", "alice", false); err != nil {
		t.Fatal(err)
	}
	for _, m := range [][2]string{{"bob", "admin"}, {"carol", "admin"}, {"dave", "member"}} {
		if err := e.h.svc.AddMember(ctx, "team", m[0], m[1]); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

// role — роль участника в хабе ("" — не участник).
func (e *accessEnv) role(slug, handle string) string {
	m, err := e.st.GetMember(context.Background(), slug, handle)
	if err != nil {
		return ""
	}
	return m.Role
}

// fetch — POST формы так, как его шлёт app.js: ответ JSON, ошибка — 422 с текстом.
func (e *accessEnv) fetch(path string, j jar, form url.Values) (int, string) {
	e.t.Helper()
	form.Set("csrf", e.csrf(j))
	w := e.do("POST", path, j, form, "X-Requested-With", "fetch")
	var res struct {
		Error string `json:"error"`
		Msg   string `json:"msg"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	if res.Error != "" {
		return w.Code, res.Error
	}
	return w.Code, res.Msg
}

// raw — запрос с произвольным телом (вебхуки).
func (e *accessEnv) raw(method, path, body string, hdr ...string) *httptest.ResponseRecorder {
	e.t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	e.reqN++
	r.RemoteAddr = fmt.Sprintf("203.0.113.%d:5000", e.reqN%250+1)
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, r)
	return w
}

// sessionID — id веб-сессии из cookie.
func sessionID(j jar) string { return strings.Split(j[cookieName], ".")[0] }

// forgeCookie — cookie сессии на строку id, выданная в момент issued (подписана секретом сервера: так выглядят
// cookie старого образца и cookie с долгим сроком).
func (e *accessEnv) forgeCookie(id string, issued time.Time) jar {
	exp := strconv.FormatInt(issued.Add(store.WebSessionTTL).Unix(), 10)
	return jar{cookieName: id + "." + exp + "." + e.h.sign(id+"."+exp)}
}

// tokenID — новый токен и его id.
func (e *accessEnv) tokenID(handle, kind, hubSlug string) (raw, id string) {
	e.t.Helper()
	ctx := context.Background()
	raw, err := e.st.CreateToken(ctx, handle, "old", kind, hubSlug)
	if err != nil {
		e.t.Fatal(err)
	}
	tk, err := e.st.LookupToken(ctx, raw)
	if err != nil {
		e.t.Fatal(err)
	}
	return raw, tk.ID
}

// W1/W2/W13: на сайт входят только токеном устройства человека без привязки к хабу; форма без метки из cookie
// входа не даёт; веб-сессия — своя строка, её id как Bearer в API не годится.
func TestLoginRefusesBotAndHubTokens(t *testing.T) {
	ctx := context.Background()
	e := newAccessEnv(t, false)
	if err := e.h.svc.CreateBot(ctx, "me-alice", "ci-bot", "CI", "alice"); err != nil {
		t.Fatal(err)
	}
	botTok, _ := e.st.CreateToken(ctx, "ci-bot", "ci", "bot", "me-alice")
	botDev, _ := e.st.CreateToken(ctx, "ci-bot", "ci", "device", "")
	hubTok, _ := e.st.CreateToken(ctx, "bob", "one-hub", "device", "me-bob")
	for _, c := range []struct{ name, tok, why string }{
		{"токен бота", botTok, "error=bot"},
		{"токен устройства на аккаунт-бот", botDev, "error=bot"},
		{"токен на один хаб", hubTok, "error=hub"},
		{"неизвестный токен", "axd_nope", "error=token"},
	} {
		j := jar{}
		w := e.loginWith(j, c.tok, "")
		if w.Code != http.StatusSeeOther || !strings.Contains(w.Header().Get("Location"), c.why) || j[cookieName] != "" {
			t.Errorf("%s: %d → %s, сессия %q", c.name, w.Code, w.Header().Get("Location"), j[cookieName])
		}
	}
	mustContain(t, e.do("GET", "/login?error=bot", nil, nil).Body.String(), "Это токен бота")
	mustContain(t, e.do("GET", "/login?error=hub", nil, nil).Body.String(), "на один хаб")
	if s, _ := e.st.ListWebSessions(ctx, "ci-bot"); len(s) != 0 {
		t.Fatalf("у бота не должно быть веб-сессий: %+v", s)
	}

	// чужая форма без метки из cookie страницы входа — верный токен, но входа нет
	good, goodID := e.tokenID("bob", "device", "")
	nj := jar{}
	if w := e.do("POST", "/login", nj, url.Values{"token": {good}}); w.Code != http.StatusSeeOther || !strings.Contains(w.Header().Get("Location"), "retry=1") || nj[cookieName] != "" {
		t.Fatalf("вход без метки формы: %d → %s", w.Code, w.Header().Get("Location"))
	}

	// верный токен: новая веб-сессия, а не сессия на самом токене
	j := jar{}
	if w := e.loginWith(j, good, ""); w.Code != http.StatusSeeOther || j[cookieName] == "" {
		t.Fatalf("вход токеном устройства: %d", w.Code)
	}
	sid := sessionID(j)
	if sid == goodID {
		t.Fatal("сессия не должна держаться на токене, которым вошли")
	}
	ws, err := e.st.GetWebSession(ctx, sid)
	if err != nil || ws.Kind != "web" || ws.Handle != "bob" {
		t.Fatalf("веб-сессия: %+v %v", ws, err)
	}
	// id сессии и её «хеш» как Bearer в API не годятся
	for _, b := range []string{sid, "web:" + sid, j[cookieName]} {
		if w := e.do("GET", "/v1/me", nil, nil, "Authorization", "Bearer "+b, "Accept", "text/plain"); w.Code != http.StatusUnauthorized {
			t.Errorf("Bearer %q прошёл в API: %d", b, w.Code)
		}
	}
	// значение у сессии нет нигде: страница устройств не показывает её строкой токена
	if body := e.do("GET", "/me", j, nil).Body.String(); strings.Contains(body, "web:"+sid) {
		t.Error("служебное значение сессии на странице")
	}
}

// W9: после входа — только путь этого сайта.
func TestLoginNextStaysOnSite(t *testing.T) {
	e := newAccessEnv(t, false)
	for _, c := range []struct{ next, want string }{
		{"//evil.tld", "/inbox"},
		{`/\evil.tld`, "/inbox"},
		{"https://evil.tld/x", "/inbox"},
		{"/\t/evil.tld", "/inbox"},
		{"javascript:alert(1)", "/inbox"},
		{"/h/me-bob?f=mine", "/h/me-bob?f=mine"},
	} {
		raw, _ := e.tokenID("bob", "device", "")
		j := jar{}
		if w := e.loginWith(j, raw, c.next); w.Header().Get("Location") != c.want {
			t.Errorf("next=%q: → %q, ждали %q", c.next, w.Header().Get("Location"), c.want)
		}
		// уже вошедший на странице входа — тот же разбор
		if w := e.do("GET", "/login?next="+url.QueryEscape(c.next), j, nil); w.Header().Get("Location") != c.want {
			t.Errorf("GET /login?next=%q: → %q, ждали %q", c.next, w.Header().Get("Location"), c.want)
		}
	}
}

func TestSafeNext(t *testing.T) {
	for in, want := range map[string]string{
		"": "/inbox", "/": "/", "/me#access": "/me#access", "//evil": "/inbox", `/\evil`: "/inbox", `/a\b`: "/inbox",
		"http://evil": "/inbox", "evil": "/inbox", "/a\nb": "/inbox", "/" + strings.Repeat("a", 3000): "/inbox",
	} {
		if got := safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q, ждали %q", in, got, want)
		}
	}
}

// W8: изменяющий запрос с чужого сайта — 403 до обработчика; свой сайт и запросы без заголовков браузера
// проходят (их держит CSRF); GET и API фильтр не трогает.
func TestCrossSitePostRefused(t *testing.T) {
	ctx := context.Background()
	e := newAccessEnv(t, false)
	bob := e.login("bob")
	csrf := e.csrf(bob)
	devices := func() int {
		n := 0
		list, _ := e.st.ListDevices(ctx, "bob")
		for _, d := range list {
			if d.Kind == "device" {
				n++
			}
		}
		return n
	}
	before := devices()
	for _, hdr := range [][]string{
		{"Sec-Fetch-Site", "cross-site"},
		{"Origin", "https://evil.tld"},
		{"Origin", "null"},
		{"Sec-Fetch-Site", "cross-site", "Origin", "http://x.test"},
	} {
		if w := e.do("POST", "/me/tokens", bob, url.Values{"csrf": {csrf}, "name": {"x"}}, hdr...); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "с чужого сайта") {
			t.Errorf("%v: %d %s", hdr, w.Code, w.Body.String())
		}
	}
	if n := devices(); n != before {
		t.Fatalf("межсайтовый POST выпустил токен: было %d, стало %d", before, n)
	}
	// межсайтовый выход и вход тоже отсекаются
	if w := e.do("POST", "/logout", bob, url.Values{"csrf": {csrf}}, "Origin", "https://evil.tld"); w.Code != http.StatusForbidden || bob[cookieName] == "" {
		t.Fatalf("межсайтовый выход: %d", w.Code)
	}
	if w := e.do("POST", "/login", jar{}, url.Values{"token": {"x"}}, "Sec-Fetch-Site", "cross-site"); w.Code != http.StatusForbidden {
		t.Fatalf("межсайтовый вход: %d", w.Code)
	}
	// свой сайт, тот же хост и запрос без заголовков браузера — проходят
	for _, hdr := range [][]string{
		{"Sec-Fetch-Site", "same-origin", "Origin", "http://x.test"},
		{"Origin", "http://example.com"}, // Host запроса в httptest
		{},
	} {
		if w := e.do("POST", "/me/tokens", bob, url.Values{"csrf": {csrf}, "name": {"ok"}}, hdr...); w.Code != http.StatusOK {
			t.Errorf("свой запрос %v: %d", hdr, w.Code)
		}
	}
	// переход по ссылке с чужого сайта (GET) — не изменяющий запрос
	if w := e.do("GET", "/me", bob, nil, "Sec-Fetch-Site", "cross-site"); w.Code != http.StatusOK {
		t.Fatalf("GET с чужого сайта: %d", w.Code)
	}
	// API фильтр не трогает: там вход по токену
	raw, _ := e.tokenID("bob", "device", "")
	if w := e.do("POST", "/v1/login-link", nil, nil, "Authorization", "Bearer "+raw, "Accept", "text/plain", "Sec-Fetch-Site", "cross-site", "Origin", "https://evil.tld"); w.Code != http.StatusOK {
		t.Fatalf("API с чужим Origin: %d %s", w.Code, w.Body.String())
	}
}

// W2/W8: выход отзывает сессию на сервере — сохранённая копия cookie больше не пускает; без метки CSRF
// и без сессии выход ничего не трогает; отзыв своей сессии в «Устройствах» — тоже выход.
func TestLogoutRevokesSession(t *testing.T) {
	ctx := context.Background()
	e := newAccessEnv(t, true) // у bob есть почта — выход без лишнего вопроса
	bob := e.login("bob")
	saved := jar{cookieName: bob[cookieName]}
	id := sessionID(bob)

	if w := e.do("POST", "/logout", bob, url.Values{}); w.Code != http.StatusOK || bob[cookieName] == "" {
		t.Fatalf("выход без метки должен спросить: %d", w.Code)
	}
	if w := e.do("POST", "/logout", bob, url.Values{"csrf": {"0123456789abcdef0123456789abcdef"}}); w.Code != http.StatusOK || bob[cookieName] == "" {
		t.Fatalf("выход с чужой меткой: %d", w.Code)
	}
	if _, err := e.st.GetWebSession(ctx, id); err != nil {
		t.Fatalf("без метки сессия должна остаться: %v", err)
	}
	if w := e.do("POST", "/logout", jar{}, url.Values{}); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
		t.Fatalf("выход без сессии: %d", w.Code)
	}

	if w := e.do("POST", "/logout", bob, url.Values{"csrf": {e.csrf(bob)}}); w.Code != http.StatusSeeOther || bob[cookieName] != "" {
		t.Fatalf("выход: %d, cookie %q", w.Code, bob[cookieName])
	}
	if w := e.do("GET", "/me", saved, nil); w.Code != http.StatusSeeOther || !strings.HasPrefix(w.Header().Get("Location"), "/login") {
		t.Fatalf("копия cookie после выхода пустила: %d", w.Code)
	}
	if _, err := e.st.GetWebSession(ctx, id); err == nil {
		t.Fatal("строка сессии должна быть отозвана")
	}

	bob2 := e.login("bob")
	id2 := sessionID(bob2)
	if w := e.do("POST", "/me/devices/"+id2+"/revoke", bob2, url.Values{"csrf": {e.csrf(bob2)}}); w.Code != http.StatusSeeOther || bob2[cookieName] != "" {
		t.Fatalf("отзыв своей сессии: %d", w.Code)
	}
	if _, err := e.st.GetWebSession(ctx, id2); err == nil {
		t.Fatal("отозванная в «Устройствах» сессия жива")
	}
}

// W2: «выйти везде» закрывает все веб-сессии аккаунта, кроме текущей, и не пускает cookie старого образца,
// выданные до этого; чужие сессии и токены устройств не трогает.
func TestRevokeAllSessions(t *testing.T) {
	ctx := context.Background()
	e := newAccessEnv(t, false)
	j1, j2, j3 := e.login("bob"), e.login("bob"), e.login("bob")
	alice := e.login("alice")
	devRaw, devID := e.tokenID("bob", "device", "")
	legacy := e.forgeCookie(devID, time.Now().Add(-time.Hour))
	if s, _ := e.st.ListWebSessions(ctx, "bob"); len(s) != 3 {
		t.Fatalf("три входа — три сессии: %d", len(s))
	}
	if w := e.do("POST", "/me/sessions/revoke-all", j1, url.Values{}); w.Code != http.StatusForbidden {
		t.Fatalf("без метки: %d", w.Code)
	}
	if s, _ := e.st.ListWebSessions(ctx, "bob"); len(s) != 3 {
		t.Fatalf("без метки ничего не закрывается: %d", len(s))
	}
	w := e.do("POST", "/me/sessions/revoke-all", j1, url.Values{"csrf": {e.csrf(j1)}})
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/me#sessions" {
		t.Fatalf("выйти везде: %d → %s", w.Code, w.Header().Get("Location"))
	}
	mustContain(t, e.flash(j1, "/me"), "закрыто сессий — 2")
	for i, j := range []jar{j2, j3, legacy} {
		if w := e.do("GET", "/me", j, nil); w.Code != http.StatusSeeOther {
			t.Errorf("браузер %d после «выйти везде»: %d", i+2, w.Code)
		}
	}
	for name, j := range map[string]jar{"текущий браузер": j1, "чужой аккаунт": alice} {
		if w := e.do("GET", "/me", j, nil); w.Code != http.StatusOK {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	if s, _ := e.st.ListWebSessions(ctx, "bob"); len(s) != 1 || s[0].ID != sessionID(j1) {
		t.Fatalf("осталась только текущая сессия: %+v", s)
	}
	if _, err := e.st.LookupToken(ctx, devRaw); err != nil {
		t.Fatalf("токен устройства «выйти везде» не трогает: %v", err)
	}
}

// W2: cookie старого образца на токен устройства человека пересаживается на свою веб-сессию; на токен бота
// или токен одного хаба — сбрасывается.
func TestLegacyCookie(t *testing.T) {
	ctx := context.Background()
	e := newAccessEnv(t, false)
	_, dev := e.tokenID("bob", "device", "")
	j := e.forgeCookie(dev, time.Now().Add(-time.Hour))
	if w := e.do("GET", "/me", j, nil); w.Code != http.StatusOK {
		t.Fatalf("cookie старого образца: %d", w.Code)
	}
	nid := sessionID(j)
	if nid == dev {
		t.Fatal("cookie должна пересесть на свою сессию")
	}
	if ws, err := e.st.GetWebSession(ctx, nid); err != nil || ws.Kind != "web" || ws.Handle != "bob" {
		t.Fatalf("новая сессия: %+v %v", ws, err)
	}
	if w := e.do("GET", "/me", j, nil); w.Code != http.StatusOK || sessionID(j) != nid {
		t.Fatalf("после пересадки — та же сессия: %d %s", w.Code, sessionID(j))
	}

	if err := e.h.svc.CreateBot(ctx, "me-alice", "ci-bot", "CI", "alice"); err != nil {
		t.Fatal(err)
	}
	_, botDev := e.tokenID("ci-bot", "device", "")
	_, botTok := e.tokenID("ci-bot", "bot", "me-alice")
	_, hubTok := e.tokenID("bob", "device", "me-bob")
	for name, id := range map[string]string{"устройство бота": botDev, "токен бота": botTok, "токен на один хаб": hubTok} {
		j := e.forgeCookie(id, time.Now().Add(-time.Hour))
		if w := e.do("GET", "/me", j, nil); w.Code != http.StatusSeeOther || j[cookieName] != "" {
			t.Errorf("%s: %d, cookie %q", name, w.Code, j[cookieName])
		}
	}
	if s, _ := e.st.ListWebSessions(ctx, "ci-bot"); len(s) != 0 {
		t.Fatalf("боту сессия не заводится: %+v", s)
	}
}

// W2: срок скользящий — 30 дней от последнего использования; cookie продлевается; сессия, которой не
// пользовались 30 дней, не пускает даже с долгой cookie, и её строка отзывается.
func TestSessionSlidingExpiry(t *testing.T) {
	ctx := context.Background()
	e := newAccessEnv(t, false)
	base := time.Now()
	clock := base
	e.h.now = func() time.Time { return clock }
	bob := e.login("bob")
	first := bob[cookieName]
	id := sessionID(bob)
	day := 24 * time.Hour

	clock = base.Add(20 * day)
	if w := e.do("GET", "/me", bob, nil); w.Code != http.StatusOK {
		t.Fatalf("через 20 дней: %d", w.Code)
	}
	if bob[cookieName] == first {
		t.Fatal("cookie должна продлиться")
	}
	if ws, _ := e.st.GetWebSession(ctx, id); ws == nil || ws.LastUsedAt.Before(clock.Add(-time.Minute)) {
		t.Fatalf("использование не отмечено: %+v", ws)
	}

	clock = base.Add(35 * day)
	if w := e.do("GET", "/me", jar{cookieName: first}, nil); w.Code != http.StatusSeeOther {
		t.Fatalf("непродлённая cookie через 35 дней: %d", w.Code)
	}
	if w := e.do("GET", "/me", bob, nil); w.Code != http.StatusOK {
		t.Fatalf("продлённая cookie через 35 дней: %d", w.Code)
	}

	clock = base.Add(66 * day) // последний раз — на 35-й день
	if w := e.do("GET", "/me", e.forgeCookie(id, clock.Add(-day)), nil); w.Code != http.StatusSeeOther {
		t.Fatalf("сессия без дела 31 день пустила: %d", w.Code)
	}
	if _, err := e.st.GetWebSession(ctx, id); err == nil {
		t.Fatal("заброшенная сессия должна быть отозвана")
	}
}

// W13: ссылка из Telegram гасится только кнопкой на странице подтверждения с меткой из cookie браузера.
func TestTelegramLoginConfirm(t *testing.T) {
	ctx := context.Background()
	e := newAccessEnv(t, false)
	e.h.Telegram = &fakeTG{}
	code, err := e.st.NewTelegramCode(ctx, "bob", "login", 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ { // предпросмотр мессенджера
		if w := e.do("GET", "/login/tg/"+code, jar{}, nil); w.Code != http.StatusOK {
			t.Fatalf("страница подтверждения: %d", w.Code)
		} else {
			mustContain(t, w.Body.String(), "Войти как bob", `action="/login/tg/`+code+`"`)
		}
	}
	w := e.do("POST", "/login/tg/"+code, jar{}, url.Values{"k": {"0123456789abcdef0123456789abcdef"}})
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login/tg/"+code+"?retry=1" {
		t.Fatalf("чужая форма: %d → %s", w.Code, w.Header().Get("Location"))
	}
	j := jar{}
	m := reNonce.FindStringSubmatch(e.do("GET", "/login/tg/"+code, j, nil).Body.String())
	if m == nil {
		t.Fatal("нет метки формы")
	}
	if w := e.do("POST", "/login/tg/"+code, j, url.Values{"k": {m[1]}}); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/inbox" || j[cookieName] == "" {
		t.Fatalf("вход по ссылке из Telegram: %d → %s", w.Code, w.Header().Get("Location"))
	}
	if w := e.do("GET", "/login/tg/"+code, jar{}, nil); w.Code != http.StatusGone {
		t.Fatalf("ссылка после входа: %d", w.Code)
	}
	if s, _ := e.st.ListWebSessions(ctx, "bob"); len(s) != 1 || !strings.HasPrefix(s[0].Name, "вход через Telegram") {
		t.Fatalf("сессия входа из Telegram: %+v", s)
	}
	// W14: ответ на просьбу о ссылке один и тот же, есть логин или нет
	for _, who := range []string{"bob", "nobody", "ci-bot"} {
		if w := e.do("POST", "/login/telegram", nil, url.Values{"handle": {who}}); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login?ok=tg" {
			t.Errorf("«%s»: %d → %s", who, w.Code, w.Header().Get("Location"))
		}
	}
}

// W3: админ хаба не трогает владельца и других админов; цель — участник; ошибки не превращаются в «успех».
func TestMemberActionRights(t *testing.T) {
	ctx := context.Background()
	e := newTeamEnv(t)
	alice, bob, dave := e.login("alice"), e.login("bob"), e.login("dave")
	act := func(j jar, who string, form url.Values) (int, string) {
		return e.fetch("/h/team/members/"+who, j, form)
	}
	for _, c := range []struct {
		name, who string
		form      url.Values
		want      string
	}{
		{"админ убирает владельца", "alice", url.Values{"do": {"remove"}}, "владелец хаба"},
		{"админ разжалует владельца", "alice", url.Values{"role": {"member"}}, "владелец хаба"},
		{"админ «передаёт» владение от владельца", "alice", url.Values{"role": {"owner"}}, "владелец хаба"},
		{"админ разжалует админа", "carol", url.Values{"role": {"member"}}, "админов меняет и убирает владелец"},
		{"админ убирает админа", "carol", url.Values{"do": {"remove"}}, "админов меняет и убирает владелец"},
		{"админ назначает админа", "dave", url.Values{"role": {"admin"}}, "админов назначает владелец"},
		{"админ передаёт владение", "dave", url.Values{"role": {"owner"}}, "владение передаёт только владелец"},
		{"не участник", "ghost", url.Values{"role": {"member"}}, "не участник хаба"},
		{"себя", "bob", url.Values{"role": {"member"}}, "себя менять нельзя"},
	} {
		if code, msg := act(bob, c.who, c.form); code != http.StatusUnprocessableEntity || !strings.Contains(msg, c.want) {
			t.Errorf("%s: %d %q", c.name, code, msg)
		}
	}
	for who, want := range map[string]string{"alice": "owner", "carol": "admin", "dave": "member", "ghost": ""} {
		if got := e.role("team", who); got != want {
			t.Errorf("роль %s: %q, ждали %q", who, got, want)
		}
	}
	evs, _ := e.st.ListEvents(ctx, "team", 0, 1000)
	for _, ev := range evs {
		if ev.Type == "member.role" || ev.Type == "member.removed" || ev.Type == "hub.transferred" {
			t.Errorf("отказ не должен оставлять событие: %+v", ev)
		}
	}
	// участник ничем не управляет
	if code, _ := act(dave, "carol", url.Values{"do": {"remove"}}); code != http.StatusForbidden {
		t.Errorf("участник убрал админа: %d", code)
	}
	// что можно: админ убирает участника, владелец разжалует админа
	if code, msg := act(bob, "dave", url.Values{"do": {"remove"}}); code != http.StatusOK || e.role("team", "dave") != "" {
		t.Errorf("админ убирает участника: %d %q", code, msg)
	}
	if code, msg := act(alice, "carol", url.Values{"role": {"member"}}); code != http.StatusOK || e.role("team", "carol") != "member" {
		t.Errorf("владелец разжалует админа: %d %q", code, msg)
	}
}

// W4: отправитель вебхука — только бот: при заведении (форма и список в настройках) и при доставке.
func TestHookSenderMustBeBot(t *testing.T) {
	ctx := context.Background()
	e := newTeamEnv(t)
	alice, dave := e.login("alice"), e.login("dave")
	if code, msg := e.fetch("/h/team/hooks", alice, url.Values{"bot": {"bob"}, "name": {"ci"}}); code != http.StatusUnprocessableEntity || !strings.Contains(msg, "только бот") {
		t.Fatalf("вебхук от человека: %d %q", code, msg)
	}
	if code, msg := e.fetch("/h/team/hooks", dave, url.Values{"bot": {"__new__"}, "bot_new": {"dave-bot"}}); code != http.StatusUnprocessableEntity || !strings.Contains(msg, "админ") {
		t.Fatalf("вебхук от участника: %d %q", code, msg)
	}
	if hooks, _ := e.st.ListHooks(ctx, "team"); len(hooks) != 0 {
		t.Fatalf("вебхуков быть не должно: %+v", hooks)
	}
	if code, msg := e.fetch("/h/team/hooks", alice, url.Values{"bot": {"__new__"}, "bot_new": {"gh-bot"}, "name": {"GitHub"}}); code != http.StatusOK {
		t.Fatalf("вебхук от нового бота: %d %q", code, msg)
	}
	hooks, _ := e.st.ListHooks(ctx, "team")
	if len(hooks) != 1 || hooks[0].Bot != "gh-bot" {
		t.Fatalf("вебхук: %+v", hooks)
	}
	page := e.do("GET", "/h/team/settings", alice, nil).Body.String()
	i := strings.Index(page, `<select id="hkbot"`)
	if i < 0 {
		t.Fatal("нет списка отправителей вебхука")
	}
	mustContain(t, page, `data-confirm="Удалить хаб team со всеми письмами, вложениями и секретами? Участники потеряют к нему доступ. Необратимо."`)
	senders := page[i : i+strings.Index(page[i:], "</select>")]
	mustContain(t, senders, `<option value="gh-bot" selected>gh-bot (бот)</option>`)
	for _, human := range []string{"alice", "bob", "carol", "dave"} {
		if strings.Contains(senders, `value="`+human+`"`) {
			t.Errorf("человек %s в списке отправителей вебхука", human)
		}
	}

	// вебхук на человека, заведённый до проверки, при доставке отказывает и письма не пишет
	legacy, err := e.st.CreateHook(ctx, "team", "bob", "all", "note", "legacy", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if w := e.raw("POST", "/v1/hooks/"+legacy.ID, "Деплой прошёл", "X-Hook-Secret", legacy.Secret, "Accept", "text/plain"); w.Code != http.StatusConflict {
		t.Fatalf("доставка от человека: %d %s", w.Code, w.Body.String())
	}
	if rows, _ := e.st.ListMessages(ctx, "team", 10); len(rows) != 0 {
		t.Fatalf("письмо от человека через вебхук: %+v", rows)
	}
	if w := e.raw("POST", "/v1/hooks/"+hooks[0].ID, "Деплой прошёл", "X-Hook-Secret", hooks[0].Secret, "Accept", "text/plain"); w.Code != http.StatusCreated {
		t.Fatalf("доставка от бота: %d %s", w.Code, w.Body.String())
	}
	if rows, _ := e.st.ListMessages(ctx, "team", 10); len(rows) != 1 || rows[0].FromHandle != "gh-bot" {
		t.Fatalf("письмо от бота: %+v", rows)
	}
}

// W7/W11/W12: повторное принятие не меняет роль и не списывает ссылку; приглашение с ролью admin — только
// от владельца; число использований ограничено.
func TestInviteReacceptAndLimits(t *testing.T) {
	ctx := context.Background()
	e := newTeamEnv(t)
	alice, bob, dave := e.login("alice"), e.login("bob"), e.login("dave")
	invite := func(j jar, form url.Values) (int, string) {
		form.Set("csrf", e.csrf(j))
		w := e.do("POST", "/h/team/invites", j, form, "X-Requested-With", "fetch")
		if w.Code == http.StatusSeeOther {
			loc := w.Header().Get("Location")
			return w.Code, loc[strings.Index(loc, "invite=")+len("invite="):]
		}
		return w.Code, w.Body.String()
	}
	if code, msg := invite(bob, url.Values{"role": {"admin"}}); code != http.StatusUnprocessableEntity || !strings.Contains(msg, "только владелец") {
		t.Fatalf("админ выписал приглашение админом: %d %s", code, msg)
	}
	if code, msg := invite(alice, url.Values{"max_uses": {"51"}}); code != http.StatusUnprocessableEntity || !strings.Contains(msg, "не больше 50") {
		t.Fatalf("51 использование: %d %s", code, msg)
	}
	code, adminInv := invite(alice, url.Values{"role": {"admin"}, "max_uses": {"5"}})
	if code != http.StatusSeeOther {
		t.Fatalf("приглашение админом от владельца: %d %s", code, adminInv)
	}
	_, memberInv := invite(alice, url.Values{"role": {"member"}, "max_uses": {"5"}})

	for _, c := range []struct {
		who  jar
		name string
		inv  string
		want string
	}{{dave, "dave", adminInv, "member"}, {bob, "bob", memberInv, "admin"}} {
		w := e.do("POST", "/j/"+c.inv, c.who, url.Values{"csrf": {e.csrf(c.who)}})
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/h/team" {
			t.Fatalf("%s принимает приглашение повторно: %d → %s", c.name, w.Code, w.Header().Get("Location"))
		}
		mustContain(t, e.flash(c.who, "/h/team"), "ты уже в хабе team")
		if got := e.role("team", c.name); got != c.want {
			t.Errorf("роль %s после повторного приглашения: %q, ждали %q", c.name, got, c.want)
		}
		if inv, err := e.st.GetInvite(ctx, c.inv); err != nil || inv.Uses != 0 {
			t.Errorf("повторное принятие не списывает ссылку: %+v %v", inv, err)
		}
	}
	// без метки CSRF вошедший приглашение не принимает
	if w := e.do("POST", "/j/"+adminInv, dave, url.Values{}); w.Code != http.StatusForbidden {
		t.Fatalf("принятие без метки: %d", w.Code)
	}
}

// W12: одноразовое приглашение, два одновременных POST — ровно один аккаунт; хаб полон — аккаунт не заводится
// и ссылка не сгорает; W10: логин в нижнем регистре, имя без «|» и переводов строк.
func TestInviteClaimAtomic(t *testing.T) {
	ctx := context.Background()
	e := newTeamEnv(t) // в team 4 участника из 5 по лимитам free, в me-alice — один
	inv, err := e.st.NewInvite(ctx, "me-alice", "member", "alice", time.Hour, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	handles := []string{"Erin", "Frank"}
	codes := make([]int, len(handles))
	locs := make([]string, len(handles))
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, handle := range handles {
		wg.Add(1)
		go func(i int, handle string) {
			defer wg.Done()
			form := url.Values{"handle": {handle}, "name": {handle + " | admin\r\nстрока"}}
			r := httptest.NewRequest("POST", "/j/"+inv.Code, strings.NewReader(form.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.RemoteAddr = "127.0.0.1:40000"
			r.Header.Set("X-Forwarded-For", fmt.Sprintf("192.0.2.%d", 10+i))
			<-start
			w := httptest.NewRecorder()
			e.mux.ServeHTTP(w, r)
			codes[i], locs[i] = w.Code, w.Header().Get("Location")
		}(i, handle)
	}
	close(start)
	wg.Wait()
	ok, gone := 0, 0
	for i := range handles {
		switch {
		case codes[i] == http.StatusSeeOther && locs[i] == "/h/me-alice":
			ok++
		case codes[i] == http.StatusGone:
			gone++
		}
	}
	if ok != 1 || gone != 1 {
		t.Fatalf("одноразовое приглашение: коды %v, адреса %q", codes, locs)
	}
	var made []string
	for _, h := range []string{"erin", "frank", "Erin", "Frank"} {
		if e.st.AccountExists(ctx, h) {
			made = append(made, h)
		}
	}
	if len(made) != 1 || made[0] != strings.ToLower(made[0]) {
		t.Fatalf("аккаунтов по одноразовому приглашению: %v", made)
	}
	want := map[string]string{"erin": "Erin admin строка", "frank": "Frank admin строка"}[made[0]]
	if acc, err := e.st.GetAccount(ctx, made[0]); err != nil || acc.Name != want {
		t.Errorf("имя: %+v, ждали %q", acc, want)
	}
	if e.role("me-alice", made[0]) != "member" {
		t.Errorf("новичок не в хабе: %q", e.role("me-alice", made[0]))
	}
	if got, err := e.st.GetInvite(ctx, inv.Code); err == nil {
		t.Errorf("одноразовое приглашение должно быть исчерпано: %+v", got)
	}
	// само списание — условный запрос: из 20 одновременных попыток на 3 места проходят 3 (без regMu)
	multi, _ := e.st.NewInvite(ctx, "me-alice", "member", "alice", time.Hour, 3, "")
	var mu sync.Mutex
	claimed := 0
	var cw sync.WaitGroup
	for i := 0; i < 20; i++ {
		cw.Add(1)
		go func() {
			defer cw.Done()
			if ok, err := e.st.ClaimInvite(ctx, multi.Code); err == nil && ok {
				mu.Lock()
				claimed++
				mu.Unlock()
			}
		}()
	}
	cw.Wait()
	if claimed != 3 {
		t.Fatalf("списаний по приглашению на 3 места: %d", claimed)
	}

	// хаб полон (5 из 5): аккаунт не заводится, ссылка цела
	if err := e.h.svc.AddMember(ctx, "team", made[0], "member"); err != nil {
		t.Fatal(err)
	}
	full, _ := e.st.NewInvite(ctx, "team", "member", "alice", time.Hour, 1, "")
	w := e.do("POST", "/j/"+full.Code, jar{}, url.Values{"handle": {"gina"}})
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/j/"+full.Code {
		t.Fatalf("регистрация в полный хаб: %d → %s", w.Code, w.Header().Get("Location"))
	}
	if e.st.AccountExists(ctx, "gina") {
		t.Fatal("аккаунт без хаба остался")
	}
	if got, err := e.st.GetInvite(ctx, full.Code); err != nil || got.Uses != 0 {
		t.Fatalf("ссылка сгорела впустую: %+v %v", got, err)
	}
}

// W15: дедлайн long-poll срабатывает, помощники не копятся; изменение хаба будит сразу.
func TestWaitAnyDeadline(t *testing.T) {
	never := make(chan struct{})
	chans := []<-chan struct{}{never, never, never}
	base := runtime.NumGoroutine()
	for i := 0; i < 20; i++ {
		start := time.Now()
		if waitAny(context.Background(), chans, start.Add(30*time.Millisecond)) {
			t.Fatal("без изменений waitAny должен вернуть false")
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("дедлайн не сработал: %v", d)
		}
	}
	for i := 0; i < 100 && runtime.NumGoroutine() > base+2; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > base+2 {
		t.Fatalf("помощники waitAny копятся: было %d горутин, стало %d", base, n)
	}
	woke := make(chan struct{})
	close(woke)
	if !waitAny(context.Background(), []<-chan struct{}{never, woke}, time.Now().Add(time.Minute)) {
		t.Fatal("изменение хаба должно будить")
	}
}

// W18: админ сервиса не отключает и не разжалует себя; ботов на человека
// не больше maxBotsPerOwner; логин, на который выписано именное приглашение, боту не достаётся.
func TestSmallGuards(t *testing.T) {
	ctx := context.Background()
	e := newTeamEnv(t)
	alice, bob := e.login("alice"), e.login("bob")
	e.do("POST", "/admin/users/alice", alice, url.Values{"csrf": {e.csrf(alice)}, "plan": {"free"}, "invite_quota": {"-1"}, "disabled": {"1"}})
	if acc, err := e.st.GetAccountInfo(ctx, "alice"); err != nil || !acc.IsAdmin || e.st.AccountDisabled(ctx, "alice") {
		t.Fatalf("админ отключил или разжаловал себя: %+v %v", acc, err)
	}

	if _, err := e.st.NewInvite(ctx, "team", "member", "alice", time.Hour, 1, "reserved"); err != nil {
		t.Fatal(err)
	}
	if code, msg := e.fetch("/h/team/bots", bob, url.Values{"handle": {"Reserved"}}); code != http.StatusUnprocessableEntity || !strings.Contains(msg, "занят") {
		t.Fatalf("бот на логин из именного приглашения: %d %q", code, msg)
	}
	for i := 0; i < maxBotsPerOwner; i++ {
		if err := e.st.CreateBot(ctx, fmt.Sprintf("b%02d-bot", i), "", "bob"); err != nil {
			t.Fatal(err)
		}
	}
	if code, msg := e.fetch("/h/team/bots", bob, url.Values{"handle": {"one-more-bot"}}); code != http.StatusUnprocessableEntity || !strings.Contains(msg, "предел") {
		t.Fatalf("бот сверх предела: %d %q", code, msg)
	}
	if e.st.AccountExists(ctx, "one-more-bot") || e.st.AccountExists(ctx, "reserved") {
		t.Fatal("отказ не должен заводить аккаунт")
	}
}

// W6: перебор кода подключения упирается в лимит неудач по адресу; пока лимит исчерпан, не открывается
// и верный код; с другого адреса — открывается.
func TestPairCodeGuessLimited(t *testing.T) {
	ctx := context.Background()
	e := newAccessEnv(t, false)
	code, _, err := e.st.NewPairingCode(ctx, "bob", "", "")
	if err != nil {
		t.Fatal(err)
	}
	const ip = "198.18.0.77"
	for i := 0; i < 10; i++ {
		path := fmt.Sprintf("/pair/WRONG%02d", i)
		if i%2 == 1 {
			path += "/setup.sh"
		}
		if w := e.do("GET", path, nil, nil, "X-Forwarded-For", ip); w.Code != http.StatusGone {
			t.Fatalf("неверный код %d: %d", i, w.Code)
		}
	}
	if w := e.do("GET", "/pair/WRONG99", nil, nil, "X-Forwarded-For", ip); w.Code != http.StatusTooManyRequests {
		t.Fatalf("11-я неудача: %d", w.Code)
	}
	for _, p := range []string{"/pair/" + code, "/pair/" + code + "/setup.sh"} {
		if w := e.do("GET", p, nil, nil, "X-Forwarded-For", ip); w.Code != http.StatusTooManyRequests {
			t.Fatalf("верный код при исчерпанном лимите %s: %d", p, w.Code)
		}
	}
	w := e.do("GET", "/pair/"+code, nil, nil, "X-Forwarded-For", "198.18.0.78")
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("верный код с другого адреса: %d, Cache-Control %q", w.Code, w.Header().Get("Cache-Control"))
	}
}

// W18: регистрация, у которой не завёлся личный хаб, не оставляет аккаунт с занятым логином и не сжигает приглашение;
// наружу — общий текст без пути на диске.
func TestRegisterRollsBack(t *testing.T) {
	ctx := context.Background()
	e := newAccessEnv(t, false)
	if err := os.MkdirAll(e.h.svc.RepoPath("me-zed"), 0o755); err != nil { // личный хаб не заведётся: каталог занят
		t.Fatal(err)
	}
	inv, _ := e.st.NewInvite(ctx, "", "member", "alice", time.Hour, 1, "")
	w := e.do("POST", "/j/"+inv.Code, jar{}, url.Values{"handle": {"zed"}})
	if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), e.h.svc.RepoPath("me-zed")) {
		t.Fatalf("регистрация без личного хаба: %d %s", w.Code, w.Body.String())
	}
	mustContain(t, w.Body.String(), "внутренняя ошибка сервиса")
	if e.st.AccountExists(ctx, "zed") || e.st.HandleRetired(ctx, "zed") {
		t.Fatal("аккаунт без личного хаба остался или логин выведен из оборота")
	}
	if got, err := e.st.GetInvite(ctx, inv.Code); err != nil || got.Uses != 0 {
		t.Fatalf("приглашение сгорело: %+v %v", got, err)
	}
	if err := os.RemoveAll(e.h.svc.RepoPath("me-zed")); err != nil {
		t.Fatal(err)
	}
	if w := e.do("POST", "/j/"+inv.Code, jar{}, url.Values{"handle": {"zed"}}); w.Code != http.StatusSeeOther || !e.st.AccountExists(ctx, "zed") {
		t.Fatalf("повторная регистрация: %d", w.Code)
	}
}

// Шаблоны без инлайн-скриптов и обработчиков on…=: CSP запрещает их (script-src 'self'),
// подтверждения — атрибутом data-confirm, остальное — в app.js.
func TestTemplatesWithoutInlineJS(t *testing.T) {
	inline := regexp.MustCompile(`(?i)\son[a-z]+\s*=|<script(?:\s[^>]*)?>\s*[^<\s]|javascript:`)
	names, err := fs.Glob(assets, "templates/*.html")
	if err != nil || len(names) < 10 {
		t.Fatalf("шаблоны: %v %d", err, len(names))
	}
	for _, name := range names {
		b, err := assets.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if m := inline.Find(b); m != nil {
			t.Errorf("%s: инлайн-скрипт %q", name, m)
		}
	}
	w := httptest.NewRecorder()
	SecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})).ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	csp := w.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self';") {
		t.Errorf("CSP: script-src должен быть только 'self': %s", csp)
	}
}

func TestCleanName(t *testing.T) {
	for in, want := range map[string]string{
		"Боб":                    "Боб",
		"  Bob   |  Evil\r\nx  ": "Bob Evil x",
		"a\x00b\x1bc":            "a b c",
		"zero" + string(rune(0x200b)) + "width" + string(rune(0x202e)) + "RL": "zerowidthRL", // невидимые и смена направления
		strings.Repeat("я", 100): strings.Repeat("я", maxNameLen),
		"| | |":                  "",
	} {
		if got := cleanName(in); got != want {
			t.Errorf("cleanName(%q) = %q, ждали %q", in, got, want)
		}
	}
}

// W16: письмо старше окна списка (1000 последних строк индекса) открывается.
func TestThreadBeyondListWindow(t *testing.T) {
	ctx := context.Background()
	e := newTeamEnv(t)
	alice := e.login("alice")
	if code, msg := e.fetch("/h/team/send", alice, url.Values{"to": {"all"}, "kind": {"note"}, "slug": {"old-letter"}, "title": {"Старое письмо"}, "body": {"текст старого письма"}}); code != http.StatusOK {
		t.Fatalf("письмо: %d %s", code, msg)
	}
	rows, _ := e.st.ListMessages(ctx, "team", 10)
	if len(rows) != 1 {
		t.Fatalf("письмо в индексе: %+v", rows)
	}
	file := rows[0].File
	err := e.st.Batch(ctx, func(tx *store.Tx) error {
		for i := 0; i < 1000; i++ {
			if err := tx.UpsertMessage(&store.MessageRow{Hub: "team", File: fmt.Sprintf("2026-12-01T000000Z-fill-%04d.md", i), Dir: "all", FromHandle: "bob", ToLabel: "all",
				Kind: "note", Title: "заполнитель", Date: "2026-12-01T00:00:00Z", Status: "open", SeqCreated: int64(100000 + i), SeqUpdated: int64(100000 + i)}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	window, _ := e.st.ListMessages(ctx, "team", 1000)
	for _, m := range window {
		if m.File == file {
			t.Fatal("письмо должно быть за окном списка")
		}
	}
	w := e.do("GET", "/h/team/m/"+file, alice, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("письмо за окном: %d", w.Code)
	}
	mustContain(t, w.Body.String(), "Старое письмо", "текст старого письма")
	if w := e.do("GET", "/h/team/m/no-such-letter.md", alice, nil); w.Code != http.StatusNotFound {
		t.Fatalf("несуществующее письмо: %d", w.Code)
	}
}
