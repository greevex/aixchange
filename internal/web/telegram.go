package web

import (
	"context"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/ratelimit"
)

// Notifier — Telegram-бот с точки зрения веба: имя, сообщение аккаунту, сообщение администраторам.
type Notifier interface {
	Name() string
	SendTo(ctx context.Context, handle, text string) error
	NotifyAdmins(ctx context.Context, text string) int
}

func (h *Handler) botName() string {
	if h.Telegram == nil {
		return ""
	}
	return h.Telegram.Name()
}

// telegramLink — код привязки и ссылка t.me/<бот>?start=<код>.
func (h *Handler) telegramLink(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	if h.botName() == "" {
		h.redirectErr(w, r, "/me", "Telegram-бот не настроен")
		return
	}
	code, err := h.svc.Store.NewTelegramCode(r.Context(), t.Handle, "link", 10*time.Minute)
	if err != nil {
		h.internal(w, r, err)
		return
	}
	noStore(w)
	h.render(w, "telegram", h.page(t, map[string]any{"Code": code}))
}

func (h *Handler) telegramUnlink(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	_ = h.svc.Store.UnlinkTelegram(r.Context(), t.Handle)
	h.svc.Record(r.Context(), "telegram.unlink", t.Handle, "", "")
	h.redirectOK(w, r, "/me", "Telegram отвязан")
}

// telegramNotes — присылать в чат и заметки или только задачи.
func (h *Handler) telegramNotes(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	on := r.FormValue("on") == "1"
	if err := h.svc.Store.SetTelegramNotes(r.Context(), t.Handle, on); err != nil {
		h.internal(w, r, err)
		return
	}
	msg := "Telegram: только задачи"
	if on {
		msg = "Telegram: задачи и заметки"
	}
	h.redirectOK(w, r, "/me#telegram", msg)
}

// tgLoginLimiter — ссылки входа в Telegram на один логин: не чаще раза в минуту (прежняя ссылка при этом действует).
var tgLoginLimiter = ratelimit.New(1.0/60, 1)

const tgLinkGone = "ссылка для входа не подошла, истекла или уже использована — попроси новую на странице входа"

// loginTelegram — ссылка для входа уходит в привязанный чат. Ответ один и тот же, есть такой логин и чат
// или нет, а сообщение уходит в фоне — ни по тексту, ни по времени ответа не узнать, чей Telegram привязан.
// Без сессии, поэтому под лимитом входов по адресу; на один логин — не чаще раза в минуту.
func (h *Handler) loginTelegram(w http.ResponseWriter, r *http.Request) {
	if h.ssoOnly(r.Context()) {
		http.Redirect(w, r, "/login?error=sso", http.StatusSeeOther)
		return
	}
	ip := ratelimit.ClientIP(r)
	if !loginLimiter.Allow("tg:" + ip) { // отдельно от неудачных входов: они не должны закрывать этот путь
		http.Error(w, tooManyLogins, http.StatusTooManyRequests)
		return
	}
	handle := strings.ToLower(strings.TrimSpace(r.FormValue("handle")))
	if h.Telegram == nil || !hub.ValidName(handle) {
		http.Redirect(w, r, "/login?error=tg", http.StatusSeeOther)
		return
	}
	if tgLoginLimiter.Allow(handle) {
		go h.sendTelegramLogin(handle, ip)
	}
	http.Redirect(w, r, "/login?ok=tg", http.StatusSeeOther)
}

// sendTelegramLogin выписывает код входа и шлёт ссылку в чат аккаунта — если чат привязан и аккаунт живой человек.
func (h *Handler) sendTelegramLogin(who, ip string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	handle := h.svc.Store.AccountLike(ctx, who)
	if handle == "" {
		return
	}
	acc, err := h.svc.Store.GetAccount(ctx, handle)
	if err != nil || acc.BotOwner != "" || h.svc.Store.AccountDisabled(ctx, handle) {
		return
	}
	if chat, err := h.svc.Store.TelegramChat(ctx, handle); err != nil || chat == nil {
		return
	}
	code, err := h.svc.Store.NewTelegramCode(ctx, handle, "login", 10*time.Minute)
	if err != nil {
		log.Printf("access: вход через Telegram %s: %v", handle, err)
		return
	}
	if err := h.Telegram.SendTo(ctx, handle, "Вход в aixchange: "+h.publicURL+"/login/tg/"+code+"\nСсылка действует 10 минут. Если это не ты — просто не открывай."); err != nil {
		log.Printf("access: вход через Telegram %s: ссылка не ушла: %v (ip %s)", handle, err, ip)
	}
}

// loginTelegramPage — ссылка из Telegram: страница подтверждения. Код не гасится, пока человек не нажмёт
// «Войти» (ссылку открывают и предпросмотры), а форма несёт метку из cookie этого браузера.
func (h *Handler) loginTelegramPage(w http.ResponseWriter, r *http.Request) {
	ip := ratelimit.ClientIP(r)
	code := r.PathValue("code")
	handle, err := h.svc.Store.PeekTelegramCode(r.Context(), code, "login")
	if err != nil {
		loginLimiter.Allow(ip)
		h.fail(w, r, http.StatusGone, tgLinkGone)
		return
	}
	noStore(w)
	h.render(w, "login", h.page(h.user(r), map[string]any{"Title": "вход через Telegram", "TgCode": code, "TgHandle": handle, "Nonce": h.formNonce(w, r),
		"Retry": r.URL.Query().Get("retry") == "1"}))
}

// loginTelegramUse гасит код из Telegram и открывает свою веб-сессию.
func (h *Handler) loginTelegramUse(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	if !formNonceOK(r) {
		http.Redirect(w, r, "/login/tg/"+url.PathEscape(code)+"?retry=1", http.StatusSeeOther)
		return
	}
	ip := ratelimit.ClientIP(r)
	ctx := r.Context()
	if h.ssoOnly(ctx) {
		http.Redirect(w, r, "/login?error=sso", http.StatusSeeOther)
		return
	}
	handle, err := h.svc.Store.UseTelegramCode(ctx, code, "login")
	if err != nil {
		loginLimiter.Allow(ip)
		h.fail(w, r, http.StatusGone, tgLinkGone)
		return
	}
	if acc, err := h.svc.Store.GetAccount(ctx, handle); err != nil || acc.BotOwner != "" || h.svc.Store.AccountDisabled(ctx, handle) {
		h.fail(w, r, http.StatusForbidden, "аккаунт "+handle+" отключён — напиши администратору")
		return
	}
	if err := h.startSession(w, r, handle, "вход через Telegram"); err != nil {
		h.internal(w, r, err)
		return
	}
	dropFormNonce(w)
	http.Redirect(w, r, "/inbox", http.StatusSeeOther)
}

// telegramMute — заглушить или включить уведомления хаба в Telegram (то же, что /mute и /unmute у бота).
func (h *Handler) telegramMute(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	slug := r.FormValue("hub")
	if _, err := h.svc.Store.GetMember(r.Context(), slug, t.Handle); err != nil {
		h.redirectErr(w, r, "/me#telegram", "ты не участник хаба "+slug)
		return
	}
	if r.FormValue("on") == "1" {
		_ = h.svc.Store.MuteHub(r.Context(), t.Handle, slug)
		h.redirectOK(w, r, "/me#telegram", "хаб "+slug+" заглушён в Telegram: письма и события не приходят, дайджест остаётся")
		return
	}
	_ = h.svc.Store.UnmuteHub(r.Context(), t.Handle, slug)
	h.redirectOK(w, r, "/me#telegram", "хаб "+slug+" снова присылает уведомления в Telegram")
}
