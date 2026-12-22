package web

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/mail"
	"github.com/greevex/aixchange/internal/ratelimit"
	"github.com/greevex/aixchange/internal/store"
)

// --- хабы и приглашения пользователя ---------------------------------------------------------

func (h *Handler) createHub(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	slug := strings.ToLower(strings.TrimSpace(r.FormValue("slug")))
	name := cleanName(r.FormValue("name"))
	history := r.FormValue("history")
	if !hub.ValidName(slug) || strings.HasPrefix(slug, "me-") {
		h.redirectErr(w, r, "/hubs", "имя хаба: латиница, цифры, точка, дефис; me-… зарезервировано")
		return
	}
	taken := "хаб " + slug + " уже существует — выбери другое имя"
	if _, err := h.svc.Store.GetHub(r.Context(), slug); err == nil {
		h.redirectErr(w, r, "/hubs", taken)
		return
	}
	if err := h.svc.CreateHub(r.Context(), slug, name, history, t.Handle, false); err != nil {
		msg := err.Error()
		if strings.Contains(msg, h.svc.RepoPath(slug)) || strings.Contains(msg, "constraint") { // путь на диске и SQL наружу не показываем
			log.Printf("web: создание хаба %s: %v", slug, err)
			msg = taken
		}
		h.redirectErr(w, r, "/hubs", msg)
		return
	}
	h.redirectOK(w, r, "/h/"+slug, "хаб создан")
}

// newUserInvite — приглашение в сервис (без хаба) в пределах квоты.
func (h *Handler) newUserInvite(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	if err := h.svc.CheckInviteQuota(r.Context(), t.Handle); err != nil {
		h.redirectErr(w, r, "/me", err.Error())
		return
	}
	if _, err := h.svc.Store.NewInvite(r.Context(), "", "member", t.Handle, 30*24*time.Hour, 1, ""); err != nil {
		h.internal(w, r, err)
		return
	}
	h.svc.Record(r.Context(), "invite.create", "", "", "в сервис")
	h.redirectOK(w, r, "/me", "приглашение создано")
}

func (h *Handler) revokeUserInvite(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	inv, err := h.svc.Store.GetInvite(r.Context(), r.PathValue("code"))
	if err == nil && inv.CreatedBy != t.Handle {
		acc, _ := h.svc.Store.GetAccountInfo(r.Context(), t.Handle)
		if acc == nil || !acc.IsAdmin {
			h.fail(w, r, http.StatusForbidden, "это чужое приглашение — отозвать его может автор или администратор")
			return
		}
	}
	_ = h.svc.Store.RevokeInvite(r.Context(), r.PathValue("code"))
	h.svc.Record(r.Context(), "invite.revoke", "", "", "")
	http.Redirect(w, r, "/me", http.StatusSeeOther)
}

// --- настройки хаба и участники (owner/admin) ---------------------------------------------------

func (h *Handler) hubSettings(w http.ResponseWriter, r *http.Request) {
	sess := h.hubSession(w, r, r.PathValue("hub"))
	if sess == nil || !h.checkCSRF(w, r, sess.Token.ID) {
		return
	}
	if !sess.ID.Admin() {
		h.fail(w, r, http.StatusForbidden, "настройки хаба меняет его владелец или админ")
		return
	}
	pol := r.FormValue("secrets_policy")
	if pol != "allow" && pol != "block" {
		pol = "warn"
	}
	tl, _ := strconv.Atoi(r.FormValue("thread_limit"))
	if tl <= 0 {
		tl = 10
	}
	budget, _ := strconv.Atoi(r.FormValue("daily_budget"))
	if budget < 0 {
		budget = 0
	}
	if err := h.svc.Store.SetHubSettings(r.Context(), sess.Hub.Slug, pol, tl, budget); err != nil {
		h.internal(w, r, err)
		return
	}
	if err := h.svc.Store.SetHubApproval(r.Context(), sess.Hub.Slug, r.FormValue("approval") == "1"); err != nil {
		h.internal(w, r, err)
		return
	}
	esc, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("escalate_days")))
	if esc < 0 || esc > 365 {
		esc = 0
	}
	if err := h.svc.Store.SetHubEscalateDays(r.Context(), sess.Hub.Slug, esc); err != nil {
		h.internal(w, r, err)
		return
	}
	approval := "выкл"
	if r.FormValue("approval") == "1" {
		approval = "вкл"
	}
	h.svc.Audit(r.Context(), sess.Hub.Slug, "hub.settings", map[string]string{"by": sess.ID.Handle, "secrets_policy": pol, "thread_limit": strconv.Itoa(tl), "daily_budget": strconv.Itoa(budget), "approval": approval, "escalate_days": strconv.Itoa(esc)})
	h.finish(w, r, "/h/"+sess.Hub.Slug+"/settings", "настройки сохранены", nil)
}

func (h *Handler) memberAction(w http.ResponseWriter, r *http.Request) {
	sess := h.hubSession(w, r, r.PathValue("hub"))
	if sess == nil || !h.checkCSRF(w, r, sess.Token.ID) {
		return
	}
	if !sess.ID.Admin() {
		h.fail(w, r, http.StatusForbidden, "участниками хаба управляет его владелец или админ")
		return
	}
	who := r.PathValue("handle")
	slug := sess.Hub.Slug
	back := "/h/" + slug + "/people"
	if who == sess.ID.Handle {
		h.finish(w, r, back, "", errors.New("себя менять нельзя"))
		return
	}
	if err := memberActionAllowed(r.Context(), h.svc.Store, slug, sess.ID.Role, who); err != nil {
		h.finish(w, r, back, "", err)
		return
	}
	switch r.FormValue("do") {
	case "remove":
		if err := h.svc.RemoveMember(r.Context(), slug, who); err != nil {
			h.finish(w, r, back, "", err)
			return
		}
		h.svc.Audit(r.Context(), slug, "member.removed", map[string]string{"by": sess.ID.Handle, "who": who})
		h.finish(w, r, back, who+" больше не в хабе", nil)
	default:
		role := r.FormValue("role")
		if role == "owner" {
			if err := h.svc.TransferOwnership(r.Context(), slug, sess.ID.Handle, who); err != nil {
				h.finish(w, r, back, "", err)
				return
			}
			h.finish(w, r, back, "владение хабом передано "+who+"; ты теперь админ", nil)
			return
		}
		if role != "admin" && role != "member" {
			role = "member"
		}
		if sess.ID.Role != "owner" && role == "admin" {
			h.finish(w, r, back, "", errors.New("админов назначает владелец"))
			return
		}
		if err := h.svc.Store.SetMemberRole(r.Context(), slug, who, role); err != nil {
			h.finish(w, r, back, "", err)
			return
		}
		h.svc.Audit(r.Context(), slug, "member.role", map[string]string{"by": sess.ID.Handle, "who": who, "role": role})
		h.finish(w, r, back, who+": "+role, nil)
	}
}

// memberActionAllowed — может ли участник с ролью actor менять или убирать участника who: цель должна быть
// в хабе; владельца не трогает никто (владение он передаёт сам); админов меняет и убирает только владелец.
func memberActionAllowed(ctx context.Context, st *store.Store, slug, actor, who string) error {
	m, err := st.GetMember(ctx, slug, who)
	if err != nil {
		return fmt.Errorf("%s не участник хаба %s", who, slug)
	}
	switch {
	case m.Role == "owner":
		return errors.New(who + " — владелец хаба: его роль не меняют и его не убирают; владение передаёт только он сам")
	case m.Role == "admin" && actor != "owner":
		return errors.New(who + " — админ хаба: админов меняет и убирает владелец")
	}
	return nil
}

// --- админка ----------------------------------------------------------------------------------------

func (h *Handler) adminSession(w http.ResponseWriter, r *http.Request) *store.Token {
	t := h.require(w, r)
	if t == nil {
		return nil
	}
	acc, err := h.svc.Store.GetAccountInfo(r.Context(), t.Handle)
	if err != nil || !acc.IsAdmin {
		h.fail(w, r, http.StatusForbidden, "админка — только для администраторов сервиса")
		return nil
	}
	return t
}

func (h *Handler) admin(w http.ResponseWriter, r *http.Request) {
	t := h.adminSession(w, r)
	if t == nil {
		return
	}
	accounts, _ := h.svc.Store.ListAccounts(r.Context())
	hubs, _ := h.svc.Store.ListHubStats(r.Context())
	type hubRow struct {
		store.HubStats
		SizeMB   string
		Personal bool // личный хаб: владелец не меняется
	}
	var hubRows []hubRow
	for _, hb := range hubs {
		hubRows = append(hubRows, hubRow{hb, strconv.FormatFloat(float64(h.svc.RepoSize(hb.Slug))/1048576, 'f', 1, 64), hb.Owner != "" && hb.Slug == hub.PersonalHub(hb.Owner)})
	}
	plans, _ := h.svc.Store.ListPlans(r.Context())
	invites, _ := h.svc.Store.ListAllInvites(r.Context())
	links, _ := h.svc.Store.ListLoginLinks(r.Context())
	type linkRow struct {
		store.LoginLink
		Created, Until string
	}
	var linkRows []linkRow
	for _, l := range links {
		row := linkRow{LoginLink: l}
		if at, err := time.Parse(time.RFC3339, l.CreatedAt); err == nil {
			row.Created = relTime(at)
		}
		if at, err := time.Parse(time.RFC3339, l.ExpiresAt); err == nil {
			row.Until = at.Local().Format("02.01 15:04")
		}
		linkRows = append(linkRows, row)
	}
	d := map[string]any{
		"Title": "админка", "Nav": "admin", "Tab": "service", "Accounts": accounts, "Hubs": hubRows, "Plans": plans, "Invites": invites, "Links": linkRows, "Directs": h.svc.Store.CountDirectHubs(r.Context()),
	}
	if h.Mail != nil {
		st := h.Mail.Status()
		d["MailDesc"], d["MailStatus"] = h.Mail.Describe(), st
		if !st.LastOK.IsZero() {
			d["MailLastOK"] = st.LastOK.Format("02.01 15:04")
		}
		if !st.LastErrAt.IsZero() {
			d["MailLastErrAt"] = st.LastErrAt.Format("02.01 15:04")
		}
	}
	h.render(w, "admin", withFlash(w, r, h.page(t, d)))
}

func (h *Handler) adminUser(w http.ResponseWriter, r *http.Request) {
	t := h.adminSession(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	who := r.PathValue("handle")
	if r.FormValue("do") == "delete" { // боты; человека удаляют на его странице
		if who == t.Handle {
			h.redirectErr(w, r, "/admin", "себя удалять нельзя")
			return
		}
		if err := h.svc.DeleteAccount(r.Context(), who); err != nil {
			h.redirectErr(w, r, "/admin", err.Error())
			return
		}
		h.redirectOK(w, r, "/admin", "аккаунт "+who+" удалён")
		return
	}
	if owner := strings.ToLower(strings.TrimSpace(r.FormValue("bot_owner"))); owner != "" {
		if acc, err := h.svc.Store.GetAccount(r.Context(), who); err == nil && acc.BotOwner != "" && acc.BotOwner != owner {
			if err := h.svc.AssignBotOwner(r.Context(), who, owner); err != nil {
				h.redirectErr(w, r, "/admin", err.Error())
				return
			}
		}
	}
	quota, err := strconv.Atoi(strings.TrimSpace(r.FormValue("invite_quota")))
	if err != nil {
		quota = -1
	}
	admin := r.FormValue("is_admin") == "1"
	disabled := r.FormValue("disabled") == "1"
	if who == t.Handle {
		admin, disabled = true, false // себя не разжаловать и не отключить: админка осталась бы без хозяина
	}
	if err := h.svc.UpdateAccount(r.Context(), who, r.FormValue("plan"), quota, admin, disabled); err != nil {
		h.redirectErr(w, r, "/admin", err.Error())
		return
	}
	if _, has := r.Form["email"]; has { // почту правит и админ: человек мог ошибиться при регистрации и потерять доступ
		email := strings.TrimSpace(r.FormValue("email"))
		if email != "" {
			addr, ok := mail.ValidAddress(email)
			if !ok {
				h.redirectErr(w, r, "/admin", who+": остальное сохранено, а почта «"+email+"» не похожа на адрес")
				return
			}
			email = addr
		}
		if acc, err := h.svc.Store.GetAccount(r.Context(), who); err == nil && acc.BotOwner == "" && acc.Email != email {
			if err := h.svc.Store.SetAccountEmail(r.Context(), who, email); err != nil {
				h.redirectErr(w, r, "/admin", err.Error())
				return
			}
			_, _ = h.svc.Store.RevokeLoginLinks(r.Context(), who, "email") // неподтверждённая смена почты больше не действует
			h.svc.Record(r.Context(), "account.email", who, "", acc.Email+" → "+email)
			log.Printf("access: %s сменил почту аккаунта %s", t.Handle, who)
		}
	}
	h.redirectOK(w, r, "/admin", who+": сохранено")
}

// adminHubOwner назначает владельца хаба: прежний ушёл или хаб остался без владельца.
func (h *Handler) adminHubOwner(w http.ResponseWriter, r *http.Request) {
	t := h.adminSession(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	slug, to := r.PathValue("hub"), strings.ToLower(strings.TrimSpace(r.FormValue("to")))
	if err := h.svc.AssignOwner(r.Context(), slug, to, t.Handle); err != nil {
		h.redirectErr(w, r, "/admin", err.Error())
		return
	}
	h.redirectOK(w, r, "/admin", to+" — владелец хаба "+slug)
}

func (h *Handler) adminHubDelete(w http.ResponseWriter, r *http.Request) {
	t := h.adminSession(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	if err := h.svc.DeleteHub(r.Context(), r.PathValue("hub")); err != nil {
		h.redirectErr(w, r, "/admin", err.Error())
		return
	}
	h.redirectOK(w, r, "/admin", "хаб удалён")
}

func (h *Handler) adminPlan(w http.ResponseWriter, r *http.Request) {
	t := h.adminSession(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	if !hub.ValidName(r.PathValue("name")) {
		h.redirectErr(w, r, "/admin", "имя набора лимитов: латиница, цифры, точка, дефис")
		return
	}
	n := func(k string) int { v, _ := strconv.Atoi(strings.TrimSpace(r.FormValue(k))); return v }
	p := store.Plan{Name: r.PathValue("name"), Title: strings.TrimSpace(r.FormValue("title")), Hubs: n("hubs"), Members: n("members"), Projects: n("projects"),
		Slots: n("slots"), MessagesMonth: n("messages_month"), RepoMB: n("repo_mb"), Invites: n("invites"), Waits: n("waits"), Secrets: n("secrets"), SecretDays: n("secret_days")}
	if p.Title == "" {
		p.Title = p.Name
	}
	if err := h.svc.Store.UpsertPlan(r.Context(), p); err != nil {
		h.redirectErr(w, r, "/admin", err.Error())
		return
	}
	h.svc.Record(r.Context(), "limits.update", p.Name, "", "")
	h.redirectOK(w, r, "/admin", "лимиты "+p.Name+" сохранены")
}

func (h *Handler) adminInviteRevoke(w http.ResponseWriter, r *http.Request) {
	t := h.adminSession(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	_ = h.svc.Store.RevokeInvite(r.Context(), r.PathValue("code"))
	h.svc.Record(r.Context(), "invite.revoke", "", "", "")
	h.redirectOK(w, r, "/admin", "приглашение отозвано")
}

// loginLimiter — попытки входа по IP.
var loginLimiter = ratelimit.New(0.2, 10)
