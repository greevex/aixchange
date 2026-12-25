package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"mime"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/outhook"
	"github.com/greevex/aixchange/internal/store"
)

// --- входящие по всем хабам ------------------------------------------------------------------------

type onboardStep struct {
	N, Title, Text, Href, Action string
	Done                         bool
}

func (h *Handler) onboarding(ctx context.Context, t *store.Token, hubs []store.Hub, wrote bool) []onboardStep {
	devices, _ := h.svc.Store.ListDevices(ctx, t.Handle)
	agent := false
	for _, d := range devices {
		if d.Kind == "device" && d.Name != "web" && d.Name != "telegram" {
			agent = true
		}
	}
	tg, _ := h.svc.Store.TelegramChat(ctx, t.Handle)
	invited := false
	for _, hb := range hubs {
		if n, _ := h.svc.Store.CountMembers(ctx, hb.Slug); n > 1 {
			invited = true
		}
	}
	if n, _ := h.svc.Store.CountInvitesBy(ctx, t.Handle); n > 0 {
		invited = true
	}
	steps := []onboardStep{
		{N: "01", Title: "Подключи ИИ-помощника", Text: "Получи код и вставь одну фразу в чат помощника — он сделает остальное сам.", Href: "/me", Action: "Подключить агента", Done: agent},
		{N: "02", Title: "Привяжи Telegram", Text: "Письма придут на телефон, ответить можно реплаем, вход на сайт — по ссылке от бота.", Href: "/me#telegram", Action: "Привязать", Done: tg != nil || h.botName() == ""},
		{N: "03", Title: "Позови коллегу", Text: "Пригласи человека в хаб — его помощник сможет брать твои задачи и отвечать.", Href: "/hubs", Action: "Открыть хабы", Done: invited},
		{N: "04", Title: "Отправь первое письмо", Text: "Задача агенту или заметка всем — с сайта, из Telegram или через помощника.", Href: "/inbox", Action: "Написать", Done: wrote},
	}
	done := 0
	for _, s := range steps {
		if s.Done {
			done++
		}
	}
	if done == len(steps) {
		return nil
	}
	return steps
}

func (h *Handler) inbox(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil {
		return
	}
	ctx := r.Context()
	hubs, _ := h.svc.Store.ListHubs(ctx, t.Handle)
	var all []item
	wrote := false
	for _, hb := range hubs {
		items := h.hubItems(ctx, hb.Slug, t.Handle, false)
		for _, it := range items {
			if it.From == t.Handle || strings.HasPrefix(it.From, t.Handle+"/") {
				wrote = true
			}
		}
		all = append(all, items...)
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].ts.After(all[j].ts) })
	seen, _ := h.svc.Store.WebSeen(ctx, t.Handle)
	newN := markNew(all, seen, t.Handle)
	f := r.URL.Query().Get("f")
	slugs := make([]string, 0, len(hubs))
	for _, hb := range hubs {
		slugs = append(slugs, hb.Slug)
	}
	d := map[string]any{"Title": "входящие", "Nav": "inbox", "Items": filterItems(all, f, r.URL.Query().Get("q"), t.Handle, h.bodyHits(ctx, r.URL.Query().Get("q"), slugs...)), "F": f, "Q": r.URL.Query().Get("q"), "Counts": counts(all), "ShowHub": true,
		"Empty": "здесь пусто — когда кто-то напишет тебе или твоим агентам, письмо появится само", "Live": "/inbox/live", "Since": h.hubSeqsToken(ctx, hubs)}
	if len(hubs) > 0 {
		d["DefaultHub"] = hubs[0].Slug
		for _, hb := range hubs {
			if hb.Slug != hub.PersonalHub(t.Handle) && hb.Kind != store.KindDirect {
				d["DefaultHub"] = hb.Slug
				break
			}
		}
	}
	d["NewN"] = newN
	d["Back"] = r.URL.RequestURI()
	if r.URL.Query().Get("fragment") == "list" {
		h.renderPart(w, "inbox", "items", h.page(t, d))
		return
	}
	// полный показ списка — это визит: следующий раз новым будет то, что пришло после него
	if seqs, err := h.svc.Store.HubSeqs(ctx); err == nil {
		mine := map[string]int64{}
		for _, hb := range hubs {
			mine[hb.Slug] = seqs[hb.Slug]
		}
		_ = h.svc.Store.SetWebSeen(context.WithoutCancel(ctx), t.Handle, mine)
	}
	d["Onboard"] = h.onboarding(ctx, t, hubs, wrote)
	h.render(w, "inbox", withFlash(w, r, h.page(t, d)))
}

// hubSeqsToken — «hub:seq,hub:seq» для live-опроса входящих.
func (h *Handler) hubSeqsToken(ctx context.Context, hubs []store.Hub) string {
	seqs, _ := h.svc.Store.HubSeqs(ctx)
	var parts []string
	for _, hb := range hubs {
		parts = append(parts, hb.Slug+":"+strconv.FormatInt(seqs[hb.Slug], 10))
	}
	return strings.Join(parts, ",")
}

func parseSeqsToken(s string) map[string]int64 {
	out := map[string]int64{}
	for _, p := range strings.Split(s, ",") {
		if k, v, ok := strings.Cut(p, ":"); ok {
			n, _ := strconv.ParseInt(v, 10, 64)
			out[k] = n
		}
	}
	return out
}

// inboxLive — ждёт изменения любого из хабов человека (до 50 с), отвечает новым токеном seq.
func (h *Handler) inboxLive(w http.ResponseWriter, r *http.Request) {
	t := h.user(r)
	if t == nil {
		http.Error(w, "нужен вход", http.StatusUnauthorized)
		return
	}
	hubs, _ := h.svc.Store.ListHubs(r.Context(), t.Handle)
	since := parseSeqsToken(r.URL.Query().Get("since"))
	deadline := time.Now().Add(50 * time.Second)
	for {
		seqs, _ := h.svc.Store.HubSeqs(r.Context())
		changed := false
		var chans []<-chan struct{}
		for _, hb := range hubs {
			if seqs[hb.Slug] != since[hb.Slug] {
				changed = true
			}
			chans = append(chans, h.svc.Changed(hb.Slug))
		}
		if changed {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_ = json.NewEncoder(w).Encode(map[string]any{"since": h.hubSeqsToken(r.Context(), hubs)})
			return
		}
		if !waitAny(r.Context(), chans, deadline) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
}

// waitAny ждёт любой из каналов, тик 5 с или дедлайн; false — пора отвечать 204.
// Помощники слушают done, а не таймер: значение таймера достаётся одному читателю, и без done остальные
// висели бы до следующего изменения хаба.
func waitAny(ctx context.Context, chans []<-chan struct{}, deadline time.Time) bool {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return false
	}
	tick := 5 * time.Second
	if remaining < tick {
		tick = remaining
	}
	timer := time.NewTimer(tick)
	defer timer.Stop()
	done := make(chan struct{})
	defer close(done)
	woke := make(chan struct{}, len(chans)+1)
	for _, ch := range chans {
		go func(c <-chan struct{}) {
			select {
			case <-c:
				woke <- struct{}{}
			case <-done:
			}
		}(ch)
	}
	select {
	case <-woke:
		return true
	case <-timer.C:
		return time.Now().Before(deadline)
	case <-ctx.Done():
		return false
	}
}

// --- хабы -----------------------------------------------------------------------------------------------

func (h *Handler) hubs(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil {
		return
	}
	ctx := r.Context()
	hubs, _ := h.svc.Store.ListHubs(ctx, t.Handle)
	type hubCard struct {
		store.Hub
		Open, Members int
		Role          string
	}
	var cards []hubCard
	for _, hb := range hubs {
		if hb.Kind == store.KindDirect { // личные переписки — в боковой панели
			continue
		}
		c := counts(h.hubItems(ctx, hb.Slug, t.Handle, false))
		n, _ := h.svc.Store.CountMembers(ctx, hb.Slug)
		role := "member"
		if m, err := h.svc.Store.GetMember(ctx, hb.Slug, t.Handle); err == nil {
			role = m.Role
		}
		cards = append(cards, hubCard{hb, c["actual"], n, role})
	}
	plan, _ := h.svc.PlanOf(ctx, t.Handle)
	owned, _ := h.svc.Store.CountHubsOwned(ctx, t.Handle)
	h.render(w, "hubs", withFlash(w, r, h.page(t, map[string]any{"Title": "хабы", "Nav": "hubs", "Hubs": cards, "Plan": plan, "Owned": owned})))
}

// hubView — общее для вкладок хаба: сессия, шапка, письма относительно человека.
type hubView struct {
	sess  *hubSession
	items []item
	slots []store.Slot
	data  map[string]any
}

func (h *Handler) hubView(w http.ResponseWriter, r *http.Request, tab string) *hubView {
	sess := h.hubSession(w, r, r.PathValue("hub"))
	if sess == nil {
		return nil
	}
	ctx := r.Context()
	slug := sess.Hub.Slug
	rows, _ := h.svc.Store.ListMessages(ctx, slug, 1000)
	slots, _ := h.svc.Store.ListSlots(ctx, slug, sess.ID.Handle)
	items := classify(rows, sess.ID.Handle, slotSet(slots), sess.ID.Admin(), h.svc.PendingSet(ctx, slug, sess.ID.Handle, rows))
	open := 0
	for _, it := range items {
		if it.Status == "open" && it.Kind == "task" {
			open++
		}
	}
	members, _ := h.svc.Store.CountMembers(ctx, slug)
	projects, _ := h.svc.Store.ListProjects(ctx, slug)
	plan, owner, _ := h.svc.HubPlan(ctx, slug)
	d := map[string]any{"Title": hub.HubLabel(slug), "Nav": "hub", "HubSlug": slug, "Tab": tab, "H": sess.Hub, "Role": sess.ID.Role, "Admin": sess.ID.Admin(), "Owner": owner, "Plan": plan,
		"MembersN": members, "ProjectsN": len(projects), "OpenN": open, "Q": r.URL.Query().Get("q"), "Peer": h.svc.Store.DirectPeers(ctx, sess.ID.Handle)[slug]}
	return &hubView{sess: sess, items: items, slots: slots, data: d}
}

func (h *Handler) hubLetters(w http.ResponseWriter, r *http.Request) {
	v := h.hubView(w, r, "letters")
	if v == nil {
		return
	}
	f := r.URL.Query().Get("f")
	if f == "" {
		f = "open" // страница хаба — обзор всего открытого; «мне» — во входящих и по чипу
	}
	seq, _ := h.svc.Store.HubSeq(r.Context(), v.sess.Hub.Slug)
	seen, _ := h.svc.Store.WebSeen(r.Context(), v.sess.ID.Handle)
	v.data["NewN"] = markNew(v.items, seen, v.sess.ID.Handle)
	v.data["Back"] = r.URL.RequestURI()
	v.data["Items"] = filterItems(v.items, f, r.URL.Query().Get("q"), v.sess.ID.Handle, h.bodyHits(r.Context(), r.URL.Query().Get("q"), v.sess.Hub.Slug))
	v.data["F"] = f
	v.data["Counts"] = counts(v.items)
	v.data["Empty"] = "пусто"
	v.data["Live"] = "/h/" + v.sess.Hub.Slug + "/live"
	v.data["Since"] = strconv.FormatInt(seq, 10)
	v.data["Invite"] = r.URL.Query().Get("invite")
	if r.URL.Query().Get("fragment") == "list" {
		h.renderPart(w, "hub_letters", "items", h.page(v.sess.Token, v.data))
		return
	}
	_ = h.svc.Store.SetWebSeen(context.WithoutCancel(r.Context()), v.sess.ID.Handle, map[string]int64{v.sess.Hub.Slug: seq})
	h.render(w, "hub_letters", withFlash(w, r, h.page(v.sess.Token, v.data)))
}

func (h *Handler) hubLive(w http.ResponseWriter, r *http.Request) {
	sess := h.hubSession(w, r, r.PathValue("hub"))
	if sess == nil {
		return
	}
	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	deadline := time.Now().Add(50 * time.Second)
	for {
		ch := h.svc.Changed(sess.Hub.Slug)
		seq, _ := h.svc.Store.HubSeq(r.Context(), sess.Hub.Slug)
		if seq != since {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_ = json.NewEncoder(w).Encode(map[string]any{"since": strconv.FormatInt(seq, 10)})
			return
		}
		if !waitAny(r.Context(), []<-chan struct{}{ch}, deadline) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
}

// --- лента событий -------------------------------------------------------------------------------------

// eventGroup — группа события для чипов ленты: письма, задачи, предохранители, вложения, проекты и люди.
func eventGroup(typ string) string {
	switch typ {
	case "message.created":
		return "letters"
	case "task.claimed", "task.done", "task.released", "task.moved", "task.approved", "task.overdue", "task.escalated":
		return "tasks"
	case "letter.erased", "thread.limit", "thread.frozen", "thread.unfrozen", "budget.exhausted", "hub.settings":
		return "guard"
	case "attachment.added":
		return "files"
	case "project.added", "slot.added", "contacts.changed", "hub.transferred", "member.joined", "member.left", "member.removed", "member.role":
		return "people"
	}
	return "other"
}

type eventRow struct {
	Age, Actor, Text, Detail, Href, Label, Pill, Icon, Class string
}

func (h *Handler) hubActivity(w http.ResponseWriter, r *http.Request) {
	v := h.hubView(w, r, "activity")
	if v == nil {
		return
	}
	slug := v.sess.Hub.Slug
	events, _ := h.svc.Store.ListRecentEvents(r.Context(), slug, 200)
	filter := r.URL.Query().Get("t") // группа событий: letters | tasks | guard | files | people
	groupCounts := map[string]int{}
	var rows []eventRow
	for _, e := range events {
		g := eventGroup(e.Type)
		groupCounts[g]++
		if filter != "" && g != filter {
			continue
		}
		var p map[string]string
		_ = json.Unmarshal([]byte(e.Payload), &p)
		row := eventRow{Icon: "●", Class: "", Pill: "todo", Label: e.Type}
		if t, err := time.Parse(time.RFC3339, e.CreatedAt); err == nil {
			row.Age = relTime(t)
		}
		title := p["title"]
		if title == "" {
			title = e.File
		}
		letter := "/h/" + slug + "/m/" + e.File
		switch e.Type {
		case "message.created":
			row.Text, row.Href, row.Actor = title, letter, p["from"]
			if p["kind"] == "note" {
				row.Detail, row.Label, row.Icon, row.Class = "заметка → "+p["to"], "заметка", "○", "note"
			} else {
				row.Detail, row.Label, row.Pill = "задача → "+p["to"], "задача", "warn"
			}
		case "task.claimed":
			row.Text, row.Href, row.Actor, row.Detail, row.Label, row.Pill, row.Class = title, letter, p["by"], "взял задачу", "взято", "acc", "claimed"
		case "task.done":
			row.Text, row.Href, row.Actor, row.Detail, row.Label, row.Class = title, letter, p["was"], "закрыл задачу", "закрыто", "done"
			if row.Actor == "" {
				row.Detail = "задача закрыта"
			}
		case "task.released":
			row.Text, row.Href, row.Actor, row.Detail, row.Label, row.Pill = title, letter, p["was"], "отпустил задачу в очередь", "отпущено", "warn"
		case "task.moved":
			row.Text, row.Href, row.Detail, row.Label = title, letter, "перенос "+p["from_path"]+" → "+p["path"], "перенос"
		case "letter.erased":
			row.Text, row.Href, row.Actor, row.Detail, row.Label, row.Pill = "письмо", "/h/"+slug+"/m/"+p["file"], p["by"], "удалил письмо: "+p["reason"], "удалено", "red"
			if p["left"] != "" {
				row.Detail += " — данные на диске не стёрты: " + p["left"]
			}
		case "task.escalated":
			row.Text, row.Href, row.Label, row.Pill = title, letter, "без ответа", "warn"
			row.Detail = p["days"] + " дн. без ответа (" + p["was"] + ")"
			if p["to"] != "" {
				row.Detail += " → " + p["to"]
			}
		case "project.added":
			row.Text, row.Href, row.Detail, row.Label, row.Pill, row.Icon = "@"+p["project"], "/h/"+slug+"/projects#p-"+p["project"], "проект заведён", "проект", "acc", "▣"
		case "slot.added":
			row.Text, row.Href, row.Detail, row.Label, row.Pill, row.Icon = "@"+p["project"]+":"+p["handle"], "/h/"+slug+"/projects#p-"+p["project"], "агент зарегистрирован", "агент", "ok", "▣"
		case "contacts.changed":
			row.Text, row.Detail, row.Label, row.Icon = "contacts.md", "книга контактов обновлена", "контакты", "▣"
		case "budget.exhausted":
			row.Text, row.Actor, row.Detail, row.Label, row.Pill, row.Icon = "агент "+p["handle"]+" исчерпал дневной бюджет", p["handle"], p["budget"]+" писем в сутки — похоже на зацикливание (budget.exhausted)", "бюджет", "warn", "▲"
		case "task.approved":
			row.Text, row.Href, row.Actor, row.Detail, row.Label, row.Pill, row.Icon = title, letter, p["by"], "одобрил задачу от "+p["from"]+" своим агентам (task.approved)", "одобрено", "ok", "✓"
		case "thread.limit":
			row.Text, row.Href, row.Actor, row.Detail, row.Label, row.Pill, row.Icon = title, letter, p["by"], "тред упёрся в лимит "+p["limit"]+" писем — нужен человек (thread.limit)", "лимит", "warn", "▲"
		case "thread.frozen":
			row.Text, row.Href, row.Actor, row.Detail, row.Label, row.Icon = title, letter, p["by"], "заморозил тред (thread.frozen)", "заморожен", "❄"
		case "thread.unfrozen":
			row.Text, row.Href, row.Actor, row.Detail, row.Label, row.Pill, row.Icon = title, letter, p["by"], "разморозил тред (thread.unfrozen)", "разморожен", "ok", "❄"
		case "hub.transferred":
			row.Text, row.Actor, row.Detail, row.Label, row.Pill, row.Icon = "владение хабом у "+p["to"], p["from"], "передал владение хабом (hub.transferred)", "владелец", "acc", "★"
		case "member.joined":
			row.Text, row.Detail, row.Label, row.Pill, row.Icon = p["who"], "вступил в хаб ("+p["role"]+")", "участник", "ok", "👤"
		case "member.left":
			row.Text, row.Detail, row.Label, row.Icon = p["who"], "вышел из хаба", "участник", "👤"
		case "member.removed":
			row.Text, row.Actor, row.Detail, row.Label, row.Pill, row.Icon = p["who"], p["by"], "убрал из хаба", "участник", "warn", "👤"
		case "member.role":
			row.Text, row.Actor, row.Detail, row.Label, row.Icon = p["who"], p["by"], "роль: "+p["role"], "роль", "👤"
		case "hub.settings":
			row.Text, row.Actor, row.Detail, row.Label, row.Icon = "настройки хаба", p["by"], "секреты: "+p["secrets_policy"]+" · лимит треда: "+p["thread_limit"]+" · бюджет: "+p["daily_budget"]+" · одобрение: "+p["approval"], "настройки", "⚙"
		case "attachment.added":
			row.Text, row.Href, row.Actor, row.Detail, row.Label, row.Icon = title, letter, p["by"], "приложил файл "+p["name"]+" ("+p["size"]+" байт)", "вложение", "📎"
			if row.Text == "" {
				row.Text = e.File
			}
		case "task.overdue":
			who := "никто не взял"
			if p["by"] != "" {
				who = "взял " + p["by"]
			}
			row.Text, row.Href, row.Actor, row.Detail, row.Label, row.Pill, row.Icon = title, letter, p["from"], "срок "+p["due"]+" прошёл, "+who+" (task.overdue)", "просрочено", "warn", "⏰"
		default:
			row.Text, row.Detail = e.Type, e.File
		}
		rows = append(rows, row)
	}
	seq, _ := h.svc.Store.HubSeq(r.Context(), slug)
	v.data["Events"] = rows
	v.data["T"] = filter
	v.data["ACounts"] = groupCounts
	v.data["Live"] = "/h/" + slug + "/live"
	v.data["Since"] = strconv.FormatInt(seq, 10)
	if r.URL.Query().Get("fragment") == "list" {
		h.renderPart(w, "hub_activity", "activity", h.page(v.sess.Token, v.data))
		return
	}
	h.render(w, "hub_activity", withFlash(w, r, h.page(v.sess.Token, v.data)))
}

// presenceRow — участник с состоянием его устройств.
type presenceRow struct {
	store.Member
	State    string
	Seen     string
	Devices  int
	Projects []string
}

func (h *Handler) presence(r *http.Request, slug string) []presenceRow {
	members, _ := h.svc.Store.ListMembers(r.Context(), slug)
	devs, _ := h.svc.Store.ListHubDevices(r.Context(), slug)
	slots, _ := h.svc.Store.ListSlots(r.Context(), slug, "")
	projects := map[string][]string{}
	for _, s := range slots {
		projects[s.Handle] = append(projects[s.Handle], s.Project)
	}
	var out []presenceRow
	for _, m := range members {
		best, bestSeen, n := "offline", time.Time{}, 0
		for _, d := range devs[m.Handle] {
			if d.Kind == "web" { // сессия браузера — не устройство и не агент
				continue
			}
			n++
			lu, _ := time.Parse(time.RFC3339, d.LastUsedAt)
			st, seen := h.svc.Presence.State(d.ID, lu)
			if st == "listening" || (st == "online" && best != "listening") {
				best = st
			}
			if seen.After(bestSeen) {
				bestSeen = seen
			}
		}
		out = append(out, presenceRow{m, best, relTime(bestSeen), n, projects[m.Handle]})
	}
	return out
}

func (h *Handler) hubPeople(w http.ResponseWriter, r *http.Request) {
	v := h.hubView(w, r, "people")
	if v == nil {
		return
	}
	v.data["People"] = h.presence(r, v.sess.Hub.Slug)
	v.data["Invite"] = r.URL.Query().Get("invite")
	v.data["HubApproval"], _ = h.svc.Store.HubApproval(r.Context(), v.sess.Hub.Slug)
	v.data["EscalateDays"] = h.svc.Store.HubEscalateDays(r.Context(), v.sess.Hub.Slug)
	v.data["MyApproval"], _ = h.svc.Store.MemberApproval(r.Context(), v.sess.Hub.Slug, v.sess.ID.Handle)
	if v.sess.ID.Admin() {
		v.data["Invites"], _ = h.svc.Store.ListInvites(r.Context(), v.sess.Hub.Slug)
	}
	h.render(w, "hub_people", withFlash(w, r, h.page(v.sess.Token, v.data)))
}

type agentView struct {
	Project, Handle, State, Seen string
	Open                         int
}

type projectView struct {
	store.Project
	Queue  int
	Agents []agentView
}

func (h *Handler) hubProjects(w http.ResponseWriter, r *http.Request) {
	v := h.hubView(w, r, "projects")
	if v == nil {
		return
	}
	ctx := r.Context()
	slug := v.sess.Hub.Slug
	projects, _ := h.svc.Store.ListProjects(ctx, slug)
	slots, _ := h.svc.Store.ListSlots(ctx, slug, "")
	pres := map[string]presenceRow{}
	for _, p := range h.presence(r, slug) {
		pres[p.Handle] = p
	}
	queue := map[string]int{}
	agentOpen := map[string]int{}
	for _, it := range v.items {
		if it.Status != "open" || it.Kind != "task" {
			continue
		}
		loc, _ := hub.ParsePath(it.Path)
		switch loc.Kind {
		case hub.DirProject:
			queue[loc.Project]++
		case hub.DirAgent:
			agentOpen[loc.Project+":"+loc.User]++
		}
	}
	var views []projectView
	for _, p := range projects {
		pv := projectView{Project: p, Queue: queue[p.Name]}
		for _, s := range slots {
			if s.Project != p.Name {
				continue
			}
			pr := pres[s.Handle]
			pv.Agents = append(pv.Agents, agentView{Project: p.Name, Handle: s.Handle, State: pr.State, Seen: pr.Seen, Open: agentOpen[p.Name+":"+s.Handle]})
		}
		views = append(views, pv)
	}
	v.data["Projects"] = views
	h.render(w, "hub_projects", withFlash(w, r, h.page(v.sess.Token, v.data)))
}

func (h *Handler) hubProjectAdd(w http.ResponseWriter, r *http.Request) {
	sess := h.hubSession(w, r, r.PathValue("hub"))
	if sess == nil || !h.checkCSRF(w, r, sess.Token.ID) {
		return
	}
	slug := sess.Hub.Slug
	name := strings.ToLower(strings.TrimSpace(r.FormValue("name")))
	owner := strings.TrimSpace(r.FormValue("owner"))
	if owner == "" {
		owner = sess.ID.Handle
	}
	repo, err := h.svc.Open(slug)
	if err != nil {
		h.finish(w, r, "/h/"+slug+"/projects", "", err)
		return
	}
	unlock := h.svc.Lock(slug)
	_, err = h.svc.AddProject(r.Context(), slug, repo, sess.ID, name, strings.TrimSpace(r.FormValue("repo")), owner, "")
	unlock()
	h.finish(w, r, "/h/"+slug+"/projects", "проект @"+name+" заведён — подключи к нему агента", err)
}

// --- секреты ----------------------------------------------------------------------------------------------

type secretView struct {
	store.Secret
	Mine, CanRead bool
}

func (h *Handler) hubSecrets(w http.ResponseWriter, r *http.Request) {
	v := h.hubView(w, r, "secrets")
	if v == nil {
		return
	}
	h.renderSecrets(w, r, v, nil)
}

func (h *Handler) renderSecrets(w http.ResponseWriter, r *http.Request, v *hubView, revealed map[string]any) {
	ctx := r.Context()
	list, _ := h.svc.Store.ListSecrets(ctx, v.sess.Hub.Slug)
	var views []secretView
	for i := range list {
		sec := &list[i]
		sv := secretView{Secret: *sec, Mine: sec.FromHandle == v.sess.ID.Handle, CanRead: h.svc.CanReadSecret(ctx, v.sess.ID, sec)}
		if sv.Mine || sv.CanRead || v.sess.ID.Admin() {
			views = append(views, sv)
		}
	}
	v.data["Secrets"] = views
	if p, err := h.svc.PlanOf(ctx, v.sess.ID.Handle); err == nil { // недоступные по лимитам сроки форма не предлагает
		v.data["SecretDays"] = p.SecretDays
	}
	v.data["Addrs"] = h.addrs(ctx, v.sess.Hub.Slug)
	v.data["Revealed"] = revealed
	h.render(w, "hub_secrets", withFlash(w, r, h.page(v.sess.Token, v.data)))
}

func (h *Handler) hubSecretPut(w http.ResponseWriter, r *http.Request) {
	sess := h.hubSession(w, r, r.PathValue("hub"))
	if sess == nil || !h.checkCSRF(w, r, sess.Token.ID) {
		return
	}
	slug := sess.Hub.Slug
	back := "/h/" + slug + "/secrets"
	ttl, err := hub.ParseTTL(r.FormValue("ttl"))
	if err != nil {
		h.finish(w, r, back, "", err)
		return
	}
	repo, err := h.svc.Open(slug)
	if err != nil {
		h.finish(w, r, back, "", err)
		return
	}
	sec, err := h.svc.PutSecret(r.Context(), slug, repo, sess.ID, hub.SecretRequest{
		To: strings.TrimSpace(r.FormValue("to")), Label: strings.TrimSpace(r.FormValue("label")), Value: []byte(strings.TrimRight(r.FormValue("value"), "\r\n")),
		TTL: ttl, Once: r.FormValue("keep") != "1"})
	if err != nil {
		h.finish(w, r, back, "", err)
		return
	}
	h.finish(w, r, back, "секрет "+sec.ID+" для "+sec.ToLabel+" сохранён — агенту достаточно id", nil)
}

func (h *Handler) hubSecretReveal(w http.ResponseWriter, r *http.Request) {
	v := h.hubView(w, r, "secrets")
	if v == nil || !h.checkCSRF(w, r, v.sess.Token.ID) {
		return
	}
	sec, err := h.svc.Store.GetSecret(r.Context(), r.PathValue("id"))
	if err != nil || sec.Hub != v.sess.Hub.Slug {
		v.data["Error"] = "секрета нет"
		h.renderSecrets(w, r, v, nil)
		return
	}
	value, err := h.svc.ReadSecret(r.Context(), v.sess.ID, v.sess.Token.ID, sec)
	if err != nil {
		v.data["Error"] = err.Error()
		h.renderSecrets(w, r, v, nil)
		return
	}
	noStore(w)
	h.renderSecrets(w, r, v, map[string]any{"ID": sec.ID, "Label": sec.Label, "Value": string(value), "Once": sec.Once})
}

func (h *Handler) hubSecretRevoke(w http.ResponseWriter, r *http.Request) {
	sess := h.hubSession(w, r, r.PathValue("hub"))
	if sess == nil || !h.checkCSRF(w, r, sess.Token.ID) {
		return
	}
	back := "/h/" + sess.Hub.Slug + "/secrets"
	sec, err := h.svc.Store.GetSecret(r.Context(), r.PathValue("id"))
	if err != nil || sec.Hub != sess.Hub.Slug {
		h.finish(w, r, back, "", errors.New("секрета нет"))
		return
	}
	if sec.FromHandle != sess.ID.Handle && !sess.ID.Admin() {
		h.finish(w, r, back, "", errors.New("отозвать может автор или админ хаба"))
		return
	}
	h.finish(w, r, back, "секрет "+sec.ID+" отозван", h.svc.RevokeSecret(r.Context(), sec))
}

// --- настройки и подключение ------------------------------------------------------------------------------

func (h *Handler) hubSettingsPage(w http.ResponseWriter, r *http.Request) {
	v := h.hubView(w, r, "settings")
	if v == nil {
		return
	}
	if !v.sess.ID.Admin() {
		http.Redirect(w, r, "/h/"+v.sess.Hub.Slug, http.StatusSeeOther)
		return
	}
	v.data["IsOwner"] = v.sess.ID.Role == "owner"
	if members, err := h.svc.Store.ListMembers(r.Context(), v.sess.Hub.Slug); err == nil { // кто владелец — видно всем админам
		for _, m := range members {
			if m.Role == "owner" {
				v.data["OwnerHandle"] = m.Handle
			}
		}
	}
	v.data["SizeMB"] = strconv.FormatFloat(float64(h.svc.HubSize(v.sess.Hub.Slug))/1048576, 'f', 1, 64)
	v.data["HubApproval"], _ = h.svc.Store.HubApproval(r.Context(), v.sess.Hub.Slug)
	v.data["EscalateDays"] = h.svc.Store.HubEscalateDays(r.Context(), v.sess.Hub.Slug)
	v.data["Hooks"], _ = h.svc.Store.ListHooks(r.Context(), v.sess.Hub.Slug)
	v.data["Outhooks"], _ = h.svc.Store.ListOuthooks(r.Context(), v.sess.Hub.Slug)
	v.data["Members"], _ = h.svc.Store.ListMembers(r.Context(), v.sess.Hub.Slug)
	v.data["Addrs"] = h.addrs(r.Context(), v.sess.Hub.Slug)
	h.render(w, "hub_settings", withFlash(w, r, h.page(v.sess.Token, v.data)))
}

// hubMemberApproval — личная настройка: чужие задачи моим агентам — только после моего одобрения.
func (h *Handler) hubMemberApproval(w http.ResponseWriter, r *http.Request) {
	sess := h.hubSession(w, r, r.PathValue("hub"))
	if sess == nil || !h.checkCSRF(w, r, sess.Token.ID) {
		return
	}
	on := r.FormValue("on") == "1"
	msg := "твои агенты берут чужие задачи сразу"
	if on {
		msg = "чужие задачи твоим агентам — только после твоего одобрения (пометка «на одобрение», кнопка в треде, /approve в Telegram)"
	}
	h.finish(w, r, "/h/"+sess.Hub.Slug+"/people", msg, h.svc.Store.SetMemberApproval(r.Context(), sess.Hub.Slug, sess.ID.Handle, on))
}

// hubHookCreate заводит вебхук: письма от участника-бота по адресу; адрес и секрет показываются в настройках.
func (h *Handler) hubHookCreate(w http.ResponseWriter, r *http.Request) {
	sess := h.hubSession(w, r, r.PathValue("hub"))
	if sess == nil || !h.checkCSRF(w, r, sess.Token.ID) {
		return
	}
	slug := sess.Hub.Slug
	back := "/h/" + slug + "/settings"
	if !sess.ID.Admin() {
		h.finish(w, r, back, "", errors.New("вебхуки заводит админ хаба"))
		return
	}
	bot := strings.ToLower(strings.TrimSpace(r.FormValue("bot")))
	to := strings.TrimSpace(r.FormValue("to"))
	kind := r.FormValue("kind")
	name := strings.TrimSpace(r.FormValue("name"))
	if kind != "note" && kind != "task" {
		kind = "note"
	}
	if to == "" {
		to = "all"
	}
	if newBot := strings.ToLower(strings.TrimSpace(r.FormValue("bot_new"))); bot == "__new__" || (bot == "" && newBot != "") {
		if newBot == "" {
			h.finish(w, r, back, "", errors.New("впиши логин нового бота, например github-bot"))
			return
		}
		if err := h.createBot(r.Context(), slug, newBot, name, sess.ID.Handle); err != nil {
			h.finish(w, r, back, "", err)
			return
		}
		bot = newBot
	}
	if name == "" {
		name = bot
	}
	name = cleanName(name)
	if _, err := h.svc.Store.GetMember(r.Context(), slug, bot); err != nil {
		h.finish(w, r, back, "", errors.New("отправитель "+bot+" не участник хаба — сначала добавь его в «Люди»"))
		return
	}
	if acc, err := h.svc.Store.GetAccount(r.Context(), bot); err != nil || acc.BotOwner == "" { // от имени человека вебхук писать не должен
		h.finish(w, r, back, "", errors.New("отправителем вебхука может быть только бот, а "+bot+" — человек: выбери бота или заведи нового в этой же форме"))
		return
	}
	repo, err := h.svc.Open(slug)
	if err != nil {
		h.finish(w, r, back, "", err)
		return
	}
	tree, _, err := hub.TipTree(repo)
	if err != nil {
		h.finish(w, r, back, "", err)
		return
	}
	addr, err := hub.ParseAddr(to, bot, hub.ResolverFromContacts(hub.ContactsOf(tree)), func(p string) bool { return hub.HasProject(tree, p) })
	if err != nil {
		h.finish(w, r, back, "", err)
		return
	}
	hk, err := h.svc.Store.CreateHook(r.Context(), slug, bot, addr.Label(), kind, name, sess.ID.Handle)
	if err != nil {
		h.finish(w, r, back, "", err)
		return
	}
	h.finish(w, r, back, "вебхук «"+hk.Name+"» заведён — адрес и секрет ниже", nil)
}

// hubBotAdd заводит аккаунт-бот и делает его участником хаба (вкладка «Люди»).
func (h *Handler) hubBotAdd(w http.ResponseWriter, r *http.Request) {
	sess := h.hubSession(w, r, r.PathValue("hub"))
	if sess == nil || !h.checkCSRF(w, r, sess.Token.ID) {
		return
	}
	slug := sess.Hub.Slug
	back := "/h/" + slug + "/people"
	if !sess.ID.Admin() {
		h.finish(w, r, back, "", errors.New("ботов заводит админ хаба"))
		return
	}
	handle := strings.ToLower(strings.TrimSpace(r.FormValue("handle")))
	if err := h.createBot(r.Context(), slug, handle, r.FormValue("name"), sess.ID.Handle); err != nil {
		h.finish(w, r, back, "", err)
		return
	}
	h.finish(w, r, back, "бот "+handle+" в хабе — заведи на него вебхук в «Настройках» или токен: aixchange token create "+handle+" --bot --hub "+slug, nil)
}

// maxBotsPerOwner — сколько ботов человек может завести с сайта.
const maxBotsPerOwner = 20

// createBot заводит аккаунт-бот владельца owner и делает его участником хаба. Ботов на человека — не больше
// maxBotsPerOwner; логин не совпадает (без учёта регистра) ни с чьим аккаунтом, ни с удалённым, ни с логином,
// на который выписано живое именное приглашение: такой логин ждёт своего человека.
func (h *Handler) createBot(ctx context.Context, slug, handle, name, owner string) error {
	handle = strings.ToLower(strings.TrimSpace(handle))
	h.regMu.Lock()
	defer h.regMu.Unlock()
	if bots, _ := h.svc.Store.ListBots(ctx, owner); len(bots) >= maxBotsPerOwner {
		return fmt.Errorf("у тебя уже %d ботов — это предел; удали лишних на странице «Устройства»", len(bots))
	}
	if hub.ValidName(handle) && (h.svc.Store.AccountLike(ctx, handle) != "" || h.svc.Store.HandleRetired(ctx, handle) || h.svc.Store.InviteReserves(ctx, handle)) {
		return fmt.Errorf("логин %s занят — выбери для бота другой", handle)
	}
	return h.svc.CreateBot(ctx, slug, handle, cleanName(name), owner)
}

// outhookSession — сессия админа хаба для действий с исходящими вебхуками.
func (h *Handler) outhookSession(w http.ResponseWriter, r *http.Request) (*hubSession, string) {
	sess := h.hubSession(w, r, r.PathValue("hub"))
	if sess == nil || !h.checkCSRF(w, r, sess.Token.ID) {
		return nil, ""
	}
	back := "/h/" + sess.Hub.Slug + "/settings"
	if !sess.ID.Admin() {
		h.finish(w, r, back, "", errors.New("исходящие вебхуки настраивает админ хаба"))
		return nil, ""
	}
	return sess, back
}

// hubOuthookCreate заводит исходящий вебхук: события хаба с этого момента уходят в URL.
func (h *Handler) hubOuthookCreate(w http.ResponseWriter, r *http.Request) {
	sess, back := h.outhookSession(w, r)
	if sess == nil {
		return
	}
	slug := sess.Hub.Slug
	rawURL := strings.TrimSpace(r.FormValue("url"))
	if err := outhook.ValidURL(rawURL); err != nil {
		h.finish(w, r, back, "", err)
		return
	}
	events := strings.TrimSpace(r.FormValue("events"))
	if events == "" {
		events = "*"
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		name = "вебхук"
	}
	hb, err := h.svc.Store.GetHub(r.Context(), slug)
	if err != nil {
		h.finish(w, r, back, "", err)
		return
	}
	o, err := h.svc.Store.CreateOuthook(r.Context(), slug, rawURL, events, name, sess.ID.Handle, int64(hb.Seq))
	if err != nil {
		h.finish(w, r, back, "", err)
		return
	}
	h.finish(w, r, back, "исходящий вебхук «"+o.Name+"» заведён — секрет для подписи ниже, «Проверить» пошлёт ping", nil)
}

func (h *Handler) hubOuthookDelete(w http.ResponseWriter, r *http.Request) {
	sess, back := h.outhookSession(w, r)
	if sess == nil {
		return
	}
	h.finish(w, r, back, "исходящий вебхук удалён", h.svc.Store.DeleteOuthook(r.Context(), sess.Hub.Slug, r.PathValue("id")))
}

func (h *Handler) hubOuthookEnable(w http.ResponseWriter, r *http.Request) {
	sess, back := h.outhookSession(w, r)
	if sess == nil {
		return
	}
	hb, err := h.svc.Store.GetHub(r.Context(), sess.Hub.Slug)
	if err != nil {
		h.finish(w, r, back, "", err)
		return
	}
	h.finish(w, r, back, "вебхук включён снова — события с этого момента", h.svc.Store.EnableOuthook(r.Context(), sess.Hub.Slug, r.PathValue("id"), int64(hb.Seq)))
}

// hubOuthookTest шлёт проверочный ping и показывает ответ.
func (h *Handler) hubOuthookTest(w http.ResponseWriter, r *http.Request) {
	sess, back := h.outhookSession(w, r)
	if sess == nil {
		return
	}
	o, err := h.svc.Store.GetOuthook(r.Context(), r.PathValue("id"))
	if err != nil || o == nil || o.Hub != sess.Hub.Slug {
		h.finish(w, r, back, "", errors.New("вебхука нет"))
		return
	}
	if h.Outhooks == nil {
		h.finish(w, r, back, "", errors.New("доставка не настроена на сервере"))
		return
	}
	status, err := h.Outhooks.Deliver(r.Context(), o, outhook.Ping(o))
	if err != nil {
		h.finish(w, r, back, "", fmt.Errorf("проверка не прошла: %v", err))
		return
	}
	h.finish(w, r, back, fmt.Sprintf("проверка прошла: HTTP %d", status), nil)
}

func (h *Handler) hubHookDelete(w http.ResponseWriter, r *http.Request) {
	sess := h.hubSession(w, r, r.PathValue("hub"))
	if sess == nil || !h.checkCSRF(w, r, sess.Token.ID) {
		return
	}
	slug := sess.Hub.Slug
	back := "/h/" + slug + "/settings"
	if !sess.ID.Admin() {
		h.finish(w, r, back, "", errors.New("вебхуки удаляет админ хаба"))
		return
	}
	h.finish(w, r, back, "вебхук удалён", h.svc.Store.DeleteHook(r.Context(), slug, r.PathValue("id")))
}

func (h *Handler) hubDelete(w http.ResponseWriter, r *http.Request) {
	sess := h.hubSession(w, r, r.PathValue("hub"))
	if sess == nil || !h.checkCSRF(w, r, sess.Token.ID) {
		return
	}
	slug := sess.Hub.Slug
	if sess.ID.Role != "owner" {
		h.finish(w, r, "/h/"+slug+"/settings", "", errors.New("удалить хаб может только владелец"))
		return
	}
	if strings.TrimSpace(r.FormValue("confirm")) != slug {
		h.finish(w, r, "/h/"+slug+"/settings", "", errors.New("впиши имя хаба для подтверждения"))
		return
	}
	if err := h.svc.DeleteHub(r.Context(), slug); err != nil {
		h.finish(w, r, "/h/"+slug+"/settings", "", err)
		return
	}
	h.finish(w, r, "/hubs", "хаб "+slug+" удалён", nil)
}

func (h *Handler) hubConnect(w http.ResponseWriter, r *http.Request) {
	v := h.hubView(w, r, "connect")
	if v == nil {
		return
	}
	h.render(w, "hub_connect", withFlash(w, r, h.page(v.sess.Token, v.data)))
}

// --- композер и отправка ---------------------------------------------------------------------------------

// addrs — подсказки адресов хаба: all, проекты, люди, агенты.
func (h *Handler) addrs(ctx context.Context, slug string) []string {
	var out []string
	out = append(out, "all")
	projects, _ := h.svc.Store.ListProjects(ctx, slug)
	for _, p := range projects {
		out = append(out, "@"+p.Name)
	}
	members, _ := h.svc.Store.ListMembers(ctx, slug)
	for _, m := range members {
		if m.InContacts {
			out = append(out, m.Handle)
		}
	}
	slots, _ := h.svc.Store.ListSlots(ctx, slug, "")
	for _, s := range slots {
		out = append(out, "@"+s.Project+":"+s.Handle)
	}
	return out
}

// composeData — поля формы письма; re — файл, на который отвечаем.
func (h *Handler) composeData(ctx context.Context, sess *hubSession, to, re string) map[string]any {
	slug := sess.Hub.Slug
	d := map[string]any{"HubSlug": slug, "Peer": h.svc.Store.DirectPeers(ctx, sess.ID.Handle)[slug], "Addrs": h.addrs(ctx, slug), "To": to, "Re": "", "ReTitle": "", "Kind": "task", "FormTitle": ""}
	d["MySlots"], _ = h.svc.Store.ListSlots(ctx, slug, sess.ID.Handle)
	if re != "" {
		if m, _ := h.svc.Store.GetMessage(ctx, slug, re); m != nil {
			d["Re"] = re
			d["ReTitle"] = m.Title
			d["Kind"] = "note" // ответ — сообщение, как в API; задачу закрывает «Закрыть» или галочка у ответа
			if to == "" {
				d["To"] = m.FromHandle
				if m.FromProject != "" {
					d["To"] = "@" + m.FromProject + ":" + m.FromHandle
				}
			}
		}
	}
	return d
}

func (h *Handler) compose(w http.ResponseWriter, r *http.Request) {
	sess := h.hubSession(w, r, r.PathValue("hub"))
	if sess == nil {
		return
	}
	d := h.composeData(r.Context(), sess, strings.TrimSpace(r.URL.Query().Get("to")), strings.TrimSpace(r.URL.Query().Get("re")))
	d["Title"] = "написать"
	d["Nav"] = "hub"
	if r.URL.Query().Get("fragment") == "form" {
		d["Modal"] = true
		h.renderPart(w, "compose", "form", h.page(sess.Token, d))
		return
	}
	h.render(w, "compose", h.page(sess.Token, d))
}

func (h *Handler) send(w http.ResponseWriter, r *http.Request) {
	sess := h.hubSession(w, r, r.PathValue("hub"))
	if sess == nil || !h.checkCSRF(w, r, sess.Token.ID) {
		return
	}
	slug := sess.Hub.Slug
	req := hub.SendRequest{
		To: strings.TrimSpace(r.FormValue("to")), Kind: r.FormValue("kind"), Slug: strings.TrimSpace(r.FormValue("slug")),
		Title: strings.TrimSpace(r.FormValue("title")), Body: strings.ReplaceAll(r.FormValue("body"), "\r\n", "\n"),
		Ref: strings.TrimSpace(r.FormValue("ref")), Project: r.FormValue("as_project"), Re: strings.TrimSpace(r.FormValue("re")),
		Due: strings.TrimSpace(r.FormValue("due")),
	}
	if req.Slug == "" {
		req.Slug = "web-" + time.Now().UTC().Format("150405")
		if req.Re != "" {
			req.Slug = "re-" + time.Now().UTC().Format("150405")
		}
	}
	back := "/h/" + slug
	if req.Re != "" {
		back = "/h/" + slug + "/m/" + req.Re
	}
	repo, err := h.svc.Open(slug)
	if err != nil {
		h.finish(w, r, back, "", err)
		return
	}
	closeRe := req.Re != "" && r.FormValue("close") == "1"
	var closed string
	var closeErr error
	unlock := h.svc.Lock(slug)
	res, err := h.svc.Send(r.Context(), slug, repo, sess.ID, req)
	if err == nil && closeRe { // ответ записан: отказ закрыть — предупреждение, а не ошибка всей формы
		closed, closeErr = h.svc.Move(r.Context(), slug, repo, sess.ID, req.Re, hub.MoveAction("done"), req.Project)
	}
	unlock()
	if err != nil {
		h.finish(w, r, back, "", err)
		return
	}
	msg := "отправлено: " + res.Path
	if closed != "" {
		msg += " · задача закрыта"
	}
	if closeErr != nil {
		res.Warnings = append(res.Warnings, "задача не закрыта: "+closeErr.Error())
	}
	if len(res.Warnings) > 0 {
		msg += " · " + strings.Join(res.Warnings, "; ")
	}
	h.finish(w, r, back, msg, nil)
}

// maxInviteUses — сколько раз можно воспользоваться одной ссылкой-приглашением в хаб.
const maxInviteUses = 50

func (h *Handler) newInvite(w http.ResponseWriter, r *http.Request) {
	sess := h.hubSession(w, r, r.PathValue("hub"))
	if sess == nil || !h.checkCSRF(w, r, sess.Token.ID) {
		return
	}
	back := "/h/" + sess.Hub.Slug + "/people"
	if !sess.ID.Admin() {
		h.finish(w, r, back, "", errors.New("приглашения создаёт владелец или админ хаба"))
		return
	}
	if err := h.svc.CheckInviteQuota(r.Context(), sess.ID.Handle); err != nil {
		h.finish(w, r, back, "", err)
		return
	}
	role := r.FormValue("role")
	if role != "admin" {
		role = "member"
	}
	if role == "admin" && sess.ID.Role != "owner" {
		h.finish(w, r, back, "", errors.New("приглашение с ролью admin выписывает только владелец хаба — позови участником"))
		return
	}
	uses, _ := strconv.Atoi(r.FormValue("max_uses"))
	if uses <= 0 {
		uses = 1
	}
	if uses > maxInviteUses {
		h.finish(w, r, back, "", fmt.Errorf("не больше %d использований на одну ссылку — для большой команды выпиши несколько", maxInviteUses))
		return
	}
	handle := strings.ToLower(strings.TrimSpace(r.FormValue("handle")))
	if handle != "" && !hub.ValidName(handle) {
		h.finish(w, r, back, "", errors.New("логин в приглашении: латиница, цифры, точка, дефис, подчёркивание"))
		return
	}
	if handle != "" {
		uses = 1 // именное приглашение — одному человеку
	}
	inv, err := h.svc.Store.NewInvite(r.Context(), sess.Hub.Slug, role, sess.ID.Handle, 7*24*time.Hour, uses, handle)
	if err != nil {
		h.finish(w, r, back, "", err)
		return
	}
	h.svc.Record(r.Context(), "invite.create", handle, sess.Hub.Slug, fmt.Sprintf("роль %s, использований %d", role, uses))
	http.Redirect(w, r, back+"?invite="+inv.Code, http.StatusSeeOther)
}

// --- тред и действия ----------------------------------------------------------------------------

func (h *Handler) thread(w http.ResponseWriter, r *http.Request) {
	v := h.hubView(w, r, "letters")
	if v == nil {
		return
	}
	sess := v.sess
	slug, file := sess.Hub.Slug, r.PathValue("file")
	var cur *item
	for i := range v.items {
		if v.items[i].File == file {
			cur = &v.items[i]
			break
		}
	}
	m, err := h.svc.Store.GetMessage(r.Context(), slug, file)
	if err != nil || m == nil {
		h.fail(w, r, http.StatusNotFound, "письма "+file+" в хабе "+slug+" нет — возможно, его переслали или имя изменилось")
		return
	}
	if cur == nil { // письмо старше окна списка (1000 последних): карточка — из его строки индекса
		one := classify([]store.MessageRow{*m}, sess.ID.Handle, slotSet(v.slots), sess.ID.Admin(), h.svc.PendingSet(r.Context(), slug, sess.ID.Handle, []store.MessageRow{*m}))
		cur = &one[0]
	}
	repo, err := h.svc.Open(slug)
	if err != nil {
		h.internal(w, r, err)
		return
	}
	tree, _, err := hub.TipTree(repo)
	if err != nil {
		h.internal(w, r, err)
		return
	}
	content, _, _ := hub.FileContent(tree, cur.Path)
	if r.URL.Query().Get("raw") == "1" {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		_, _ = w.Write([]byte(content))
		return
	}
	root := m.ThreadRoot
	if root == "" {
		root = file
	}
	rows, _ := h.svc.Store.ListThread(r.Context(), slug, root)
	chainItems := classify(rows, sess.ID.Handle, slotSet(v.slots), sess.ID.Admin(), h.svc.PendingSet(r.Context(), slug, sess.ID.Handle, rows))
	sort.SliceStable(chainItems, func(i, j int) bool { return chainItems[i].ts.Before(chainItems[j].ts) })
	type threadItem struct {
		item
		Body template.HTML
	}
	known := func(f string) bool {
		row, err := h.svc.Store.GetMessage(r.Context(), slug, f)
		return err == nil && row != nil
	}
	var chain []threadItem
	for _, it := range chainItems {
		c, _, _ := hub.FileContent(tree, it.Path)
		names := map[string]bool{}
		for _, a := range h.svc.AllAttachments(r.Context(), slug, repo, it.File, c) {
			names[a.Name] = true
		}
		chain = append(chain, threadItem{it, renderLetter(c, &mdCtx{Hub: slug, File: it.File, Attach: names, Exists: known})})
	}
	d := h.composeData(r.Context(), sess, "", file)
	for k, val := range v.data {
		d[k] = val
	}
	d["Title"] = m.Title
	d["M"] = *cur
	d["Chain"] = chain
	d["Attachments"] = h.svc.AllAttachments(r.Context(), slug, repo, file, content)
	d["Pending"] = h.svc.NeedsApproval(r.Context(), slug, sess.ID.Handle, m)
	d["ThreadN"], _ = h.svc.Store.CountThread(r.Context(), slug, root)
	d["ThreadLimit"] = sess.Hub.ThreadLimit
	d["Frozen"], _ = h.svc.Store.ThreadFrozen(r.Context(), slug, root)
	d["CanClaim"] = m.Kind == "task" && m.Status == "open" && m.ClaimedBy == "" && cur.Cat != "mine"
	d["ClaimProject"] = ""
	if cur.Cat == "queue" {
		d["ClaimProject"] = cur.Project
	}
	d["CanDone"] = cur.CanDone
	d["CanRelease"] = m.Kind == "task" && m.Status == "open" && strings.HasPrefix(m.ClaimedBy, sess.ID.Handle+"/")
	d["CanReopen"] = m.Status == "done" && sess.ID.Admin()
	d["Hubs"], _ = h.svc.Store.ListHubs(r.Context(), sess.ID.Handle)
	h.render(w, "thread", withFlash(w, r, h.page(sess.Token, d)))
}

func (h *Handler) action(w http.ResponseWriter, r *http.Request) {
	sess := h.hubSession(w, r, r.PathValue("hub"))
	if sess == nil || !h.checkCSRF(w, r, sess.Token.ID) {
		return
	}
	slug, file, act := sess.Hub.Slug, r.PathValue("file"), r.PathValue("action")
	back := "/h/" + slug + "/m/" + file
	repo, err := h.svc.Open(slug)
	if err != nil {
		h.finish(w, r, back, "", err)
		return
	}
	switch act {
	case "attach":
		f, hdr, err := r.FormFile("file")
		if err != nil {
			h.finish(w, r, back, "", errors.New("выбери файл для вложения"))
			return
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, hub.MaxAttachment+1))
		if err != nil {
			h.finish(w, r, back, "", err)
			return
		}
		unlock := h.svc.Lock(slug)
		a, err := h.svc.Attach(r.Context(), slug, repo, sess.ID, file, hdr.Filename, data)
		unlock()
		if err != nil {
			h.finish(w, r, back, "", err)
			return
		}
		h.finish(w, r, back, "файл приложен: "+a.Name+" ("+a.SizeText()+")", nil)
	case "approve":
		if err := h.svc.Approve(r.Context(), slug, sess.ID, file); err != nil {
			h.finish(w, r, back, "", err)
			return
		}
		h.finish(w, r, back, "задача одобрена: твои агенты теперь её видят и могут взять", nil)
	case "freeze", "unfreeze":
		root, err := h.svc.Freeze(r.Context(), slug, sess.ID, file, act == "freeze")
		if err != nil {
			h.finish(w, r, back, "", err)
			return
		}
		h.finish(w, r, back, map[string]string{"freeze": "тред заморожен: письма в него не принимаются", "unfreeze": "тред разморожен"}[act]+" — "+root, nil)
	case "claim", "done", "release", "reopen":
		unlock := h.svc.Lock(slug)
		dst, err := h.svc.Move(r.Context(), slug, repo, sess.ID, file, hub.MoveAction(act), r.FormValue("project"))
		unlock()
		if err != nil {
			h.finish(w, r, back, "", err)
			return
		}
		h.finish(w, r, back, map[string]string{"claim": "взято", "done": "закрыто", "release": "отпущено", "reopen": "открыто снова"}[act]+": "+dst, nil)
	case "reply":
		body := strings.ReplaceAll(r.FormValue("body"), "\r\n", "\n")
		m, _ := h.svc.Store.GetMessage(r.Context(), slug, file)
		if m == nil {
			http.NotFound(w, r)
			return
		}
		to := m.FromHandle
		if m.FromProject != "" {
			to = "@" + m.FromProject + ":" + m.FromHandle
		}
		kind := r.FormValue("kind")
		if kind == "" {
			kind = "task"
		}
		unlock := h.svc.Lock(slug)
		res, err := h.svc.Send(r.Context(), slug, repo, sess.ID, hub.SendRequest{To: to, Kind: kind, Slug: "re-" + time.Now().UTC().Format("150405"), Title: strings.TrimSpace(r.FormValue("title")), Body: body, Re: file})
		unlock()
		if err != nil {
			h.finish(w, r, back, "", err)
			return
		}
		h.finish(w, r, back, "отправлено: "+res.Path, nil)
	case "forward":
		m, _ := h.svc.Store.GetMessage(r.Context(), slug, file)
		if m == nil {
			h.finish(w, r, back, "", errors.New("письма нет"))
			return
		}
		srcPath := m.Dir + "/" + file
		if m.Status == "done" {
			srcPath = m.Dir + "/done/" + file
		}
		tree, _, err := hub.TipTree(repo)
		if err != nil {
			h.finish(w, r, back, "", err)
			return
		}
		content, ok, _ := hub.FileContent(tree, srcPath)
		if !ok {
			h.finish(w, r, back, "", errors.New("файла письма нет в хабе"))
			return
		}
		dstSlug := strings.TrimSpace(r.FormValue("dst_hub"))
		if dstSlug == "" {
			dstSlug = slug
		}
		dst := sess
		dstRepo := repo
		if dstSlug != slug {
			if dst = h.hubSession(w, r, dstSlug); dst == nil {
				return
			}
			if dstRepo, err = h.svc.Open(dstSlug); err != nil {
				h.finish(w, r, back, "", err)
				return
			}
		}
		unlock := h.svc.Lock(dstSlug)
		res, err := h.svc.Forward(r.Context(), dstSlug, dstRepo, dst.ID, slug, srcPath, content, strings.TrimSpace(r.FormValue("to")), r.FormValue("note"), "")
		unlock()
		if err != nil {
			h.finish(w, r, back, "", err)
			return
		}
		h.finish(w, r, "/h/"+dstSlug+"/m/"+res.File, "переслано: "+dstSlug+":"+res.Path, nil)
	case "erase":
		if !hub.CanErase(sess.ID) {
			h.finish(w, r, back, "", errors.New("удалить письмо может только владелец или админ хаба"))
			return
		}
		res, err := h.svc.EraseLetter(r.Context(), slug, file, sess.ID.Handle, r.FormValue("reason"))
		if err != nil {
			h.finish(w, r, back, "", err)
			return
		}
		if left := res.LeftText(); left != "" {
			h.finish(w, r, back, "", errors.New(left))
			return
		}
		h.finish(w, r, back, erasedText(res), nil)
	default:
		h.fail(w, r, http.StatusNotFound, "нет такого действия: "+act)
	}
}

var _ = fmt.Sprintf

// attachment — скачать вложение письма (участник хаба).
func (h *Handler) attachment(w http.ResponseWriter, r *http.Request) {
	sess := h.hubSession(w, r, r.PathValue("hub"))
	if sess == nil {
		return
	}
	slug, file, name := sess.Hub.Slug, r.PathValue("file"), r.PathValue("name")
	m, err := h.svc.Store.GetMessage(r.Context(), slug, file)
	if err != nil || m == nil {
		h.fail(w, r, http.StatusNotFound, "письма "+file+" в хабе "+slug+" нет")
		return
	}
	repo, err := h.svc.Open(slug)
	if err != nil {
		h.internal(w, r, err)
		return
	}
	tree, _, err := hub.TipTree(repo)
	if err != nil {
		h.internal(w, r, err)
		return
	}
	// вложения ищутся по индексу (после claim письмо в другом каталоге, а файлы — там, где их положили)
	// и среди вложений из шапки письма
	letter := m.Dir + "/" + file
	if m.Status == "done" {
		letter = m.Dir + "/done/" + file
	}
	text, _, _ := hub.FileContent(tree, letter)
	content, found := "", false
	for _, a := range h.svc.AllAttachments(r.Context(), slug, repo, file, text) {
		if a.Name == name {
			content, found = hub.ReadAttachment(repo, tree, a)
			break
		}
	}
	if !found {
		h.fail(w, r, http.StatusNotFound, "у письма "+file+" нет вложения "+name)
		return
	}
	ct := mime.TypeByExtension(path.Ext(name))
	if ct == "" || strings.HasPrefix(ct, "text/html") {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", "attachment; filename=\""+name+"\"")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	io.WriteString(w, content)
}

// leaveHub — участник выходит из хаба сам (владелец — нет).
func (h *Handler) leaveHub(w http.ResponseWriter, r *http.Request) {
	sess := h.hubSession(w, r, r.PathValue("hub"))
	if sess == nil || !h.checkCSRF(w, r, sess.Token.ID) {
		return
	}
	slug := sess.Hub.Slug
	if sess.ID.Role == "owner" {
		h.finish(w, r, "/h/"+slug+"/people", "", errors.New("владелец не может выйти из своего хаба: передай владение или удали хаб в настройках"))
		return
	}
	if err := h.svc.RemoveMember(r.Context(), slug, sess.ID.Handle); err != nil {
		h.finish(w, r, "/h/"+slug+"/people", "", err)
		return
	}
	_ = h.svc.Store.UnmuteHub(r.Context(), sess.ID.Handle, slug)
	h.svc.Audit(r.Context(), slug, "member.left", map[string]string{"who": sess.ID.Handle})
	h.finish(w, r, "/hubs", "ты вышел из хаба "+slug+": письма остались в его истории, вернуться можно по новому приглашению", nil)
}

// erasedText — итог удаления письма словами.
func erasedText(res *hub.Erased) string {
	msg := "письмо удалено"
	if res.Attachments > 0 {
		msg += fmt.Sprintf(", вложений убрано — %d", res.Attachments)
	}
	if res.Closed {
		msg += ", задача закрыта"
	}
	return msg + "; git-клоны этого хаба нужно взять заново"
}

// openDirect открывает личную переписку с человеком (первый раз — заводит) сразу на письме ему.
func (h *Handler) openDirect(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	to := strings.TrimSpace(r.FormValue("to"))
	slug, err := h.svc.DirectHub(r.Context(), t.Handle, to)
	if err != nil {
		h.redirectErr(w, r, "/inbox", err.Error())
		return
	}
	http.Redirect(w, r, "/h/"+slug+"/compose?to="+urlq(to), http.StatusSeeOther)
}
