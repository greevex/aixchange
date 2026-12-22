package web

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/greevex/aixchange/internal/reqlog"
	"github.com/greevex/aixchange/internal/store"
)

// Веб-сессии. У каждого входа в браузере — своя строка tokens с kind='web' (вход токеном, ссылкой, из Telegram,
// регистрация); cookie несёт её id, срок и подпись сервера. Значения у такой строки нет, поэтому ни в API, ни в git
// она не годится. Сессия живёт store.WebSessionTTL от последнего использования, cookie продлевается раз в сутки,
// выход отзывает строку на сервере.
//
// Cookie старого образца указывали на токен устройства (общий «web»/«telegram» на аккаунт или токен, которым
// вошли). При первом запросе такая cookie пересаживается на свою веб-сессию — если токен годился бы для входа
// на сайт сегодня: устройство человека без привязки к хабу. Иначе (бот, токен на один хаб) сессия сбрасывается.

const (
	cookieName  = "axs"
	cookieRenew = 24 * time.Hour  // cookie перевыпускается, когда с выдачи прошло больше суток
	movedTTL    = 2 * time.Minute // сколько помнить пересадку старой cookie: параллельные запросы браузера получат одну сессию
	formCookie  = "axl"           // метка форм входа (токеном и по ссылке из Telegram): чужой сайт не войдёт за человека
)

func (h *Handler) sign(s string) string {
	m := hmac.New(sha256.New, h.secret)
	m.Write([]byte(s))
	return hex.EncodeToString(m.Sum(nil))[:32]
}

// sessionKey — ключ сессии запроса в контексте.
type sessionKey struct{}

// reqSession — сессия запроса: разбирается при первом h.user(r) и дальше берётся готовой. w нужен, чтобы
// продлить или пересадить cookie.
type reqSession struct {
	w    http.ResponseWriter
	done bool
	tok  *store.Token
}

// guard — общий вход страниц и действий веба: межсайтовые изменяющие запросы отсекаются, сессия разбирается
// один раз на запрос.
func (h *Handler) guard(fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.crossSite(r) {
			http.Error(w, "aixchange: запрос пришёл с чужого сайта и отклонён — открой страницу aixchange и повтори действие там", http.StatusForbidden)
			return
		}
		fn(w, r.WithContext(context.WithValue(r.Context(), sessionKey{}, &reqSession{w: w})))
	}
}

// crossSite — изменяющий запрос пришёл с чужого сайта: так говорит браузер (Sec-Fetch-Site) или Origin
// с чужим хостом. Запросы без этих заголовков (curl, старые браузеры) проходят — их держит CSRF-метка.
// API, MCP и git сюда не относятся: там свой вход по токену.
func (h *Handler) crossSite(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	if p := r.URL.Path; strings.HasPrefix(p, "/v1/") || p == "/mcp" || strings.HasPrefix(p, "/mcp/") || strings.HasPrefix(p, "/git/") {
		return false
	}
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return true
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" { // «null» (песочница, data:) и мусор — чужие
		return true
	}
	host := strings.ToLower(u.Host)
	return host != h.pubHost && host != strings.ToLower(r.Host)
}

// user — вошедший в этом запросе (nil — не вошёл).
func (h *Handler) user(r *http.Request) *store.Token {
	rs, _ := r.Context().Value(sessionKey{}).(*reqSession)
	if rs != nil && rs.done {
		return rs.tok
	}
	var w http.ResponseWriter
	if rs != nil {
		w = rs.w
	}
	t := h.resolveSession(w, r)
	if rs != nil {
		rs.done, rs.tok = true, t
	}
	if t != nil {
		reqlog.Set(r, t.Handle, "", "web", "")
	}
	return t
}

// SessionKey — id веб-сессии из cookie с верной подписью, "" — без неё: ключ лимита запросов (сама сессия
// проверяется в обработчике).
func (h *Handler) SessionKey(r *http.Request) string {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return ""
	}
	id, _, ok := h.parseCookie(c.Value)
	if !ok {
		return ""
	}
	return id
}

// parseCookie — id и срок из подписанной cookie сессии.
func (h *Handler) parseCookie(v string) (id string, exp time.Time, ok bool) {
	parts := strings.Split(v, ".")
	if len(parts) != 3 || !hmac.Equal([]byte(h.sign(parts[0]+"."+parts[1])), []byte(parts[2])) {
		return "", time.Time{}, false
	}
	sec, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return "", time.Time{}, false
	}
	exp = time.Unix(sec, 0)
	if h.now().After(exp) {
		return "", time.Time{}, false
	}
	return parts[0], exp, true
}

// resolveSession проверяет cookie: живая веб-сессия (с отметкой использования и продлением cookie),
// пересадка cookie старого образца или сброс. w == nil — cookie не трогаем.
func (h *Handler) resolveSession(w http.ResponseWriter, r *http.Request) *store.Token {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return nil
	}
	id, exp, ok := h.parseCookie(c.Value)
	if !ok {
		return nil
	}
	ctx := r.Context()
	now := h.now()
	ws, err := h.svc.Store.GetWebSession(ctx, id)
	if err != nil { // отозвана, аккаунт отключён или удалён
		h.dropSession(w)
		return nil
	}
	if ws.Kind == "web" {
		last := ws.LastUsedAt
		if last.IsZero() {
			last = ws.CreatedAt
		}
		if now.Sub(last) > store.WebSessionTTL { // месяц без дела — сессия кончилась
			_ = h.svc.Store.RevokeToken(ctx, ws.Handle, ws.ID)
			h.dropSession(w)
			return nil
		}
		if now.Sub(last) >= store.WebSessionTouch {
			_ = h.svc.Store.TouchWebSession(ctx, ws.ID, now)
		}
		if exp.Sub(now) < store.WebSessionTTL-cookieRenew {
			h.setSession(w, r, ws.ID)
		}
		t := ws.Token
		return &t
	}
	// cookie старого образца
	if w == nil || ws.Kind != "device" || ws.Hub != "" || ws.Bot || !exp.Add(-store.WebSessionTTL).After(h.svc.Store.WebCutoff(ctx, ws.Handle)) {
		h.dropSession(w)
		return nil
	}
	nid, err := h.moved.get(c.Value, func() (string, error) {
		return h.svc.Store.NewWebSession(ctx, ws.Handle, sessionName("сессия до обновления сайта", r.UserAgent()))
	})
	if err != nil {
		h.dropSession(w)
		return nil
	}
	h.setSession(w, r, nid)
	t := ws.Token
	t.ID, t.Kind, t.Name, t.Agent = nid, "web", "", ""
	return &t
}

// setSession ставит cookie сессии id на store.WebSessionTTL.
func (h *Handler) setSession(w http.ResponseWriter, r *http.Request, id string) {
	if w == nil {
		return
	}
	exp := h.now().Add(store.WebSessionTTL).Unix()
	payload := id + "." + strconv.FormatInt(exp, 10)
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: payload + "." + h.sign(payload), Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: secureCookie(r), Expires: time.Unix(exp, 0)})
}

func (h *Handler) dropSession(w http.ResponseWriter) {
	if w != nil {
		http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1})
	}
}

// startSession открывает человеку новую веб-сессию в этом браузере; how — как он вошёл (видно в списке сессий).
// Прежняя сессия этого браузера, если была, отзывается; заодно гаснут заброшенные сессии аккаунта.
func (h *Handler) startSession(w http.ResponseWriter, r *http.Request, handle, how string) error {
	ctx := r.Context()
	if old := h.user(r); old != nil && old.Kind == "web" {
		_ = h.svc.Store.RevokeToken(ctx, old.Handle, old.ID)
	}
	_, _ = h.svc.Store.ExpireWebSessions(ctx, handle, h.now().Add(-store.WebSessionTTL))
	id, err := h.svc.Store.NewWebSession(ctx, handle, sessionName(how, r.UserAgent()))
	if err != nil {
		return err
	}
	h.setSession(w, r, id)
	if rs, _ := ctx.Value(sessionKey{}).(*reqSession); rs != nil {
		rs.done, rs.tok = true, &store.Token{ID: id, Handle: handle, Kind: "web"}
	}
	reqlog.Set(r, handle, "", "web", "")
	h.svc.Record(ctx, "login", handle, "", how)
	return nil
}

// endSession отзывает сессию на сервере и гасит cookie.
func (h *Handler) endSession(w http.ResponseWriter, r *http.Request, t *store.Token) {
	if t != nil && t.Kind == "web" {
		_ = h.svc.Store.RevokeToken(r.Context(), t.Handle, t.ID)
		h.svc.Record(r.Context(), "logout", t.Handle, "", "")
	}
	h.dropSession(w)
	if rs, _ := r.Context().Value(sessionKey{}).(*reqSession); rs != nil {
		rs.done, rs.tok = true, nil
	}
}

func (h *Handler) require(w http.ResponseWriter, r *http.Request) *store.Token {
	t := h.user(r)
	if t == nil {
		http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.Path), http.StatusSeeOther)
		return nil
	}
	return t
}

// movedSessions — недавние пересадки cookie старого образца: первый запрос браузера заводит сессию, остальные
// (страница, боковая панель и живой опрос идут параллельно) получают ту же.
type movedSessions struct {
	mu sync.Mutex
	m  map[string]movedTo
}

type movedTo struct {
	id string
	at time.Time
}

func (m *movedSessions) get(cookie string, create func() (string, error)) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	if v, ok := m.m[cookie]; ok && now.Sub(v.at) < movedTTL {
		return v.id, nil
	}
	id, err := create()
	if err != nil {
		return "", err
	}
	if m.m == nil {
		m.m = map[string]movedTo{}
	}
	for k, v := range m.m {
		if now.Sub(v.at) >= movedTTL {
			delete(m.m, k)
		}
	}
	m.m[cookie] = movedTo{id, now}
	return id, nil
}

// sessionName — подпись сессии в списке: как вошли и с чего.
func sessionName(how, ua string) string {
	if b := browserOf(ua); b != "" {
		how += " · " + b
	}
	return trimMsg(how, 80)
}

// browserOf — браузер и система по User-Agent, грубо: человеку узнать свою сессию в списке.
func browserOf(ua string) string {
	var b, os string
	for _, c := range []struct{ key, name string }{{"Edg/", "Edge"}, {"OPR/", "Opera"}, {"YaBrowser/", "Яндекс Браузер"}, {"Firefox/", "Firefox"}, {"Chrome/", "Chrome"}, {"Safari/", "Safari"}} {
		if strings.Contains(ua, c.key) {
			b = c.name
			break
		}
	}
	for _, c := range []struct{ key, name string }{{"iPhone", "iPhone"}, {"iPad", "iPad"}, {"Android", "Android"}, {"Mac OS X", "macOS"}, {"Windows", "Windows"}, {"Linux", "Linux"}} {
		if strings.Contains(ua, c.key) {
			os = c.name
			break
		}
	}
	switch {
	case b != "" && os != "":
		return b + ", " + os
	case b != "":
		return b
	}
	return os
}

// safeNext — куда вернуть после входа: только путь этого сайта. «//evil», «/\evil», схема и хост — нет.
func safeNext(next string) string {
	const def = "/inbox"
	if next == "" || len(next) > 2048 || next[0] != '/' {
		return def
	}
	if len(next) > 1 && (next[1] == '/' || next[1] == '\\') {
		return def
	}
	for _, c := range next {
		if c < 0x20 || c == 0x7f || c == '\\' {
			return def
		}
	}
	u, err := url.Parse(next)
	if err != nil || u.Scheme != "" || u.Host != "" || u.Opaque != "" {
		return def
	}
	return next
}

// formNonce — метка формы входа из cookie (или новая): форму с ней может отправить только этот браузер.
// Cookie SameSite=Strict — межсайтовый POST её не несёт.
func (h *Handler) formNonce(w http.ResponseWriter, r *http.Request) string {
	if c, err := r.Cookie(formCookie); err == nil && len(c.Value) == 32 {
		if _, err := hex.DecodeString(c.Value); err == nil {
			return c.Value
		}
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	nonce := hex.EncodeToString(b)
	http.SetCookie(w, &http.Cookie{Name: formCookie, Value: nonce, Path: "/login", MaxAge: 3600, HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: secureCookie(r)})
	return nonce
}

// formNonceOK — форма несёт метку из cookie этого браузера.
func formNonceOK(r *http.Request) bool {
	c, err := r.Cookie(formCookie)
	return err == nil && len(c.Value) == 32 && subtle.ConstantTimeCompare([]byte(c.Value), []byte(r.FormValue("k"))) == 1
}

func dropFormNonce(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: formCookie, Value: "", Path: "/login", MaxAge: -1})
}

// noStore — страница с токеном, кодом или раскрытым секретом не должна оседать в кешах.
func noStore(w http.ResponseWriter) { w.Header().Set("Cache-Control", "no-store") }

// --- выход и список сессий ------------------------------------------------------------------------------

// logout — выход. Без сессии ничего не трогает. Метка CSRF обязательна: кнопка «выйти» в шапке её не несёт —
// тогда показываем страницу подтверждения с формой. Пароля нет, поэтому тому, кому нечем вернуться
// (ни Telegram, ни почты), страница сначала показывает, что он теряет; «всё равно выйти» — тот же POST с force=1.
func (h *Handler) logout(w http.ResponseWriter, r *http.Request) {
	t := h.user(r)
	if t == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	stuck := !h.canComeBack(r.Context(), t.Handle)
	if !h.validCSRF(r, t.ID) || (stuck && r.FormValue("force") != "1") {
		noStore(w)
		h.render(w, "logout", h.page(t, map[string]any{"Title": "выход", "Stuck": stuck}))
		return
	}
	h.endSession(w, r, t)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// sessionRow — веб-сессия в списке на странице «Устройства».
type sessionRow struct {
	ID, Name, Created, Seen string
	Cur                     bool
}

func (h *Handler) sessionRows(ctx context.Context, handle, cur string) []sessionRow {
	list, _ := h.svc.Store.ListWebSessions(ctx, handle)
	out := make([]sessionRow, 0, len(list))
	for _, s := range list {
		row := sessionRow{ID: s.ID, Name: s.Name, Cur: s.ID == cur}
		if at, err := time.Parse(time.RFC3339, s.CreatedAt); err == nil {
			row.Created = relTime(at)
		}
		if at, err := time.Parse(time.RFC3339, s.LastUsedAt); err == nil {
			row.Seen = relTime(at)
		} else {
			row.Seen = row.Created
		}
		out = append(out, row)
	}
	return out
}

// revokeSessions — «выйти везде»: все веб-сессии аккаунта, кроме текущей; cookie старого образца,
// выданные до этого момента, тоже больше не пускают.
func (h *Handler) revokeSessions(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	ctx := r.Context()
	n, err := h.svc.Store.RevokeWebSessions(ctx, t.Handle, t.ID)
	if err == nil {
		err = h.svc.Store.SetWebCutoff(ctx, t.Handle, h.now())
	}
	if err != nil {
		h.internal(w, r, err)
		return
	}
	h.svc.Record(ctx, "sessions.revoke", t.Handle, "", strconv.Itoa(n))
	h.finish(w, r, "/me#sessions", fmt.Sprintf("вышли везде, кроме этого браузера: закрыто сессий — %d", n), nil)
}
