package web

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/store"
)

// Организация: правила сервиса, журнал действий, страница человека с уходом одной кнопкой, стоп-кран агентов и
// ссылки MCP. Сервис целиком — одна организация, её ведут администраторы сервиса.

// dayOption — пункт выбора срока токена.
type dayOption struct {
	Days  int
	Label string
	Cur   bool
}

// tokenDays — сроки, которые можно выбрать новому токену по правилам организации.
func (h *Handler) tokenDays(ctx context.Context) []dayOption {
	org := h.svc.Org(ctx)
	var out []dayOption
	add := func(d int, label string) {
		if _, err := org.LifeDays(d); err != nil {
			return
		}
		for _, o := range out {
			if o.Days == d {
				return
			}
		}
		out = append(out, dayOption{d, label, d == org.TokenDays})
	}
	add(0, "бессрочно")
	for _, d := range []int{7, 30, 90, 180, 365} {
		add(d, strconv.Itoa(d)+" дней")
	}
	if org.TokenDays > 0 {
		add(org.TokenDays, strconv.Itoa(org.TokenDays)+" дней")
	}
	return out
}

// formDays — срок из формы; поля нет — по умолчанию организации.
func (h *Handler) formDays(r *http.Request) (int, error) {
	v := strings.TrimSpace(r.FormValue("days"))
	want := -1
	if v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 3650 {
			return 0, errors.New("срок токена — число дней, 0 — бессрочно")
		}
		want = n
	}
	return h.svc.Org(r.Context()).LifeDays(want)
}

// expiryLabel — срок токена словами: «до 5 янв.», "" — бессрочный.
func expiryLabel(exp string) string {
	t, err := time.Parse(time.RFC3339, exp)
	if err != nil {
		return ""
	}
	return "до " + t.Local().Format("02.01.2006")
}

// --- правила организации ------------------------------------------------------------------------------

func (h *Handler) orgPage(w http.ResponseWriter, r *http.Request) {
	t := h.adminSession(w, r)
	if t == nil {
		return
	}
	h.render(w, "org", withFlash(w, r, h.page(t, map[string]any{"Title": "правила организации", "Nav": "admin", "Tab": "org", "Org": h.svc.Org(r.Context())})))
}

func (h *Handler) orgSave(w http.ResponseWriter, r *http.Request) {
	t := h.adminSession(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	n := func(k string) int { v, _ := strconv.Atoi(strings.TrimSpace(r.FormValue(k))); return v }
	o := h.svc.Org(r.Context())
	o.Name, o.TokenDays, o.TokenDaysMax = r.FormValue("name"), n("token_days"), n("token_days_max")
	o.ApproveAll, o.NoForward = r.FormValue("approve_all") == "1", r.FormValue("no_forward") == "1"
	o.SecretsPolicy, o.AuditDays = r.FormValue("secrets_policy"), n("audit_days")
	if h.SSO != nil { // без подключённого SSO этих полей в форме нет
		o.SSOOnly, o.SSONoCreate, o.SSOLinkEmail = r.FormValue("sso_only") == "1", r.FormValue("sso_create") != "1", r.FormValue("sso_link_email") == "1"
		o.SSODays, o.SSOAdminGroup = n("sso_days"), r.FormValue("sso_admin_group")
		if o.SSOOnly && h.svc.Store.SSOOf(r.Context(), t.Handle) == nil {
			h.redirectErr(w, r, "/admin/org", "сначала сам войди через "+h.ssoName()+" (привязка — на странице «Устройства и агенты»): иначе после выхода ты не вернёшься")
			return
		}
	}
	if err := h.svc.SaveOrg(r.Context(), o, t.Handle); err != nil {
		h.redirectErr(w, r, "/admin/org", err.Error())
		return
	}
	h.redirectOK(w, r, "/admin/org", "правила сохранены")
}

// --- журнал действий ----------------------------------------------------------------------------------

// auditNames — действия журнала по-человечески.
var auditNames = map[string]string{
	"login": "вошёл на сайт", "logout": "вышел с сайта", "login.failed": "неудачный вход",
	"token.create": "выдан токен", "token.revoke": "отозван токен", "sessions.revoke": "закрыты сессии", "agent.delete": "удалён агент",
	"agent.stop": "агент остановлен", "agent.start": "агент запущен", "agent.budget": "бюджет агента",
	"account.create": "заведён аккаунт", "account.disable": "отключён аккаунт", "account.enable": "включён аккаунт", "account.delete": "удалён аккаунт",
	"account.limits": "лимиты аккаунта", "account.email": "почта аккаунта", "account.offboard": "уход человека",
	"admin.grant": "права администратора выданы", "admin.revoke": "права администратора сняты", "login_link.create": "выписана ссылка входа", "login_link.revoke": "отменены ссылки входа",
	"bot.create": "заведён бот", "bot.owner": "бот передан", "bot.delete": "удалён бот",
	"hub.create": "создан хаб", "hub.delete": "удалён хаб", "hub.settings": "настройки хаба", "hub.transferred": "передан хаб",
	"member.joined": "вступил в хаб", "member.left": "вышел из хаба", "member.removed": "исключён из хаба", "member.role": "роль в хабе",
	"invite.create": "создано приглашение", "invite.revoke": "отозвано приглашение",
	"secret.put": "положен секрет", "secret.read": "прочитан секрет", "secret.revoke": "отозван секрет",
	"limits.update": "изменён набор лимитов", "letter.erased": "удалено письмо", "mail.off": "уведомления почтой выключены", "sso.link": "привязан SSO", "sso.unlink": "отвязан SSO",
	"group.update": "изменена группа", "group.delete": "удалена группа", "group.join": "добавлен в группу", "group.leave": "убран из группы", "group.hub": "хаб группы", "settings.update": "изменены правила", "telegram.link": "привязан Telegram", "telegram.unlink": "отвязан Telegram",
}

// auditGroups — отбор журнала: начало действия и название.
func auditGroups() [][2]string {
	return [][2]string{{"log", "входы и выходы"}, {"token.", "токены"}, {"agent.", "агенты"}, {"account.", "аккаунты"}, {"admin.", "права администратора"}, {"bot.", "боты"},
		{"hub.", "хабы"}, {"group.", "группы"}, {"sso.", "привязки SSO"}, {"member.", "участники хабов"}, {"invite.", "приглашения"}, {"letter.", "удалённые письма"}, {"secret.", "секреты"}, {"settings.", "правила"}}
}

type auditView struct {
	store.AuditRow
	When, What string
}

func (h *Handler) auditFilter(r *http.Request) store.AuditFilter {
	q := r.URL.Query()
	f := store.AuditFilter{Who: strings.ToLower(strings.TrimSpace(q.Get("who"))), Action: strings.TrimSpace(q.Get("action")), Hub: strings.TrimSpace(q.Get("hub"))}
	if d, _ := strconv.Atoi(q.Get("days")); d > 0 {
		f.Since = time.Now().AddDate(0, 0, -d)
	}
	f.Before, _ = strconv.ParseInt(q.Get("before"), 10, 64)
	return f
}

func (h *Handler) auditPage(w http.ResponseWriter, r *http.Request) {
	t := h.adminSession(w, r)
	if t == nil {
		return
	}
	const page = 100
	f := h.auditFilter(r)
	f.Limit = page + 1
	rows, err := h.svc.Store.ListAudit(r.Context(), f)
	if err != nil {
		h.internal(w, r, err)
		return
	}
	next := ""
	q := r.URL.Query()
	if len(rows) > page {
		rows = rows[:page]
		q.Set("before", strconv.FormatInt(rows[page-1].ID, 10))
		next = "/admin/audit?" + q.Encode()
	}
	q.Del("before")
	view := make([]auditView, len(rows))
	for i, a := range rows {
		view[i] = auditView{AuditRow: a, What: auditNames[a.Action]}
		if view[i].What == "" {
			view[i].What = a.Action
		}
		if at, err := time.Parse(time.RFC3339, a.At); err == nil {
			view[i].When = at.Local().Format("02.01 15:04:05")
		}
	}
	h.render(w, "audit", withFlash(w, r, h.page(t, map[string]any{"Title": "журнал действий", "Nav": "admin", "Tab": "audit", "Rows": view, "F": f, "Days": r.URL.Query().Get("days"),
		"Next": next, "CSV": "/admin/audit.csv?" + q.Encode(), "KeepDays": h.svc.Org(r.Context()).AuditDays})))
}

// auditCSV — выгрузка журнала с теми же фильтрами (до 100 000 записей). Сама выгрузка тоже видна в журнале.
func (h *Handler) auditCSV(w http.ResponseWriter, r *http.Request) {
	t := h.adminSession(w, r)
	if t == nil {
		return
	}
	f := h.auditFilter(r)
	f.Limit = 100000
	rows, err := h.svc.Store.ListAudit(r.Context(), f)
	if err != nil {
		h.internal(w, r, err)
		return
	}
	h.svc.Record(r.Context(), "audit.export", "", "", fmt.Sprintf("записей %d", len(rows)))
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="aixchange-audit-`+time.Now().UTC().Format("20060102-1504")+`.csv"`)
	noStore(w)
	c := csv.NewWriter(w)
	_ = c.Write([]string{"id", "at", "actor", "via", "action", "target", "hub", "ip", "detail"})
	for _, a := range rows {
		rec := []string{strconv.FormatInt(a.ID, 10), a.At, a.Actor, a.Via, a.Action, a.Target, a.Hub, a.IP, a.Detail}
		for i, v := range rec { // таблица не должна выполнить чужой текст как формулу
			if v != "" && strings.ContainsRune("=+-@\t\r", rune(v[0])) {
				rec[i] = "'" + v
			}
		}
		_ = c.Write(rec)
	}
	c.Flush()
}

// --- человек ------------------------------------------------------------------------------------------

func (h *Handler) personPage(w http.ResponseWriter, r *http.Request) {
	t := h.adminSession(w, r)
	if t == nil {
		return
	}
	ctx, who := r.Context(), r.PathValue("handle")
	acc, err := h.svc.Store.GetAccountInfo(ctx, who)
	if err != nil {
		h.fail(w, r, http.StatusNotFound, "аккаунта "+who+" нет")
		return
	}
	if acc.BotOwner != "" {
		http.Redirect(w, r, "/admin/people/"+url.PathEscape(acc.BotOwner), http.StatusSeeOther)
		return
	}
	devices, _ := h.svc.Store.ListDevices(ctx, who)
	type devRow struct {
		store.Device
		Seen, Expires string
	}
	var tokens []devRow
	sessions := 0
	for _, d := range devices {
		if d.Kind == "web" {
			sessions++
			continue
		}
		seen := "ни разу"
		if at, err := time.Parse(time.RFC3339, d.LastUsedAt); err == nil {
			seen = relTime(at)
		}
		tokens = append(tokens, devRow{d, seen, expiryLabel(d.ExpiresAt)})
	}
	hubs, _ := h.svc.Store.ListHubs(ctx, who)
	type hubRow struct{ Slug, Name, Role string }
	var hubRows []hubRow
	for _, hb := range hubs {
		if hb.Kind == store.KindDirect { // с кем человек переписывается лично, администратору знать незачем
			continue
		}
		role := ""
		if m, err := h.svc.Store.GetMember(ctx, hb.Slug, who); err == nil {
			role = m.Role
		}
		hubRows = append(hubRows, hubRow{hb.Slug, hb.Name, role})
	}
	chat, _ := h.svc.Store.TelegramChat(ctx, who)
	people, _ := h.svc.Store.ListAccounts(ctx)
	h.render(w, "person", withFlash(w, r, h.page(t, map[string]any{"Title": who, "Nav": "admin", "Tab": "people", "P": acc, "Tokens": tokens, "Sessions": sessions, "PHubs": hubRows,
		"Personal": hub.PersonalHub(who), "PBots": h.myBots(ctx, who), "PAgents": h.myAgents(ctx, who, devices), "AllStopped": h.svc.AgentStopped(ctx, who, ""), "HasTg": chat != nil, "SSOID": h.svc.Store.SSOOf(ctx, who), "PGroups": groupsOf(h, ctx, who),
		"People": people, "Self": who == t.Handle})))
}

func (h *Handler) personAction(w http.ResponseWriter, r *http.Request) {
	t := h.adminSession(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	ctx, who := r.Context(), r.PathValue("handle")
	back := "/admin/people/" + url.PathEscape(who)
	to := strings.ToLower(strings.TrimSpace(r.FormValue("to")))
	switch r.PathValue("action") {
	case "offboard":
		if who == t.Handle {
			h.redirectErr(w, r, back, "себя уволить нельзя: это сделает другой администратор")
			return
		}
		res, err := h.svc.Offboard(ctx, who, to, t.Handle)
		if err != nil {
			h.redirectErr(w, r, back, err.Error())
			return
		}
		msg := fmt.Sprintf("%s: доступ закрыт, отозвано токенов и сессий — %d", who, res.Tokens)
		if to != "" {
			msg += fmt.Sprintf("; %s получил хабов — %d, ботов — %d, открытых задач — %d", to, len(res.Hubs), len(res.Bots), res.Tasks)
		}
		if len(res.Left) > 0 {
			msg += "; задачи остались в хабах, где " + to + " не участник: " + strings.Join(res.Left, ", ")
		}
		h.redirectOK(w, r, back, msg)
	case "handover":
		hubs, bots, err := h.svc.Handover(ctx, who, to, t.Handle)
		if err != nil {
			h.redirectErr(w, r, back, err.Error())
			return
		}
		h.redirectOK(w, r, back, fmt.Sprintf("%s → %s: передано хабов %d, ботов %d", who, to, len(hubs), len(bots)))
	case "revoke-all":
		n, err := h.svc.Store.RevokeAll(ctx, who)
		if err != nil {
			h.redirectErr(w, r, back, err.Error())
			return
		}
		h.svc.Record(ctx, "token.revoke", who, "", fmt.Sprintf("все токены и сессии: %d", n))
		h.redirectOK(w, r, back, fmt.Sprintf("отозвано токенов и сессий — %d", n))
	case "delete":
		if who == t.Handle {
			h.redirectErr(w, r, back, "себя удалять нельзя")
			return
		}
		if err := h.svc.DeleteAccount(ctx, who); err != nil {
			h.redirectErr(w, r, back, err.Error())
			return
		}
		h.redirectOK(w, r, "/admin", "аккаунт "+who+" удалён")
	case "sso-unlink":
		if err := h.svc.Store.UnlinkSSO(ctx, who); err != nil {
			h.redirectErr(w, r, back, err.Error())
			return
		}
		h.svc.Record(ctx, "sso.unlink", who, "", "")
		h.redirectOK(w, r, back, "привязка к "+h.ssoName()+" снята: при следующем входе человек привяжется заново")
	case "agent":
		if err := h.agentCtl(r, who, t.Handle, true); err != nil {
			h.redirectErr(w, r, back, err.Error())
			return
		}
		h.redirectOK(w, r, back, "сделано")
	default:
		h.notFound(w, r)
	}
}

// adminErase — удаление письма администратором сервиса в хабе, где он не участник: по хабу и имени файла, не
// читая письма. Действие видно в журнале и в ленте хаба.
func (h *Handler) adminErase(w http.ResponseWriter, r *http.Request) {
	t := h.adminSession(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	slug, file := strings.TrimSpace(r.FormValue("hub")), strings.TrimSpace(r.FormValue("file"))
	if s, f, ok := strings.Cut(file, ":"); ok && slug == "" {
		slug, file = s, f
	}
	file = file[strings.LastIndexByte(file, '/')+1:]
	if _, err := h.svc.Store.GetHub(r.Context(), slug); err != nil {
		h.redirectErr(w, r, "/admin#erase", "хаба «"+slug+"» нет")
		return
	}
	res, err := h.svc.EraseLetter(r.Context(), slug, file, t.Handle, r.FormValue("reason"))
	if err != nil {
		h.redirectErr(w, r, "/admin#erase", err.Error())
		return
	}
	if left := res.LeftText(); left != "" {
		h.redirectErr(w, r, "/admin#erase", left)
		return
	}
	h.redirectOK(w, r, "/admin#erase", erasedText(res))
}

// --- стоп-кран и бюджет агента ------------------------------------------------------------------------

// agentCtl — действие формы над агентом человека who: do=stop|start|budget, project "" — все агенты.
func (h *Handler) agentCtl(r *http.Request, who, by string, admin bool) error {
	ctx, project := r.Context(), strings.TrimSpace(r.FormValue("project"))
	switch r.FormValue("do") {
	case "stop":
		return h.svc.StopAgent(ctx, who, project, by, r.FormValue("reason"))
	case "start":
		return h.svc.StartAgent(ctx, who, project, by, admin)
	case "budget":
		n, err := strconv.Atoi(strings.TrimSpace(r.FormValue("budget")))
		if err != nil {
			return errors.New("бюджет — число писем в сутки, 0 — без лимита")
		}
		return h.svc.SetAgentBudget(ctx, who, project, n)
	}
	return errors.New("неизвестное действие — обнови страницу")
}

func (h *Handler) myAgentCtl(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	msg := map[string]string{"stop": "агент остановлен", "start": "агент снова работает", "budget": "бюджет сохранён"}[r.FormValue("do")]
	h.finish(w, r, "/me#agents", msg, h.agentCtl(r, t.Handle, t.Handle, false))
}

// --- ссылка MCP ---------------------------------------------------------------------------------------

// newMCPLink — адрес MCP-сервера с зашитым ключом: клиенту, который умеет только «вставьте ссылку», не нужны ни
// заголовки, ни OAuth. Ключ — токен именованного агента; сайт он не открывает.
func (h *Handler) newMCPLink(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	ctx, back := r.Context(), "/me#mcp"
	agent := strings.ToLower(strings.TrimSpace(r.FormValue("agent")))
	if !hub.ValidProject(agent) {
		h.redirectErr(w, r, back, "имя агента: латиница в нижнем регистре, цифры, точка, дефис (claude, chatgpt, cursor)")
		return
	}
	slug := strings.TrimSpace(r.FormValue("hub"))
	if slug != "" {
		if _, err := h.svc.Store.GetMember(ctx, slug, t.Handle); err != nil {
			h.redirectErr(w, r, back, "ты не участник хаба "+slug)
			return
		}
	}
	days, err := h.formDays(r)
	if err != nil {
		h.redirectErr(w, r, back, err.Error())
		return
	}
	if err := h.svc.Store.PutAgent(ctx, t.Handle, agent, ""); err != nil {
		h.internal(w, r, err)
		return
	}
	tok, err := h.svc.IssueToken(ctx, store.TokenSpec{Handle: t.Handle, Name: "MCP " + agent, Kind: "device", Hub: slug, Agent: agent, Scope: store.ScopeMCP, Days: days})
	if err != nil {
		h.redirectErr(w, r, back, err.Error())
		return
	}
	noStore(w)
	h.render(w, "mcplink", h.page(t, map[string]any{"Title": "ссылка MCP", "Nav": "me", "Link": h.publicURL + "/mcp/k/" + tok, "Agent": agent, "Hub": slug, "Days": days}))
}

func groupsOf(h *Handler, ctx context.Context, who string) []string {
	list, _ := h.svc.Store.GroupsOf(ctx, who)
	return list
}

// --- группы -------------------------------------------------------------------------------------------

func (h *Handler) groupsPage(w http.ResponseWriter, r *http.Request) {
	t := h.adminSession(w, r)
	if t == nil {
		return
	}
	ctx := r.Context()
	groups, err := h.svc.Store.ListGroups(ctx)
	if err != nil {
		h.internal(w, r, err)
		return
	}
	accounts, _ := h.svc.Store.ListAccounts(ctx)
	all, _ := h.svc.Store.ListHubStats(ctx)
	var hubs []store.HubStats
	for _, hb := range all {
		if hb.Owner == "" || hb.Slug != hub.PersonalHub(hb.Owner) {
			hubs = append(hubs, hb)
		}
	}
	h.render(w, "groups", withFlash(w, r, h.page(t, map[string]any{"Title": "группы", "Nav": "admin", "Tab": "groups", "Groups": groups, "People": accounts, "AllHubs": hubs})))
}

func (h *Handler) groupSave(w http.ResponseWriter, r *http.Request) {
	t := h.adminSession(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	if err := h.svc.SaveGroup(r.Context(), r.FormValue("name"), r.FormValue("title"), r.FormValue("sso_name")); err != nil {
		h.redirectErr(w, r, "/admin/groups", err.Error())
		return
	}
	h.redirectOK(w, r, "/admin/groups", "группа сохранена")
}

func (h *Handler) groupAction(w http.ResponseWriter, r *http.Request) {
	t := h.adminSession(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	ctx, name := r.Context(), r.PathValue("name")
	who, slug := strings.TrimSpace(r.FormValue("handle")), strings.TrimSpace(r.FormValue("hub"))
	msg := "сделано"
	var err error
	switch r.PathValue("action") {
	case "add":
		err = h.svc.SetGroupMember(ctx, name, who, true)
		msg = who + " в группе " + name
	case "remove":
		err = h.svc.SetGroupMember(ctx, name, who, false)
		msg = who + " убран из группы " + name
	case "hub":
		var a, d int
		a, d, err = h.svc.SetGroupHub(ctx, name, slug, r.FormValue("role"))
		msg = fmt.Sprintf("хаб %s: участий добавлено — %d, снято — %d", slug, a, d)
	case "delete":
		var n int
		n, err = h.svc.DeleteGroup(ctx, name)
		msg = fmt.Sprintf("группа %s удалена, участий снято — %d", name, n)
	default:
		h.notFound(w, r)
		return
	}
	if err != nil {
		h.redirectErr(w, r, "/admin/groups", err.Error())
		return
	}
	h.redirectOK(w, r, "/admin/groups#g-"+name, msg)
}
