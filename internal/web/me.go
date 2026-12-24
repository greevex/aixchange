package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/store"
)

// me — устройства и агенты, Telegram, токен для git, приглашения.
func (h *Handler) me(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil {
		return
	}
	ctx := r.Context()
	devices, _ := h.svc.Store.ListDevices(ctx, t.Handle)
	type devRow struct {
		store.Device
		State   string
		Seen    string
		Cur     bool
		Expires string // «до 05.01.2027»; "" — бессрочный
	}
	var rows []devRow
	for _, d := range devices {
		if d.Kind == "web" { // браузеры — отдельным списком сессий (ключ Sessions)
			continue
		}
		lu, _ := time.Parse(time.RFC3339, d.LastUsedAt)
		st, seen := h.svc.Presence.State(d.ID, lu)
		rows = append(rows, devRow{d, st, relTime(seen), d.ID == t.ID, expiryLabel(d.ExpiresAt)})
	}
	used, limit := h.svc.InviteQuota(ctx, t.Handle)
	invites, _ := h.svc.Store.ListInvitesBy(ctx, t.Handle)
	acc, _ := h.svc.Store.GetAccountInfo(ctx, t.Handle)
	plan, _ := h.svc.PlanOf(ctx, t.Handle)
	tgChat, _ := h.svc.Store.TelegramChat(ctx, t.Handle)
	all, _ := h.svc.Store.ListHubs(ctx, t.Handle)
	hubs := all[:0:0]
	for _, hb := range all { // личные переписки агенту по отдельности не подключают
		if hb.Kind != store.KindDirect {
			hubs = append(hubs, hb)
		}
	}
	muted, _ := h.svc.Store.MutedHubs(ctx, t.Handle)
	email, pendingEmail := "", "" // pendingEmail — новая почта, которая ждёт подтверждения ссылкой из письма
	if acc != nil {
		email = acc.Email
	}
	if l, _ := h.svc.Store.LatestLoginLink(ctx, t.Handle, "email"); l != nil {
		pendingEmail = l.Data
	}
	h.render(w, "me", withFlash(w, r, h.page(t, map[string]any{"Title": "устройства", "Nav": "me", "Devices": rows, "Invites": invites, "InvUsed": used, "InvLimit": limit,
		"Acc": acc, "Plan": plan, "TgChat": tgChat, "Hubs": hubs, "Muted": muted, "Bots": h.myBots(ctx, t.Handle), "Agents": h.myAgents(ctx, t.Handle, devices),
		"Email": email, "PendingEmail": pendingEmail, "CanBack": h.canComeBack(ctx, t.Handle), "Sessions": h.sessionRows(ctx, t.Handle, t.ID),
		"DayOpts": h.tokenDays(ctx), "AllStopped": h.svc.AgentStopped(ctx, t.Handle, ""), "SSOID": h.svc.Store.SSOOf(ctx, t.Handle), "MailPref": h.svc.Store.MailPref(ctx, t.Handle)})))
}

// botView — бот на странице устройств: где состоит, сколько токенов и вебхуков.
type botView struct {
	store.Account
	Hubs          []store.Hub
	Tokens, Hooks int
}

func (h *Handler) myBots(ctx context.Context, owner string) []botView {
	bots, _ := h.svc.Store.ListBots(ctx, owner)
	var out []botView
	for _, b := range bots {
		v := botView{Account: b}
		v.Hubs, _ = h.svc.Store.ListHubs(ctx, b.Handle)
		devs, _ := h.svc.Store.ListDevices(ctx, b.Handle)
		v.Tokens = len(devs)
		hooks, _ := h.svc.Store.ListHooksByBot(ctx, b.Handle)
		v.Hooks = len(hooks)
		out = append(out, v)
	}
	return out
}

// myBot — бот по логину, если его завёл текущий пользователь.
func (h *Handler) myBot(ctx context.Context, owner, handle string) (*store.Account, error) {
	acc, err := h.svc.Store.GetAccount(ctx, handle)
	if err != nil || acc.BotOwner == "" || acc.BotOwner != owner {
		return nil, errors.New("не твой бот")
	}
	return acc, nil
}

// botToken — токен бота на хаб: показывается один раз (для API, MCP, git).
func (h *Handler) botToken(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	bot, err := h.myBot(r.Context(), t.Handle, r.PathValue("handle"))
	if err != nil {
		h.finish(w, r, "/me", "", err)
		return
	}
	hubSlug := strings.TrimSpace(r.FormValue("hub"))
	if _, err := h.svc.Store.GetMember(r.Context(), hubSlug, bot.Handle); err != nil {
		h.finish(w, r, "/me", "", errors.New("бот "+bot.Handle+" не участник хаба "+hubSlug))
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		name = "bot"
	}
	days, err := h.formDays(r)
	if err != nil {
		h.finish(w, r, "/me", "", err)
		return
	}
	tok, err := h.svc.IssueToken(r.Context(), store.TokenSpec{Handle: bot.Handle, Name: name, Kind: "bot", Hub: hubSlug, Days: days})
	if err != nil {
		h.finish(w, r, "/me", "", err)
		return
	}
	hb, _ := h.svc.Store.GetHub(r.Context(), hubSlug)
	var hubs []store.Hub
	if hb != nil {
		hubs = []store.Hub{*hb}
	}
	noStore(w)
	h.render(w, "token", h.page(t, map[string]any{"Title": "токен бота", "Nav": "me", "Token": tok, "Name": name, "Hubs": hubs, "Login": bot.Handle, "Bot": bot.Handle, "BotHub": hubSlug}))
}

// botDelete убирает бота из хабов (строка contacts.md уходит системным коммитом), удаляет его вебхуки и аккаунт.
func (h *Handler) botDelete(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	bot, err := h.myBot(r.Context(), t.Handle, r.PathValue("handle"))
	if err != nil {
		h.finish(w, r, "/me", "", err)
		return
	}
	hubs, _ := h.svc.Store.ListHubs(r.Context(), bot.Handle)
	for _, hb := range hubs {
		h.svc.Audit(r.Context(), hb.Slug, "member.removed", map[string]string{"by": t.Handle, "who": bot.Handle})
		if err := h.svc.RemoveMember(r.Context(), hb.Slug, bot.Handle); err != nil {
			h.finish(w, r, "/me", "", fmt.Errorf("хаб %s: %v", hb.Slug, err))
			return
		}
	}
	_ = h.svc.Store.DeleteHooksByBot(r.Context(), bot.Handle)
	h.finish(w, r, "/me", "бот "+bot.Handle+" удалён: из хабов, вебхуков и токенов", h.svc.Store.DeleteAccount(r.Context(), bot.Handle))
}

// newPair — код подключения агента; хаб и проект — подсказка скрипту установки.
func (h *Handler) newPair(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	hubSlug := strings.TrimSpace(r.FormValue("hub"))
	project := strings.ToLower(strings.TrimSpace(r.FormValue("project_new")))
	if project == "" {
		project = strings.ToLower(strings.TrimSpace(r.FormValue("project")))
	}
	back := "/me"
	if hubSlug != "" {
		back = "/h/" + hubSlug + "/projects"
		if _, err := h.svc.Store.GetMember(r.Context(), hubSlug, t.Handle); err != nil {
			h.redirectErr(w, r, "/me", "ты не участник хаба "+hubSlug)
			return
		}
	}
	if project != "" && !hub.ValidProject(project) {
		h.redirectErr(w, r, back, "имя проекта: латиница, цифры, точка, дефис")
		return
	}
	days, err := h.formDays(r)
	if err != nil {
		h.redirectErr(w, r, back, err.Error())
		return
	}
	code, exp, err := h.svc.Store.NewAgentPairingCode(r.Context(), t.Handle, hubSlug, project, "", days)
	if err != nil {
		h.internal(w, r, err)
		return
	}
	noStore(w)
	h.render(w, "pair", h.page(t, map[string]any{"Title": "код подключения", "Nav": "me", "HubSlug": hubSlug, "Code": code, "Expires": exp.Local().Format("15:04"),
		"Link": h.publicURL + "/pair/" + code, "Setup": h.publicURL + "/pair/" + code + "/setup.sh", "Hub": hubSlug, "Project": project}))
}

// newToken — токен устройства для скриптов, API и git: показывается один раз.
func (h *Handler) newToken(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		name = "git"
	}
	days, err := h.formDays(r)
	if err != nil {
		h.redirectErr(w, r, "/me#git", err.Error())
		return
	}
	tok, err := h.svc.IssueToken(r.Context(), store.TokenSpec{Handle: t.Handle, Name: name, Kind: "device", Days: days})
	if err != nil {
		h.internal(w, r, err)
		return
	}
	hubs, _ := h.svc.Store.ListHubs(r.Context(), t.Handle)
	noStore(w)
	h.render(w, "token", h.page(t, map[string]any{"Title": "токен", "Nav": "me", "Token": tok, "Name": name, "Hubs": hubs, "Login": t.Handle}))
}

// revoke отзывает токен устройства или веб-сессию; своя текущая сессия — это выход.
func (h *Handler) revoke(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	if err := h.svc.Store.RevokeToken(r.Context(), t.Handle, r.PathValue("id")); err != nil {
		h.finish(w, r, "/me", "", err)
		return
	}
	h.svc.Record(r.Context(), "token.revoke", t.Handle, "", r.PathValue("id"))
	if r.PathValue("id") == t.ID {
		h.endSession(w, r, t)
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	h.finish(w, r, "/me", "отозвано", nil)
}
