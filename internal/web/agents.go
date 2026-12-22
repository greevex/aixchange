package web

import (
	"context"
	"html/template"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/store"
)

// Агенты человека — подаккаунты внутри аккаунта. Агент — это «человек × проект»: адрес @<агент>:<человек>,
// письма подписаны «человек/агент». Агент в репозитории получает имя от репозитория; агенту без репозитория
// (ассистент, бот, облачная сессия) имя даёт человек, и его токен привязан к этому имени.

// agentRow — агент на странице «Устройства и агенты».
type agentRow struct {
	Name     string
	Title    string
	Named    bool           // заведён по имени (токен привязан), а не репозиторием
	Addrs    []string       // хаб:@агент:человек — где агент заведён
	Devices  []store.Device // токены, привязанные к агенту
	LastSent string         // когда агент последний раз писал
	State    string         // listening | online | offline — по привязанным токенам
	Stopped  *hub.AgentStop // стоп-кран: кем и почему остановлен
	Budget   int            // писем в сутки; 0 — без своего лимита
	Today    int            // отправлено сегодня (считается, когда задан бюджет)
}

// myAgents — все агенты человека: заведённые в хабах (паспорта) и именованные (даже если ещё нигде не писали).
func (h *Handler) myAgents(ctx context.Context, handle string, devices []store.Device) []agentRow {
	rows := map[string]*agentRow{}
	get := func(name string) *agentRow {
		if r, ok := rows[name]; ok {
			return r
		}
		r := &agentRow{Name: name, State: "offline"}
		rows[name] = r
		return r
	}
	slots, _ := h.svc.Store.SlotsOf(ctx, handle)
	for _, s := range slots {
		r := get(s.Project)
		r.Addrs = append(r.Addrs, s.Hub+":@"+s.Project+":"+handle)
	}
	named, _ := h.svc.Store.ListAgents(ctx, handle)
	for _, a := range named {
		r := get(a.Name)
		r.Named, r.Title = true, a.Title
	}
	for _, d := range devices {
		if d.Agent == "" {
			continue
		}
		r := get(d.Agent)
		r.Named = true
		r.Devices = append(r.Devices, d)
		lu, _ := time.Parse(time.RFC3339, d.LastUsedAt)
		if st, _ := h.svc.Presence.State(d.ID, lu); st == "listening" || (st == "online" && r.State != "listening") {
			r.State = st
		}
	}
	last, _ := h.svc.Store.AgentLastSent(ctx, handle)
	ctl, _ := h.svc.Store.ListAgentCtl(ctx, handle)
	for name := range ctl { // остановленный агент виден, даже если нигде не заведён
		if name != "" && ctl[name].StoppedAt != "" {
			get(name)
		}
	}
	out := make([]agentRow, 0, len(rows))
	for name, r := range rows {
		if d := last[name]; d != "" {
			if t, err := time.Parse(time.RFC3339, d); err == nil {
				r.LastSent = relTime(t)
			}
		}
		sort.Strings(r.Addrs)
		if c, ok := ctl[name]; ok {
			if c.StoppedAt != "" {
				r.Stopped = &hub.AgentStop{By: c.StoppedBy, Reason: c.Reason, Agent: "@" + name}
			}
			if r.Budget = c.Budget; r.Budget > 0 {
				r.Today, _ = h.svc.Store.CountAgentDay(ctx, handle, name)
			}
		}
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// newAgent — подключить агента по имени: код подключения, по которому токен будет привязан к агенту.
func (h *Handler) newAgent(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	ctx := r.Context()
	name := strings.ToLower(strings.TrimSpace(r.FormValue("name")))
	title := strings.Join(strings.Fields(r.FormValue("title")), " ")
	if len([]rune(title)) > 80 {
		title = string([]rune(title)[:80])
	}
	hubSlug := strings.TrimSpace(r.FormValue("hub"))
	if !hub.ValidProject(name) {
		h.redirectErr(w, r, "/me#agents", "имя агента: латиница в нижнем регистре, цифры, точка, дефис; начинается с буквы или цифры (assistant, jarvis, ci)")
		return
	}
	if hubSlug != "" {
		if _, err := h.svc.Store.GetMember(ctx, hubSlug, t.Handle); err != nil {
			h.redirectErr(w, r, "/me#agents", "ты не участник хаба "+hubSlug)
			return
		}
	}
	if err := h.svc.Store.PutAgent(ctx, t.Handle, name, title); err != nil {
		h.redirectErr(w, r, "/me#agents", "агент не заведён: попробуй ещё раз")
		return
	}
	days, err := h.formDays(r)
	if err != nil {
		h.redirectErr(w, r, "/me#agents", err.Error())
		return
	}
	code, exp, err := h.svc.Store.NewAgentPairingCode(ctx, t.Handle, hubSlug, "", name, days)
	if err != nil {
		h.redirectErr(w, r, "/me#agents", "код подключения не выдан: попробуй ещё раз")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	h.render(w, "pair", h.page(t, map[string]any{"Title": "подключить агента", "Nav": "me", "HubSlug": hubSlug, "Code": code, "Expires": exp.Local().Format("15:04"),
		"Link": h.publicURL + "/pair/" + code, "Setup": h.publicURL + "/pair/" + code + "/setup.sh", "Hub": hubSlug, "Agent": name, "AgentTitle": title}))
}

// deleteAgent — убрать именованного агента: его токены отзываются, письма и паспорта в хабах остаются.
func (h *Handler) deleteAgent(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	name := r.PathValue("name")
	if err := h.svc.Store.DeleteAgent(r.Context(), t.Handle, name); err != nil {
		h.finish(w, r, "/me#agents", "", err)
		return
	}
	h.svc.Record(r.Context(), "agent.delete", t.Handle, "", "@"+name)
	h.finish(w, r, "/me#agents", "агент @"+name+" отключён: его токены отозваны, письма остались в хабах", nil)
}

// sender — подпись отправителя письма: «человек» или «человек · агент», с адресом агента в подсказке.
func sender(from string) template.HTML {
	handle, project := hub.SplitFrom(from)
	esc := template.HTMLEscapeString
	if project == "" {
		return template.HTML("<b>" + esc(handle) + "</b>")
	}
	return template.HTML(`<b>` + esc(handle) + `</b><span class="ag" title="агент @` + esc(project) + `:` + esc(handle) + ` — пиши ему по этому адресу">@` + esc(project) + `</span>`)
}
