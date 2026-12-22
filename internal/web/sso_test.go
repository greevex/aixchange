package web

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/store"
)

// fakeIDP — поставщик входа для тестов: настоящие подписи RS256, проверка PKCE и секрета клиента.
type fakeIDP struct {
	t      *testing.T
	srv    *httptest.Server
	key    *rsa.PrivateKey
	claims map[string]any // что сказать о человеке
	nonce  string
	challenge,
	aud string
	breakSig bool
}

func newFakeIDP(t *testing.T) *fakeIDP {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &fakeIDP{t: t, key: key, aud: "aix"}
	b64 := base64.RawURLEncoding.EncodeToString
	mux := http.NewServeMux()
	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		u := p.srv.URL
		writeJSON(w, map[string]any{"issuer": u, "authorization_endpoint": u + "/auth", "token_endpoint": u + "/token", "jwks_uri": u + "/keys", "userinfo_endpoint": u + "/me",
			"id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"keys": []any{map[string]any{"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "k", "n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes())}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		id, sec, _ := r.BasicAuth()
		if id == "" {
			id, sec = r.Form.Get("client_id"), r.Form.Get("client_secret")
		}
		if r.Form.Get("code") != "good" || id != "aix" || sec != "s3cret" || b64(sum[:]) != p.challenge {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": "invalid_grant"})
			return
		}
		body := map[string]any{"iss": p.srv.URL, "aud": p.aud, "exp": time.Now().Add(time.Minute).Unix(), "iat": time.Now().Unix(), "nonce": p.nonce}
		for k, v := range p.claims {
			body[k] = v
		}
		raw, _ := json.Marshal(body)
		head := b64([]byte(`{"alg":"RS256","kid":"k"}`)) + "." + b64(raw)
		h := sha256.Sum256([]byte(head))
		sig, _ := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, h[:])
		if p.breakSig {
			sig[0] ^= 1
		}
		writeJSON(w, map[string]any{"access_token": "at", "token_type": "Bearer", "expires_in": 60, "id_token": head + "." + b64(sig)})
	})
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	return p
}

// login проходит вход целиком; mangle правит адрес возврата.
func (p *fakeIDP) login(e *accessEnv, j jar, start string, mangle func(url.Values)) *httptest.ResponseRecorder {
	p.t.Helper()
	w := e.do("GET", start, j, nil)
	to, err := url.Parse(w.Header().Get("Location"))
	if w.Code != http.StatusSeeOther || err != nil || !strings.HasPrefix(to.String(), p.srv.URL+"/auth?") {
		p.t.Fatalf("%s: %d %s %s", start, w.Code, w.Header().Get("Location"), w.Body.String())
	}
	q := to.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("redirect_uri") != "http://x.test/login/sso/callback" {
		p.t.Fatalf("запрос входа: %v", q)
	}
	p.nonce, p.challenge = q.Get("nonce"), q.Get("code_challenge")
	back := url.Values{"code": {"good"}, "state": {q.Get("state")}}
	if mangle != nil {
		mangle(back)
	}
	return e.do("GET", "/login/sso/callback?"+back.Encode(), j, nil)
}

func person(sub, login, email string, groups ...string) map[string]any {
	c := map[string]any{"sub": sub, "preferred_username": login, "email": email, "email_verified": true, "name": "Имя " + login}
	if groups != nil {
		c["groups"] = groups
	}
	return c
}

func ssoEnv(t *testing.T) (*accessEnv, *fakeIDP) {
	e, p := newTeamEnv(t), newFakeIDP(t)
	s, err := NewSSO(SSOConfig{Issuer: p.srv.URL, ClientID: "aix", ClientSecret: "s3cret", Name: "Корп"}, "http://x.test")
	if err != nil {
		t.Fatal(err)
	}
	e.h.SSO = s
	return e, p
}

func (e *accessEnv) who(j jar) string {
	r := httptest.NewRequest("GET", "/", nil)
	for k, v := range j {
		r.AddCookie(&http.Cookie{Name: k, Value: v})
	}
	if t := e.h.user(r); t != nil {
		return t.Handle
	}
	return ""
}

// Вход через поставщика: первый раз заводит аккаунт, группы дают хабы, выход из группы их забирает; права
// администратора — по группе, но последний администратор прав не теряет.
func TestSSOLogin(t *testing.T) {
	ctx := context.Background()
	e, p := ssoEnv(t)
	alice := e.login("alice")
	c := e.csrf(alice)
	post := func(path string, f url.Values) string {
		f.Set("csrf", c)
		e.do("POST", path, alice, f)
		return e.flash(alice, "/admin/groups")
	}
	mustContain(t, post("/admin/groups", url.Values{"name": {"backend"}, "title": {"Разработка"}, "sso_name": {"dev"}}), "группа сохранена", "Разработка")
	mustContain(t, post("/admin/groups/backend/hub", url.Values{"hub": {"team"}, "role": {"member"}}), "хаб team")

	mustContain(t, e.do("GET", "/login", jar{}, nil).Body.String(), "Войти через Корп", "Или токеном устройства")
	p.claims = person("u-1", "Ivan.Petrov", "ivan@corp.test", "/dev", "other")
	ivan := jar{}
	w := p.login(e, ivan, "/login/sso?next=/hubs", nil)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/hubs" || e.who(ivan) != "ivan.petrov" {
		t.Fatalf("первый вход: %d %s %q %s", w.Code, w.Header().Get("Location"), e.who(ivan), w.Body.String())
	}
	if m, err := e.st.GetMember(ctx, "team", "ivan.petrov"); err != nil || m.Role != "member" {
		t.Fatalf("хаб группы: %+v %v", m, err)
	}
	// второй вход — тот же аккаунт, даже если у поставщика сменились логин и почта; группы больше нет — нет и хаба
	p.claims = person("u-1", "petrov", "petrov@corp.test")
	p.claims["_claim_names"] = map[string]any{"groups": "src1"} // список не поместился — судить не по чему
	p.login(e, ivan, "/login/sso", nil)
	if _, err := e.st.GetMember(ctx, "team", "ivan.petrov"); err != nil {
		t.Error("список групп не пришёл, а хаб отобран")
	}
	p.claims = person("u-1", "petrov", "petrov@corp.test") // Keycloak: групп нет — нет и поля
	p.login(e, ivan, "/login/sso", nil)
	if e.who(ivan) != "ivan.petrov" {
		t.Fatalf("второй вход: %s", e.who(ivan))
	}
	if _, err := e.st.GetMember(ctx, "team", "ivan.petrov"); err == nil {
		t.Error("вышел из группы, а в хабе остался")
	}
	// тёзка получает другой логин
	p.claims = person("u-2", "ivan.petrov", "ivan2@corp.test")
	second := jar{}
	if p.login(e, second, "/login/sso", nil); e.who(second) != "ivan.petrov2" {
		t.Errorf("тёзка: %q", e.who(second))
	}
	// права администратора по группе
	e.do("POST", "/admin/org", alice, url.Values{"csrf": {c}, "sso_create": {"1"}, "sso_admin_group": {"admins"}, "audit_days": {"30"}})
	p.claims = person("u-2", "ivan.petrov", "ivan2@corp.test", "admins")
	p.login(e, second, "/login/sso", nil)
	if a, _ := e.st.GetAccountInfo(ctx, "ivan.petrov2"); !a.IsAdmin {
		t.Error("группа администраторов прав не дала")
	}
	if err := e.st.SetAccount(ctx, "alice", "free", -1, false, false); err != nil {
		t.Fatal(err)
	}
	p.claims = person("u-2", "ivan.petrov", "ivan2@corp.test")
	p.login(e, second, "/login/sso", nil)
	if a, _ := e.st.GetAccountInfo(ctx, "ivan.petrov2"); !a.IsAdmin {
		t.Error("последний администратор остался без прав")
	}
	if err := e.st.SetAccount(ctx, "alice", "free", -1, true, false); err != nil {
		t.Fatal(err)
	}
	p.login(e, second, "/login/sso", nil)
	if a, _ := e.st.GetAccountInfo(ctx, "ivan.petrov2"); a.IsAdmin {
		t.Error("вышел из группы администраторов, а права остались")
	}
}

// Подделки и чужие входы не проходят: состояние, nonce, подпись, получатель, чужой домен, отключённый аккаунт,
// занятая почта.
func TestSSORefuses(t *testing.T) {
	ctx := context.Background()
	e, p := ssoEnv(t)
	p.claims = person("u-1", "ivan", "ivan@corp.test")
	bad := func(name string, want int, text string, mangle func(url.Values), before func()) {
		t.Helper()
		if before != nil {
			before()
		}
		j := jar{}
		w := p.login(e, j, "/login/sso", mangle)
		if w.Code != want || !strings.Contains(w.Body.String(), text) || e.who(j) != "" {
			t.Errorf("%s: %d %q\n%s", name, w.Code, e.who(j), w.Body.String())
		}
	}
	bad("чужое состояние", 400, "не в этом браузере", func(q url.Values) { q.Set("state", "x") }, nil)
	bad("отказ поставщика", 403, "не подтвердил вход", func(q url.Values) { q.Set("error", "access_denied") }, nil)
	bad("чужой код", 502, "проверить вход", func(q url.Values) { q.Set("code", "stolen") }, nil)
	bad("чужой nonce", 502, "проверить вход", func(url.Values) { p.nonce = "other" }, nil)
	bad("чужой PKCE", 502, "проверить вход", func(url.Values) { p.challenge = "other" }, nil)
	bad("подпись", 502, "проверить вход", nil, func() { p.breakSig = true })
	p.breakSig = false
	bad("токен другому приложению", 502, "проверить вход", nil, func() { p.aud = "another" })
	p.aud = "aix"
	if w := e.do("GET", "/login/sso/callback?code=good&state=x", jar{}, nil); w.Code != 400 {
		t.Errorf("без начала входа: %d", w.Code)
	}
	bad("занятая почта", 403, "привяжи Корп", nil, func() { p.claims = person("u-9", "bobby", "bob@example.org") })
	if e.st.AccountExists(ctx, "bobby") {
		t.Error("завёлся второй аккаунт с той же почтой")
	}
	e.h.SSO.cfg.Domains = []string{"corp.test"}
	bad("чужой домен", 403, "не из доменов", nil, func() { p.claims = person("u-8", "eve", "eve@evil.test") })
	bad("неподтверждённая почта", 403, "не из доменов", nil, func() { p.claims = person("u-8", "eve", "eve@corp.test"); p.claims["email_verified"] = false })
	e.h.SSO.cfg.Domains = nil
	p.claims = person("u-1", "ivan", "ivan@corp.test")
	if p.login(e, jar{}, "/login/sso", nil); !e.st.AccountExists(ctx, "ivan") {
		t.Fatal("ivan не завёлся")
	}
	if err := e.st.SetAccount(ctx, "ivan", "free", -1, false, true); err != nil {
		t.Fatal(err)
	}
	bad("отключённый", 403, "отключён", nil, nil)
	if err := e.h.svc.SaveOrg(ctx, hub.Org{SSONoCreate: true, AuditDays: 30}, "alice"); err != nil {
		t.Fatal(err)
	}
	bad("новые не заводятся", 403, "заводит администратор", nil, func() { p.claims = person("u-7", "new", "new@corp.test") })
	for _, cfg := range []SSOConfig{{Issuer: "http://idp.corp.test", ClientID: "a", ClientSecret: "b"}, {Issuer: "https://idp.corp.test"}, {Issuer: "https://accounts.google.com", ClientID: "a", ClientSecret: "b"}} {
		if _, err := NewSSO(cfg, "http://x.test"); err == nil {
			t.Errorf("принято: %+v", cfg)
		}
	}
}

// Привязка к своему аккаунту, правило «только SSO» (запасной вход — ссылка администратора) и приостановка тех, кто
// давно не подтверждал вход, вместе с их агентами.
func TestSSOOnlyAndPause(t *testing.T) {
	ctx := context.Background()
	e, p := ssoEnv(t)
	alice, bob := e.login("alice"), e.login("bob")
	only := url.Values{"csrf": {e.csrf(alice)}, "sso_only": {"1"}, "sso_create": {"1"}, "sso_days": {"30"}, "audit_days": {"30"}}
	e.do("POST", "/admin/org", alice, only)
	mustContain(t, e.flash(alice, "/admin/org"), "сначала сам войди через Корп")
	p.claims = person("a-1", "alice", "alice@example.org")
	p.login(e, alice, "/login/sso?link=1", nil)
	mustContain(t, e.flash(alice, "/me"), "Корп привязан", "Привязан: alice@example.org")
	// чужой вход к своему аккаунту не привязать
	if w := p.login(e, bob, "/login/sso?link=1", nil); w.Code != 403 || !strings.Contains(w.Body.String(), "уже привязан к аккаунту alice") {
		t.Errorf("чужая привязка: %d %s", w.Code, w.Body.String())
	}
	early := jar{} // форма токена открыта до того, как включили правило
	form := e.do("GET", "/login", early, nil).Body.String()
	_, nonce, _ := strings.Cut(form, `name="k" value="`)
	nonce, _, _ = strings.Cut(nonce, `"`)
	e.do("POST", "/admin/org", alice, only)
	mustContain(t, e.flash(alice, "/admin/org"), "правила сохранены")
	tok, err := e.h.svc.IssueToken(ctx, store.TokenSpec{Handle: "alice", Name: "agent", Kind: "device"})
	if err != nil {
		t.Fatal(err)
	}
	if w := e.do("POST", "/login", early, url.Values{"token": {tok}, "k": {nonce}}); !strings.Contains(w.Header().Get("Location"), "error=sso") {
		t.Errorf("вход токеном: %d %s", w.Code, w.Header().Get("Location"))
	}
	mustContain(t, e.do("GET", "/login?error=sso", jar{}, nil).Body.String(), "входят только через Корп", "выпишет администратор")
	if strings.Contains(e.do("GET", "/login", jar{}, nil).Body.String(), `name="token"`) {
		t.Error("форма токена на месте")
	}
	own, _ := e.st.NewLoginLink(ctx, "bob", "device", "bob", "", time.Hour, false)
	if j, _ := e.useLink(own); e.who(j) != "" {
		t.Error("вошёл по своей ссылке в обход SSO")
	}
	adm, _ := e.st.NewLoginLink(ctx, "bob", "admin", "alice", "", time.Hour, false)
	if j, _ := e.useLink(adm); e.who(j) != "bob" {
		t.Error("ссылка администратора не пустила")
	}
	// агентов правило не касается, пока вход подтверждён; дольше срока — всё останавливается до нового входа
	api := func() int { return e.do("GET", "/v1/inbox", nil, nil, "Authorization", "Bearer "+tok).Code }
	if c := api(); c != 200 {
		t.Fatalf("агент: %d", c)
	}
	if err := e.st.SSOLogin(ctx, store.SSOIdentity{Issuer: p.srv.URL, Subject: "a-1", Handle: "alice", Email: "alice@example.org"}, -1); err != nil {
		t.Fatal(err)
	}
	w := e.do("GET", "/v1/inbox", nil, nil, "Authorization", "Bearer "+tok)
	if w.Code != 401 || !strings.Contains(w.Body.String(), "давно не подтверждал вход") {
		t.Errorf("приостановлен: %d %s", w.Code, w.Body.String())
	}
	if e.who(alice) != "" {
		t.Error("сессия приостановленного жива")
	}
	if p.login(e, alice, "/login/sso", nil); e.who(alice) != "alice" || api() != 200 {
		t.Errorf("после входа: %q %d", e.who(alice), api())
	}
}

// Группы без SSO: состав ведёт администратор; кого позвали в хаб лично, того группа не выгоняет и роль не меняет.
func TestGroups(t *testing.T) {
	ctx := context.Background()
	e := newTeamEnv(t)
	s := e.h.svc
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	role := func(h string) string {
		m, err := e.st.GetMember(ctx, "team", h)
		if err != nil {
			return ""
		}
		return m.Role
	}
	must(s.Register(ctx, "erin", "Erin", ""))
	must(s.Register(ctx, "KDoe", "K", ""))
	must(s.SaveGroup(ctx, "caps", "", ""))
	must(s.SetGroupMember(ctx, "caps", "kdoe", true))
	if g, _ := e.st.GroupsOf(ctx, "KDoe"); len(g) != 1 {
		t.Errorf("логин с заглавными: %v", g)
	}
	must(s.SaveGroup(ctx, "ops", "Опс", ""))
	must(s.SaveGroup(ctx, "leads", "", ""))
	for _, h := range []string{"erin", "dave"} { // dave уже в хабе по приглашению
		must(s.SetGroupMember(ctx, "ops", h, true))
	}
	add, _, err := s.SetGroupHub(ctx, "ops", "team", "member")
	if err != nil || add != 1 || role("erin") != "member" {
		t.Fatalf("хаб группе: %d %v %q", add, err, role("erin"))
	}
	must(s.SetGroupMember(ctx, "leads", "erin", true))
	_, _, err = s.SetGroupHub(ctx, "leads", "team", "admin")
	must(err)
	if role("erin") != "admin" {
		t.Errorf("старшая роль: %q", role("erin"))
	}
	must(s.SetGroupMember(ctx, "leads", "erin", false))
	if role("erin") != "member" {
		t.Errorf("роль после выхода из старшей: %q", role("erin"))
	}
	if _, err := s.DeleteGroup(ctx, "ops"); err != nil || role("erin") != "" || role("dave") != "member" {
		t.Errorf("группы нет: erin %q, dave %q, %v", role("erin"), role("dave"), err)
	}
	for _, slug := range []string{"me-alice", "нет"} {
		if _, _, err := s.SetGroupHub(ctx, "leads", slug, "member"); err == nil {
			t.Errorf("группе дан хаб %s", slug)
		}
	}
	if s.SetGroupMember(ctx, "leads", "nobody", true) == nil || s.SaveGroup(ctx, "Отдел", "", "") == nil {
		t.Error("принят несуществующий человек или кривое имя")
	}
	dave := e.login("dave")
	if w := e.do("GET", "/admin/groups", dave, nil); w.Code != 403 {
		t.Errorf("группы участнику: %d", w.Code)
	}
}
