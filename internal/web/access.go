package web

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/mail"
	"github.com/greevex/aixchange/internal/ratelimit"
	"github.com/greevex/aixchange/internal/store"
)

// Возвращение на сайт без токена: одноразовая ссылка входа (от администратора, из письма, от своего
// устройства), восстановление по почте, почта аккаунта с подтверждением, страховка при выходе.

// Mailer — почта с точки зрения веба: отправить письмо, описать канал, показать состояние.
type Mailer interface {
	Send(ctx context.Context, to, subject, body string) error
	Describe() string
	Status() mail.Status
}

const (
	adminLinkTTL    = 24 * time.Hour // ссылку ещё нужно переслать человеку
	mailLinkTTL     = time.Hour      // письмо восстановления со страницы входа
	emailConfirmTTL = 24 * time.Hour // подтверждение новой почты
	mailsPerHour    = 3              // писем восстановления на аккаунт в час
	linkCookie      = "axk"          // одноразовая метка формы подтверждения входа
	selfIssued      = "сам"          // кто выписал ссылку, когда человек попросил письмо со страницы входа
)

// loginKinds — виды ссылок, по которым можно войти (подтверждение почты сюда не относится).
var loginKinds = []string{"admin", "mail", "device"}

// recoverLimiter — письма восстановления со всего сервиса: пик 20, дальше два в минуту.
var recoverLimiter = ratelimit.New(1.0/30, 20)

// emailLimiter — письма с подтверждением новой почты на аккаунт: пик 5, дальше одно в две минуты.
var emailLimiter = ratelimit.New(1.0/120, 5)

func secureCookie(r *http.Request) bool {
	return r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
}

// trimMsg укорачивает текст ошибки до размера, который влезает в cookie сообщения.
func trimMsg(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// canComeBack — есть ли у человека способ вернуться на сайт без сохранённого токена:
// привязанный Telegram или почта (когда сервер умеет слать письма).
func (h *Handler) canComeBack(ctx context.Context, handle string) bool {
	if h.Telegram != nil {
		if chat, err := h.svc.Store.TelegramChat(ctx, handle); err == nil && chat != nil {
			return true
		}
	}
	if h.Mail != nil {
		if acc, err := h.svc.Store.GetAccount(ctx, handle); err == nil {
			if _, ok := mail.ValidAddress(acc.Email); ok {
				return true
			}
		}
	}
	return false
}

// --- вход по одноразовой ссылке ----------------------------------------------------------------------

const linkGone = "ссылка для входа не подошла, истекла или уже использована — попроси новую: «Не получается войти?» на странице входа, команда axc web у своего агента или администратор"

// loginLinkPage — страница подтверждения: код не гасится, пока человек не нажмёт «Войти»
// (ссылку открывают и предпросмотры мессенджеров, и почтовые сканеры).
func (h *Handler) loginLinkPage(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	ip := ratelimit.ClientIP(r)
	l, err := h.svc.Store.PeekLoginLink(r.Context(), code, loginKinds...)
	if err != nil {
		if !loginLimiter.Allow(ip) {
			http.Error(w, tooManyLogins, http.StatusTooManyRequests)
			return
		}
		h.fail(w, r, http.StatusGone, linkGone)
		return
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	nonce := hex.EncodeToString(b)
	http.SetCookie(w, &http.Cookie{Name: linkCookie, Value: nonce, Path: "/login/k/", MaxAge: 1800, HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: secureCookie(r)})
	w.Header().Set("Cache-Control", "no-store")
	h.render(w, "loginlink", h.page(h.user(r), map[string]any{"Title": "вход по ссылке", "Code": code, "Handle": l.Handle, "Kind": l.Kind, "Nonce": nonce,
		"Retry": r.URL.Query().Get("retry") == "1"}))
}

// loginLinkUse гасит код и открывает сессию. Форма несёт метку из cookie страницы подтверждения:
// чужой сайт не может отправить её за человека и подменить ему аккаунт.
func (h *Handler) loginLinkUse(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	c, err := r.Cookie(linkCookie)
	if err != nil || len(c.Value) < 16 || subtle.ConstantTimeCompare([]byte(c.Value), []byte(r.FormValue("k"))) != 1 {
		http.Redirect(w, r, "/login/k/"+url.PathEscape(code)+"?retry=1", http.StatusSeeOther)
		return
	}
	ctx := r.Context()
	ip := ratelimit.ClientIP(r)
	l, err := h.svc.Store.UseLoginLink(ctx, code, loginKinds...)
	if err != nil {
		if !loginLimiter.Allow(ip) {
			http.Error(w, tooManyLogins, http.StatusTooManyRequests)
			return
		}
		h.fail(w, r, http.StatusGone, linkGone)
		return
	}
	if h.ssoOnly(ctx) && l.Kind != "admin" && (l.Kind != "mail" || l.CreatedBy == selfIssued) { // запасной вход — только от администратора
		http.Redirect(w, r, "/login?error=sso", http.StatusSeeOther)
		return
	}
	if l.Kind == "admin" { // приостановленному по сроку SSO ссылка администратора открывает доступ до следующего входа
		_ = h.svc.Store.ResetSSOUntil(ctx, l.Handle)
	}
	if acc, err := h.svc.Store.GetAccount(ctx, l.Handle); err != nil || acc.BotOwner != "" || h.svc.Store.AccountDisabled(ctx, l.Handle) {
		h.fail(w, r, http.StatusForbidden, "аккаунт "+l.Handle+" отключён — напиши администратору")
		return
	}
	how := map[string]string{"admin": "от администратора " + l.CreatedBy, "mail": "из письма", "device": "от устройства «" + l.CreatedBy + "»"}[l.Kind]
	if l.Kind == "mail" && l.CreatedBy != selfIssued {
		how = "из письма от администратора " + l.CreatedBy
	}
	if err := h.startSession(w, r, l.Handle, "ссылка входа "+how); err != nil {
		h.internal(w, r, err)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: linkCookie, Value: "", Path: "/login/k/", MaxAge: -1})
	if l.Kind == "admin" || (l.Kind == "mail" && l.CreatedBy != selfIssued) { // ссылку выписывал администратор — он узнаёт, что ею воспользовались
		h.auditAccess(l.Handle + " вошёл на сайт по ссылке входа " + how)
	} else {
		log.Printf("access: %s вошёл по ссылке %s (ip %s)", l.Handle, how, ratelimit.ClientIP(r))
	}
	if h.Telegram != nil { // если чат привязан — человек узнает о входе, даже если входил не он
		go func(handle, text string) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			_ = h.Telegram.SendTo(ctx, handle, text)
		}(l.Handle, "В аккаунт "+l.Handle+" вошли на сайте по одноразовой ссылке "+how+". Если это не ты — нажми «Выйти везде» на странице «Устройства»: "+h.publicURL+"/me#sessions")
	}
	setFlash(w, "Ты вошёл по одноразовой ссылке. Чтобы не потерять доступ снова, проверь ниже, как вернёшься в следующий раз.", false)
	http.Redirect(w, r, "/me#access", http.StatusSeeOther)
}

// --- восстановление по почте ---------------------------------------------------------------------------

func (h *Handler) recoverPage(w http.ResponseWriter, r *http.Request) {
	h.render(w, "recover", h.page(h.user(r), map[string]any{"Title": "не получается войти", "Sent": r.URL.Query().Get("sent") == "1"}))
}

// recoverSend — письмо со ссылкой входа на почту аккаунта. Ответ один и тот же, есть такой аккаунт
// или нет; письма уходят в фоне, чтобы и по времени ответа нельзя было угадать.
func (h *Handler) recoverSend(w http.ResponseWriter, r *http.Request) {
	if !loginLimiter.Allow(ratelimit.ClientIP(r)) {
		http.Error(w, "aixchange: слишком много попыток входа, подожди", http.StatusTooManyRequests)
		return
	}
	who := strings.TrimSpace(r.FormValue("who"))
	if h.Mail == nil || who == "" {
		http.Redirect(w, r, "/login/recover", http.StatusSeeOther)
		return
	}
	go h.sendRecovery(who, ratelimit.ClientIP(r))
	http.Redirect(w, r, "/login/recover?sent=1", http.StatusSeeOther)
}

// recoveryAccounts — аккаунты людей по логину или почте: включённые, не боты.
func (h *Handler) recoveryAccounts(ctx context.Context, who string) []store.Account {
	if strings.Contains(who, "@") {
		accs, _ := h.svc.Store.AccountsByEmail(ctx, who)
		return accs
	}
	for _, handle := range []string{who, strings.ToLower(who)} {
		if !hub.ValidName(handle) {
			continue
		}
		if a, err := h.svc.Store.GetAccount(ctx, handle); err == nil && a.BotOwner == "" && !h.svc.Store.AccountDisabled(ctx, handle) {
			return []store.Account{*a}
		}
	}
	return nil
}

type recLink struct{ Handle, URL string }

// sendRecovery выписывает ссылки входа найденным аккаунтам и шлёт по одному письму на адрес.
func (h *Handler) sendRecovery(who, ip string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	byMail := map[string][]recLink{}
	var order []string
	for _, a := range h.recoveryAccounts(ctx, who) {
		addr, ok := mail.ValidAddress(a.Email)
		if !ok {
			log.Printf("access: восстановление %s: почта не указана (ip %s)", a.Handle, ip)
			continue
		}
		if n, _ := h.svc.Store.CountLoginLinks(ctx, a.Handle, "mail", time.Now().Add(-time.Hour)); n >= mailsPerHour {
			log.Printf("access: восстановление %s: уже %d писем за час — пропускаю (ip %s)", a.Handle, n, ip)
			continue
		}
		code, err := h.svc.Store.NewLoginLink(ctx, a.Handle, "mail", selfIssued, "", mailLinkTTL, false)
		if err != nil {
			log.Printf("access: восстановление %s: %v", a.Handle, err)
			continue
		}
		key := strings.ToLower(addr)
		if _, seen := byMail[key]; !seen {
			order = append(order, key)
		}
		byMail[key] = append(byMail[key], recLink{a.Handle, h.publicURL + "/login/k/" + code})
	}
	for _, addr := range order {
		if !recoverLimiter.Allow("all") {
			log.Printf("access: восстановление: общий лимит писем исчерпан, письмо не отправлено (ip %s)", ip)
			return
		}
		subject, body := h.loginMail(byMail[addr], "её попросили на странице входа", "час")
		if err := h.Mail.Send(ctx, addr, subject, body); err != nil {
			log.Printf("access: восстановление: письмо не ушло: %v", err)
			continue
		}
		log.Printf("access: восстановление: письмо со ссылкой входа отправлено (%d акк., ip %s)", len(byMail[addr]), ip)
	}
}

// loginMail — текст письма со ссылкой (или ссылками) входа.
func (h *Handler) loginMail(links []recLink, why, ttl string) (subject, body string) {
	var b strings.Builder
	fmt.Fprintf(&b, "Привет!\n\nЭто ссылка для входа в aixchange (%s) — %s.\n\n", h.host(), why)
	for _, l := range links {
		fmt.Fprintf(&b, "Логин %s:\n%s\n\n", l.Handle, l.URL)
	}
	fmt.Fprintf(&b, "Ссылка одноразовая и действует %s. После входа загляни на страницу «Устройства» — там видно, как не потерять доступ снова.\n\n", ttl)
	b.WriteString("Если ты ничего не просил — просто не открывай ссылку: без неё в аккаунт никто не войдёт.\n")
	return "Вход в aixchange", b.String()
}

func (h *Handler) host() string {
	return strings.TrimPrefix(strings.TrimPrefix(h.publicURL, "https://"), "http://")
}

// --- админка: ссылка входа для человека, проверка почты -----------------------------------------------

// adminLoginLink — «инвайт под пользователя»: одноразовая ссылка входа в существующий аккаунт.
// do=mail — отправить её письмом, do=revoke — отменить выписанные, иначе — показать один раз.
func (h *Handler) adminLoginLink(w http.ResponseWriter, r *http.Request) {
	t := h.adminSession(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	ctx := r.Context()
	who := r.PathValue("handle")
	acc, err := h.svc.Store.GetAccountInfo(ctx, who)
	if err != nil {
		h.redirectErr(w, r, "/admin", "аккаунта "+who+" нет")
		return
	}
	if r.FormValue("do") == "revoke" {
		n := 0
		for _, k := range loginKinds {
			m, err := h.svc.Store.RevokeLoginLinks(ctx, who, k)
			if err != nil {
				log.Printf("access: ссылки входа %s не отменены: %v", who, err)
				h.redirectErr(w, r, "/admin#links", "ссылки входа для "+who+" не отменены: попробуй ещё раз")
				return
			}
			n += m
		}
		h.svc.Record(ctx, "login_link.revoke", who, "", fmt.Sprintf("%d", n))
		log.Printf("access: %s отменил ссылки входа %s (%d)", t.Handle, who, n)
		h.redirectOK(w, r, "/admin#links", fmt.Sprintf("ссылки входа для %s отменены: %d", who, n))
		return
	}
	if acc.BotOwner != "" {
		h.redirectErr(w, r, "/admin", who+" — бот: на сайт боты не входят, токен бота выдаёт его владелец на странице «Устройства»")
		return
	}
	if acc.Disabled {
		h.redirectErr(w, r, "/admin", "аккаунт "+who+" отключён — сначала включи его")
		return
	}
	if r.FormValue("do") == "mail" {
		if h.Mail == nil {
			h.redirectErr(w, r, "/admin#mail", "почта на сервере не настроена — покажи ссылку и перешли её сам")
			return
		}
		addr, ok := mail.ValidAddress(acc.Email)
		if !ok {
			h.redirectErr(w, r, "/admin", "у "+who+" не указана почта — впиши её в строке аккаунта или покажи ссылку и перешли сам")
			return
		}
		code, err := h.svc.Store.NewLoginLink(ctx, who, "mail", t.Handle, "", adminLinkTTL, false)
		if err != nil {
			h.internal(w, r, err)
			return
		}
		subject, body := h.loginMail([]recLink{{who, h.publicURL + "/login/k/" + code}}, "её отправил администратор "+t.Handle, "24 часа")
		if err := h.Mail.Send(ctx, addr, subject, body); err != nil {
			_ = h.svc.Store.DropLoginLink(ctx, code) // письмо не ушло — ссылка не нужна
			h.redirectErr(w, r, "/admin", trimMsg("письмо для "+who+" не ушло: "+err.Error(), 400))
			return
		}
		h.svc.Record(r.Context(), "login_link.create", who, "", "письмом на почту аккаунта")
		h.auditAccess(t.Handle + " отправил ссылку входа для " + who + " на почту аккаунта (действует 24 часа)")
		h.redirectOK(w, r, "/admin", "письмо со ссылкой входа для "+who+" ушло на "+addr+" — действует 24 часа")
		return
	}
	code, err := h.svc.Store.NewLoginLink(ctx, who, "admin", t.Handle, "", adminLinkTTL, true)
	if err != nil {
		h.internal(w, r, err)
		return
	}
	h.svc.Record(r.Context(), "login_link.create", who, "", "показана администратору")
	h.auditAccess(t.Handle + " выписал ссылку входа для " + who + " (действует 24 часа)")
	w.Header().Set("Cache-Control", "no-store")
	h.render(w, "admin_link", h.page(t, map[string]any{"Title": "ссылка входа", "Nav": "admin", "Who": who, "Name": acc.Name,
		"Link": h.publicURL + "/login/k/" + code, "Until": time.Now().Add(adminLinkTTL).Format("02.01 15:04")}))
}

// auditAccess — след действий администратора с чужим доступом: в журнал сервиса и администраторам в Telegram.
func (h *Handler) auditAccess(text string) {
	log.Printf("access: %s", text)
	if h.Telegram != nil {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			h.Telegram.NotifyAdmins(ctx, "Доступ: "+text)
		}()
	}
}

// adminMailTest — проверочное письмо: сразу видно, принимает ли почтовый сервер настройки.
func (h *Handler) adminMailTest(w http.ResponseWriter, r *http.Request) {
	t := h.adminSession(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	if h.Mail == nil {
		h.redirectErr(w, r, "/admin#mail", "почта не настроена: задай AIXCHANGE_SMTP_HOST и остальное в окружении сервиса (docs/deploy.md) и перезапусти его")
		return
	}
	to := strings.TrimSpace(r.FormValue("to"))
	if to == "" {
		if acc, err := h.svc.Store.GetAccount(r.Context(), t.Handle); err == nil {
			to = acc.Email
		}
	}
	addr, ok := mail.ValidAddress(to)
	if !ok {
		h.redirectErr(w, r, "/admin#mail", "куда слать проверку? впиши адрес почты")
		return
	}
	body := "Это проверочное письмо aixchange (" + h.host() + "): его отправил администратор " + t.Handle + ".\n\nЕсли оно дошло — восстановление доступа по почте работает. Отвечать не нужно.\n"
	if err := h.Mail.Send(r.Context(), addr, "Проверка почты aixchange", body); err != nil {
		h.redirectErr(w, r, "/admin#mail", trimMsg("письмо не ушло: "+err.Error(), 400))
		return
	}
	h.redirectOK(w, r, "/admin#mail", "проверочное письмо ушло на "+addr+" — загляни в ящик (и в «Спам»)")
}

// --- почта аккаунта ---------------------------------------------------------------------------------------

// meEmail — сменить почту аккаунта. Когда сервер умеет слать письма, новый адрес сначала подтверждается
// ссылкой из письма: опечатка не уведёт восстановление доступа в чужой ящик.
func (h *Handler) meEmail(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	ctx := r.Context()
	const back = "/me#access"
	acc, err := h.svc.Store.GetAccount(ctx, t.Handle)
	if err != nil {
		h.internal(w, r, err)
		return
	}
	raw := strings.TrimSpace(r.FormValue("email"))
	if raw == "" {
		_, _ = h.svc.Store.RevokeLoginLinks(ctx, t.Handle, "email")
		if err := h.svc.Store.SetAccountEmail(ctx, t.Handle, ""); err != nil {
			h.redirectErr(w, r, back, err.Error())
			return
		}
		h.redirectOK(w, r, back, "почта убрана: вернуть доступ письмом теперь не получится")
		return
	}
	addr, ok := mail.ValidAddress(raw)
	if !ok {
		h.redirectErr(w, r, back, "это не похоже на почту — нужен адрес вида name@example.org")
		return
	}
	if strings.EqualFold(addr, acc.Email) {
		h.redirectOK(w, r, back, "почта уже такая: "+addr)
		return
	}
	if h.Mail == nil { // письма не ходят — подтверждать нечем и восстанавливать по почте тоже
		if err := h.svc.Store.SetAccountEmail(ctx, t.Handle, addr); err != nil {
			h.redirectErr(w, r, back, err.Error())
			return
		}
		h.redirectOK(w, r, back, "почта сохранена: "+addr)
		return
	}
	h.sendEmailConfirm(w, r, t, addr, back)
}

// sendEmailConfirm шлёт на адрес ссылку подтверждения; почта сменится (или подтвердится), когда её откроют.
func (h *Handler) sendEmailConfirm(w http.ResponseWriter, r *http.Request, t *store.Token, addr, back string) {
	ctx := r.Context()
	if !emailLimiter.Allow(t.Handle) {
		h.redirectErr(w, r, back, "слишком часто: письмо с подтверждением можно просить раз в пару минут")
		return
	}
	code, err := h.svc.Store.NewLoginLink(ctx, t.Handle, "email", t.Handle, addr, emailConfirmTTL, true)
	if err != nil {
		h.internal(w, r, err)
		return
	}
	body := "Привет!\n\nПодтверди, что эта почта — твоя: на неё aixchange (" + h.host() + ") будет присылать ссылку для входа в аккаунт " + t.Handle + ", если потеряешь доступ.\n\n" +
		h.publicURL + "/me/email/" + code + "\n\nОткрой ссылку в браузере, где ты вошёл в aixchange. Она действует 24 часа.\n\nЕсли ты не менял почту в aixchange — просто не открывай ссылку.\n"
	if err := h.Mail.Send(ctx, addr, "Подтверди почту в aixchange", body); err != nil {
		_, _ = h.svc.Store.RevokeLoginLinks(ctx, t.Handle, "email")
		log.Printf("access: подтверждение почты %s: письмо не ушло: %v", t.Handle, err)
		h.redirectErr(w, r, back, "письмо на "+addr+" не ушло — проверь адрес или попробуй позже; почта осталась прежней")
		return
	}
	h.redirectOK(w, r, back, "на "+addr+" ушло письмо: открой ссылку из него в этом браузере — и почта сменится. Пока действует прежняя")
}

// meEmailConfirm — ссылка из письма: почта меняется, только если её открыл вошедший владелец аккаунта.
func (h *Handler) meEmailConfirm(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil {
		return
	}
	ctx := r.Context()
	code := r.PathValue("code")
	const gone = "ссылка подтверждения не подошла, истекла или уже использована — поменяй почту ещё раз на странице «Устройства»"
	l, err := h.svc.Store.PeekLoginLink(ctx, code, "email")
	if err != nil {
		h.fail(w, r, http.StatusGone, gone)
		return
	}
	if l.Handle != t.Handle {
		h.fail(w, r, http.StatusForbidden, "эта ссылка подтверждает почту аккаунта "+l.Handle+", а ты вошёл как "+t.Handle)
		return
	}
	if l, err = h.svc.Store.UseLoginLink(ctx, code, "email"); err != nil {
		h.fail(w, r, http.StatusGone, gone)
		return
	}
	old := ""
	if acc, err := h.svc.Store.GetAccount(ctx, t.Handle); err == nil {
		old = acc.Email
	}
	if err := h.svc.Store.SetAccountEmail(ctx, t.Handle, l.Data); err != nil {
		h.redirectErr(w, r, "/me#access", err.Error())
		return
	}
	_ = h.svc.Store.ConfirmEmail(ctx, t.Handle, l.Data)
	h.svc.Record(r.Context(), "account.email", t.Handle, "", "→ "+l.Data)
	log.Printf("access: %s сменил почту", t.Handle)
	if prev, ok := mail.ValidAddress(old); ok && h.Mail != nil && !strings.EqualFold(prev, l.Data) { // прежний адрес узнаёт о смене
		go func(handle, to string) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			_ = h.Mail.Send(ctx, to, "Почта в aixchange изменена", "Привет!\n\nУ аккаунта "+handle+" в aixchange ("+h.host()+") сменилась почта для восстановления доступа: письма со ссылкой входа на этот адрес больше не придут.\n\nЕсли почту менял не ты — войди и проверь страницу «Устройства»: отзови лишние устройства и верни свой адрес.\n")
		}(t.Handle, prev)
	}
	h.redirectOK(w, r, "/me#access", "почта подтверждена: "+l.Data)
}

// --- уведомления почтой -------------------------------------------------------------------------------

// mailNotify меняет частоту уведомлений. Адрес ещё не подтверждён — уходит письмо с подтверждением, а уведомления
// начнутся после него.
func (h *Handler) mailNotify(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	const back = "/me#mail"
	mode := r.FormValue("mode")
	if h.Mail == nil || (mode != store.MailOff && mode != store.MailSoon && mode != store.MailDaily) {
		h.redirectErr(w, r, back, "письма с этого сервера не отправляются")
		return
	}
	p := h.svc.Store.MailPref(r.Context(), t.Handle)
	if mode != store.MailOff && p.Email == "" {
		h.redirectErr(w, r, back, "сначала укажи почту — выше, в «Как вернуться на сайт»")
		return
	}
	if err := h.svc.Store.SetMailMode(r.Context(), t.Handle, mode); err != nil {
		h.internal(w, r, err)
		return
	}
	if mode != store.MailOff && !p.Confirmed {
		h.sendEmailConfirm(w, r, t, p.Email, back)
		return
	}
	h.redirectOK(w, r, back, map[string]string{store.MailOff: "уведомления почтой выключены", store.MailSoon: "письма будут приходить пачкой, не чаще раза в четверть часа", store.MailDaily: "сводка будет приходить раз в день утром"}[mode])
}

// MailOffURL — ссылка отписки: подписана, входа не требует.
func (h *Handler) MailOffURL(handle string) string {
	return h.publicURL + "/mail/off/" + handle + "." + h.sign("mailoff:"+handle)
}

// mailOff отписывает по ссылке из письма. Открытие страницы ничего не меняет (ссылки в письмах открывают и
// проверяльщики), отписывает кнопка — или сама почтовая программа (POST по RFC 8058, без cookie).
func (h *Handler) mailOff(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	i := strings.LastIndexByte(key, '.')
	if i < 0 || !hmac.Equal([]byte(key[i+1:]), []byte(h.sign("mailoff:"+key[:i]))) {
		h.notFound(w, r)
		return
	}
	noStore(w)
	done := r.Method == http.MethodPost
	if done {
		if err := h.svc.Store.SetMailMode(r.Context(), key[:i], store.MailOff); err != nil {
			h.internal(w, r, err)
			return
		}
	}
	h.render(w, "mailoff", h.page(nil, map[string]any{"Title": "уведомления почтой", "Who": key[:i], "Done": done, "Key": key}))
}
