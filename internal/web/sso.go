package web

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/ratelimit"
	"github.com/greevex/aixchange/internal/store"
)

// Вход через SSO (OpenID Connect): Keycloak, Google, Entra ID, Okta и другие. Включается настройками окружения; без
// них ничего не меняется. Поток — authorization code с PKCE; состояние входа живёт в подписанной cookie. Человек
// узнаётся по паре «издатель + sub»: почта может смениться или достаться другому, поэтому по ней аккаунт
// привязывается, только если так решила организация. Аккаунт, группы и права администратора — по правилам из
// /admin/org.

// SSOConfig — подключение к поставщику входа.
type SSOConfig struct {
	Issuer, ClientID, ClientSecret string
	Name                           string   // как назвать на кнопке: «Keycloak», «Google»
	Scopes                         []string // сверх openid profile email
	GroupsClaim                    string   // поле со списком групп
	Domains                        []string // только эти почтовые домены; пусто — все люди поставщика
}

// SSO — вход через поставщика; адреса и ключи поставщика читаются при первом обращении.
type SSO struct {
	cfg      SSOConfig
	redirect string
	client   *http.Client

	mu       sync.Mutex
	provider *oidc.Provider
}

// NewSSO проверяет настройки. publicURL — адрес сервиса: поставщик вернёт человека на <publicURL>/login/sso/callback.
func NewSSO(cfg SSOConfig, publicURL string) (*SSO, error) {
	if cfg.Issuer == "" {
		return nil, nil
	}
	u, err := url.Parse(cfg.Issuer)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost") {
		return nil, fmt.Errorf("SSO: адрес издателя должен быть https://…: %q", cfg.Issuer)
	}
	if cfg.ClientID == "" || cfg.ClientSecret == "" {
		return nil, errors.New("SSO: нужны AIXCHANGE_OIDC_CLIENT_ID и AIXCHANGE_OIDC_CLIENT_SECRET")
	}
	if cfg.Name == "" {
		cfg.Name = "SSO"
	}
	if cfg.GroupsClaim == "" {
		cfg.GroupsClaim = "groups"
	}
	if u.Host == "accounts.google.com" && len(cfg.Domains) == 0 {
		return nil, errors.New("SSO: у Google аккаунт есть у каждого — назови свои домены в AIXCHANGE_OIDC_DOMAINS, иначе войдёт кто угодно")
	}
	return &SSO{cfg: cfg, redirect: strings.TrimRight(publicURL, "/") + "/login/sso/callback", client: &http.Client{Timeout: 15 * time.Second}}, nil
}

// Describe — подключение словами для журнала сервера.
func (s *SSO) Describe() string {
	d := s.cfg.Name + " (" + s.cfg.Issuer + ")"
	if len(s.cfg.Domains) > 0 {
		d += ", домены " + strings.Join(s.cfg.Domains, ", ")
	}
	return d
}

func (s *SSO) ctx(ctx context.Context) context.Context { return oidc.ClientContext(ctx, s.client) }

// oauth — настройки обмена; поставщик опрашивается один раз, при неудаче — снова при следующем входе.
func (s *SSO) oauth(ctx context.Context) (*oauth2.Config, *oidc.Provider, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.provider == nil {
		// без отмены: ключи поставщика go-oidc потом обновляет этим же контекстом
		p, err := oidc.NewProvider(s.ctx(context.WithoutCancel(ctx)), s.cfg.Issuer)
		if err != nil {
			return nil, nil, err
		}
		s.provider = p
	}
	return &oauth2.Config{ClientID: s.cfg.ClientID, ClientSecret: s.cfg.ClientSecret, Endpoint: s.provider.Endpoint(), RedirectURL: s.redirect,
		Scopes: append([]string{oidc.ScopeOpenID, "profile", "email"}, s.cfg.Scopes...)}, s.provider, nil
}

// ssoPerson — кто вошёл, по словам поставщика.
type ssoPerson struct {
	Subject, Email, Name, Login string
	EmailOK                     bool     // поставщик подтвердил почту
	Groups                      []string // имена групп
	GroupsCut                   bool     // групп больше, чем поместилось в токен: списка нет, судить не по чему
}

func (s *SSO) person(claims map[string]any) ssoPerson {
	str := func(k string) string { v, _ := claims[k].(string); return strings.TrimSpace(v) }
	p := ssoPerson{Email: strings.ToLower(str("email")), Name: str("name"), Login: str("preferred_username")}
	switch v := claims["email_verified"].(type) {
	case bool:
		p.EmailOK = v
	case string:
		p.EmailOK = v == "true"
	}
	// Нет поля — нет групп: у вышедшего из последней группы Keycloak не присылает его вовсе.
	switch v := claims[s.cfg.GroupsClaim].(type) {
	case []any:
		for _, g := range v {
			if name, ok := g.(string); ok && name != "" {
				p.Groups = append(p.Groups, strings.TrimPrefix(name, "/")) // Keycloak умеет слать полный путь
			}
		}
	case string:
		p.Groups = append(p.Groups, strings.TrimPrefix(v, "/"))
	case nil: // Entra ID вместо длинного списка даёт ссылку на него
		more, _ := claims["_claim_names"].(map[string]any)
		_, p.GroupsCut = more[s.cfg.GroupsClaim]
	}
	return p
}

// allowed — пускать ли по домену почты.
func (s *SSO) allowed(p ssoPerson) bool {
	if len(s.cfg.Domains) == 0 {
		return true
	}
	_, domain, ok := strings.Cut(p.Email, "@")
	if !ok || !p.EmailOK {
		return false
	}
	for _, d := range s.cfg.Domains {
		if strings.EqualFold(d, domain) {
			return true
		}
	}
	return false
}

// --- состояние входа ----------------------------------------------------------------------------------

const (
	ssoCookie = "axo"
	ssoTTL    = 10 * time.Minute
)

type ssoState struct {
	State, Nonce, Verifier, Next string
	Link                         string // привязать к этому аккаунту (вошёл и нажал «Привязать»)
	Exp                          int64
}

func randomToken() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (h *Handler) putSSOState(w http.ResponseWriter, r *http.Request, st ssoState) {
	raw, _ := json.Marshal(st)
	v := base64.RawURLEncoding.EncodeToString(raw)
	// Lax, а не Strict: от поставщика человек возвращается переходом с чужого сайта
	http.SetCookie(w, &http.Cookie{Name: ssoCookie, Value: v + "." + h.sign("sso:"+v), Path: "/login/sso", MaxAge: int(ssoTTL.Seconds()), HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: secureCookie(r)})
}

func (h *Handler) takeSSOState(w http.ResponseWriter, r *http.Request) (ssoState, bool) {
	var st ssoState
	c, err := r.Cookie(ssoCookie)
	http.SetCookie(w, &http.Cookie{Name: ssoCookie, Value: "", Path: "/login/sso", MaxAge: -1})
	if err != nil {
		return st, false
	}
	v, sig, ok := strings.Cut(c.Value, ".")
	if !ok || !hmac.Equal([]byte(sig), []byte(h.sign("sso:"+v))) {
		return st, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(v)
	if err != nil || json.Unmarshal(raw, &st) != nil || h.now().Unix() > st.Exp || st.State == "" {
		return st, false
	}
	return st, true
}

// ssoOnly — на сайт только через SSO. Без подключённого SSO правило не действует: иначе войти не смог бы никто.
func (h *Handler) ssoOnly(ctx context.Context) bool { return h.SSO != nil && h.svc.Org(ctx).SSOOnly }

func (h *Handler) ssoName() string {
	if h.SSO == nil {
		return ""
	}
	return h.SSO.cfg.Name
}

const ssoOnlyMsg = "в этой организации на сайт входят только через SSO"

// --- вход ---------------------------------------------------------------------------------------------

// ssoStart отправляет человека к поставщику входа. ?link=1 — привязать к уже открытому аккаунту.
func (h *Handler) ssoStart(w http.ResponseWriter, r *http.Request) {
	if h.SSO == nil {
		h.notFound(w, r)
		return
	}
	oa, _, err := h.SSO.oauth(r.Context())
	if err != nil {
		log.Printf("sso: поставщик %s недоступен: %v", h.SSO.cfg.Issuer, err)
		h.fail(w, r, http.StatusBadGateway, h.SSO.cfg.Name+" сейчас не отвечает — попробуй через минуту")
		return
	}
	st := ssoState{State: randomToken(), Nonce: randomToken(), Verifier: oauth2.GenerateVerifier(), Next: safeNext(r.URL.Query().Get("next")), Exp: h.now().Add(ssoTTL).Unix()}
	if r.URL.Query().Get("link") == "1" {
		if t := h.user(r); t != nil {
			st.Link, st.Next = t.Handle, "/me#access"
		}
	}
	h.putSSOState(w, r, st)
	noStore(w)
	http.Redirect(w, r, oa.AuthCodeURL(st.State, oidc.Nonce(st.Nonce), oauth2.S256ChallengeOption(st.Verifier)), http.StatusSeeOther)
}

// ssoCallback принимает человека от поставщика: проверяет, что вход начат в этом браузере, меняет код на ID-токен
// (подпись, издатель, получатель, срок, nonce) и открывает сессию.
func (h *Handler) ssoCallback(w http.ResponseWriter, r *http.Request) {
	if h.SSO == nil {
		h.notFound(w, r)
		return
	}
	noStore(w)
	ctx, q, name := r.Context(), r.URL.Query(), h.SSO.cfg.Name
	refuse := func(status int, msg, why string) {
		if !loginLimiter.Allow("sso:" + ratelimit.ClientIP(r)) {
			http.Error(w, tooManyLogins, http.StatusTooManyRequests)
			return
		}
		h.svc.Record(ctx, "login.failed", "", "", "SSO: "+why)
		h.fail(w, r, status, msg)
	}
	st, ok := h.takeSSOState(w, r)
	if !ok || !hmac.Equal([]byte(st.State), []byte(q.Get("state"))) {
		refuse(http.StatusBadRequest, "вход через "+name+" начат не в этом браузере или слишком давно — начни снова со страницы входа", "состояние входа не совпало")
		return
	}
	if e := q.Get("error"); e != "" {
		refuse(http.StatusForbidden, name+" не подтвердил вход ("+trimMsg(e, 60)+") — попробуй ещё раз или спроси администратора", trimMsg(e, 60))
		return
	}
	p, err := h.SSO.exchange(ctx, q.Get("code"), st)
	if err != nil {
		log.Printf("sso: вход не проверен: %v", err)
		refuse(http.StatusBadGateway, "не получилось проверить вход через "+name+" — попробуй ещё раз; повторится — скажи администратору", "ответ поставщика не проверен")
		return
	}
	if !h.SSO.allowed(p) {
		refuse(http.StatusForbidden, "почта "+p.Email+" не из доменов организации", "чужой домен: "+p.Email)
		return
	}
	if st.Link != "" { // привязывает только тот, кто начал: сессия могла смениться, пока человек был у поставщика
		if t := h.user(r); t == nil || t.Handle != st.Link {
			refuse(http.StatusForbidden, "привязка начата из другого аккаунта — войди в "+st.Link+" и нажми «Привязать» снова", "привязка из другой сессии")
			return
		}
	}
	handle, isNew, err := h.ssoAccount(ctx, p, st.Link)
	if err != nil {
		refuse(http.StatusForbidden, err.Error(), p.Email+": "+err.Error())
		return
	}
	if acc, err := h.svc.Store.GetAccountInfo(ctx, handle); err != nil || acc.Disabled {
		refuse(http.StatusForbidden, "аккаунт "+handle+" отключён — напиши администратору", handle+" отключён")
		return
	}
	id := store.SSOIdentity{Issuer: h.SSO.cfg.Issuer, Subject: p.Subject, Handle: handle, Email: p.Email, Name: cleanName(p.Name)}
	if err := h.svc.Store.SSOLogin(ctx, id, h.svc.Org(ctx).SSODays); err != nil {
		h.internal(w, r, err)
		return
	}
	if st.Link == "" {
		if err := h.startSession(w, r, handle, "вход через "+name); err != nil {
			h.internal(w, r, err)
			return
		}
	}
	h.ssoRights(ctx, handle, p)
	switch {
	case st.Link != "":
		h.redirectOK(w, r, st.Next, name+" привязан: теперь можно входить через него")
	case isNew:
		h.redirectOK(w, r, st.Next, "добро пожаловать, "+handle+": у тебя есть личный хаб "+hub.PersonalHub(handle)+" — подключи агента")
	default:
		http.Redirect(w, r, st.Next, http.StatusSeeOther)
	}
}

// exchange меняет код на проверенные сведения о человеке. Почту и группы, если их нет в ID-токене, спрашивает
// отдельно (userinfo): так их отдаёт часть поставщиков.
func (s *SSO) exchange(ctx context.Context, code string, st ssoState) (ssoPerson, error) {
	oa, provider, err := s.oauth(ctx)
	if err != nil {
		return ssoPerson{}, err
	}
	ctx = s.ctx(ctx)
	tok, err := oa.Exchange(ctx, code, oauth2.VerifierOption(st.Verifier))
	if err != nil {
		return ssoPerson{}, fmt.Errorf("обмен кода: %w", err)
	}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		return ssoPerson{}, errors.New("в ответе нет id_token")
	}
	idt, err := provider.Verifier(&oidc.Config{ClientID: s.cfg.ClientID}).Verify(ctx, raw)
	if err != nil {
		return ssoPerson{}, err
	}
	if !hmac.Equal([]byte(idt.Nonce), []byte(st.Nonce)) {
		return ssoPerson{}, errors.New("nonce не совпал")
	}
	claims := map[string]any{}
	if err := idt.Claims(&claims); err != nil {
		return ssoPerson{}, err
	}
	_, hasGroups := claims[s.cfg.GroupsClaim]
	if _, hasMail := claims["email"]; !hasMail || !hasGroups {
		if ui, err := provider.UserInfo(ctx, oa.TokenSource(ctx, tok)); err == nil && ui.Subject == idt.Subject {
			more := map[string]any{}
			if ui.Claims(&more) == nil {
				for k, v := range more {
					if _, ok := claims[k]; !ok {
						claims[k] = v
					}
				}
			}
		}
	}
	p := s.person(claims)
	p.Subject = idt.Subject
	return p, nil
}

// ssoAccount — аккаунт вошедшего: уже привязанный, привязываемый сейчас (link), с той же почтой (если разрешено)
// или новый.
func (h *Handler) ssoAccount(ctx context.Context, p ssoPerson, link string) (handle string, isNew bool, err error) {
	issuer, org := h.SSO.cfg.Issuer, h.svc.Org(ctx)
	if known := h.svc.Store.SSOIdentity(ctx, issuer, p.Subject); known != nil {
		if link != "" && known.Handle != link {
			return "", false, fmt.Errorf("этот вход уже привязан к аккаунту %s", known.Handle)
		}
		return known.Handle, false, nil
	}
	bind := func(handle, how string) error {
		if had := h.svc.Store.SSOOf(ctx, handle); had != nil && had.Issuer == issuer { // прежний поставщик новому не мешает
			return fmt.Errorf("аккаунт %s уже привязан к другому человеку в %s — спроси администратора", handle, h.SSO.cfg.Name)
		}
		if err := h.svc.Store.LinkSSO(ctx, store.SSOIdentity{Issuer: issuer, Subject: p.Subject, Handle: handle, Email: p.Email, Name: cleanName(p.Name)}); err != nil {
			return err
		}
		h.svc.Record(ctx, "sso.link", handle, "", how+": "+p.Email)
		return nil
	}
	if link != "" {
		return link, false, bind(link, "привязал сам")
	}
	h.regMu.Lock()
	defer h.regMu.Unlock()
	if p.Email != "" {
		same, _ := h.svc.Store.AccountsByEmail(ctx, p.Email)
		if len(same) > 0 {
			if org.SSOLinkEmail && p.EmailOK && len(same) == 1 {
				return same[0].Handle, false, bind(same[0].Handle, "по почте")
			}
			return "", false, fmt.Errorf("аккаунт с почтой %s уже есть: войди как обычно и привяжи %s на странице «Устройства и агенты»; не можешь войти — напиши администратору", p.Email, h.SSO.cfg.Name)
		}
	}
	if org.SSONoCreate {
		return "", false, errors.New("аккаунта здесь пока нет, а новые заводит администратор — напиши ему")
	}
	handle = h.freeHandle(ctx, p)
	if handle == "" {
		return "", false, errors.New("не получилось подобрать логин — напиши администратору")
	}
	email := ""
	if p.EmailOK {
		email = p.Email
	}
	err = h.register(ctx, handle, cleanName(p.Name), email)
	if err == nil && email != "" {
		_ = h.svc.Store.ConfirmEmail(ctx, handle, email) // за адрес ручается поставщик
	}
	if err != nil {
		log.Printf("sso: аккаунт %s не заведён: %v", handle, err)
		return "", false, errors.New("аккаунт не завёлся — попробуй ещё раз или напиши администратору")
	}
	return handle, true, bind(handle, "новый аккаунт")
}

// freeHandle подбирает свободный логин: из логина у поставщика, иначе из почты; занят — с номером.
func (h *Handler) freeHandle(ctx context.Context, p ssoPerson) string {
	for _, src := range []string{p.Login, p.Email} {
		src, _, _ = strings.Cut(strings.ToLower(src), "@")
		var b strings.Builder
		for _, c := range src {
			if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-' {
				b.WriteRune(c)
			} else {
				b.WriteByte('-')
			}
		}
		base := strings.Trim(b.String(), ".-_")
		if len(base) > 32 {
			base = strings.Trim(base[:32], ".-_")
		}
		if base == "" {
			continue
		}
		for i := 1; i < 100; i++ {
			name := base
			if i > 1 {
				name = fmt.Sprintf("%s%d", base, i)
			}
			if hub.ValidName(name) && h.svc.Store.AccountLike(ctx, name) == "" && !h.svc.Store.HandleRetired(ctx, name) {
				return name
			}
		}
	}
	return ""
}

// ssoRights приводит группы и права администратора к тому, что сказал поставщик.
func (h *Handler) ssoRights(ctx context.Context, handle string, p ssoPerson) {
	if p.GroupsCut {
		log.Printf("sso: у %s слишком много групп, %s не прислал список — группы и права прежние; ограничь группы приложения у поставщика", handle, h.SSO.cfg.Name)
		return
	}
	if _, err := h.svc.Store.SetSSOGroups(ctx, handle, p.Groups); err != nil {
		log.Printf("sso: группы %s: %v", handle, err)
		return
	}
	h.svc.SyncGroups(ctx, handle)
	want := h.svc.Org(ctx).SSOAdminGroup
	acc, err := h.svc.Store.GetAccountInfo(ctx, handle)
	if want == "" || err != nil {
		return
	}
	in := false
	for _, g := range p.Groups {
		in = in || g == strings.TrimPrefix(want, "/")
	}
	if in == acc.IsAdmin {
		return
	}
	if !in && h.svc.Store.CountAdmins(ctx) <= 1 {
		log.Printf("sso: %s больше не в группе %s, но он последний администратор — права оставлены", handle, want)
		return
	}
	if err := h.svc.UpdateAccount(ctx, handle, acc.Plan, acc.InviteQuota, in, acc.Disabled); err != nil {
		log.Printf("sso: права %s: %v", handle, err)
	}
}

// ssoUnlink отвязывает SSO от своего аккаунта.
func (h *Handler) ssoUnlink(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	if h.ssoOnly(r.Context()) {
		h.redirectErr(w, r, "/me#access", ssoOnlyMsg+": отвязать нельзя, иначе ты не войдёшь")
		return
	}
	if err := h.svc.Store.UnlinkSSO(r.Context(), t.Handle); err != nil {
		h.internal(w, r, err)
		return
	}
	h.svc.Record(r.Context(), "sso.unlink", t.Handle, "", "")
	h.redirectOK(w, r, "/me#access", "отвязано")
}
