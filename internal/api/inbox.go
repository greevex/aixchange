package api

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/store"
)

// Входящие считаются на агента (человек × проект), а не на устройство: что агенту показывали — курсор
// «устройство × хаб × проект»; что агент прочитал — отметки «человек × проект × письмо». У двух проектов
// на одной машине курсоры разные: письмо агенту web не «съедается» хуком сессии api.

type inboxLine struct {
	Hub         string `json:"hub"`
	Addr        string `json:"addr"`
	Kind        string `json:"kind"`
	Path        string `json:"path"`
	File        string `json:"file"`
	From        string `json:"from"`
	Title       string `json:"title"`
	Status      string `json:"status"`
	ClaimedBy   string `json:"claimed_by,omitempty"`
	Date        string `json:"date"`
	ThreadRoot  string `json:"thread_root"`
	Trust       string `json:"trust"`
	SecretFlag  bool   `json:"secret_flag,omitempty"`
	Due         string `json:"due,omitempty"`         // срок задачи
	Overdue     bool   `json:"overdue,omitempty"`     // срок прошёл, задача открыта
	Attachments int    `json:"attachments,omitempty"` // сколько файлов приложено (axc files)
	AgeDays     int    `json:"age_days,omitempty"`    // открытая задача: сколько дней висит
	Unanswered  string `json:"unanswered,omitempty"`  // задача перешла ко мне, потому что этот адрес не ответил
	Seq         int64  `json:"seq"`
}

// staleTaskDays — с какого возраста открытая задача помечается в выводе («висит N дней»), staleHintDays — с
// какого возраста под списком появляется подсказка закрыть или вернуть её.
const (
	staleTaskDays = 7
	staleHintDays = 14
)

// taskAge — сколько полных дней висит открытая задача (0 — не задача, закрыта или дата не разобрана).
func taskAge(row *store.MessageRow, now time.Time) int {
	if row.Kind != "task" || row.Status == "done" {
		return 0
	}
	t, err := time.Parse(time.RFC3339, row.Date)
	if err != nil {
		return 0
	}
	return int(now.Sub(t).Hours() / 24)
}

func (l inboxLine) text() string {
	kind := "заметка"
	if l.Kind == "task" {
		kind = "задача"
	}
	s := fmt.Sprintf("%-8s %-12s %-7s %-44s %-12s %s", l.Hub, l.Addr, kind, l.Path, l.From, l.Title)
	if l.Overdue {
		s += " · ПРОСРОЧЕНО (срок " + l.Due + ")"
	} else if l.Due != "" {
		s += " · срок " + l.Due
	}
	if l.Attachments > 0 {
		s += fmt.Sprintf(" · вложений: %d", l.Attachments)
	}
	if l.Unanswered != "" {
		s += " · " + l.Unanswered + " не ответил — теперь твоя"
	}
	if l.AgeDays >= staleTaskDays {
		s += fmt.Sprintf(" · висит %d %s", l.AgeDays, plural(l.AgeDays, "день", "дня", "дней"))
	}
	return s
}

type inboxResult struct {
	Lines    []inboxLine
	Others   map[string]int    // письма моим агентам в других проектах хаба
	Seq      map[string]int64  // seq хаба на момент сбора
	Agent    map[string]string // агент (проект) запроса в каждом хабе
	Pending  int               // чужие задачи, которые ждут одобрения человека (агенту не показываются)
	Baseline int               // сколько старых заметок помечено прочитанными новому агенту
	NoAgent  string            // репозиторий клиента не заведён проектом ни в одном хабе: его каталог
}

type collectOpts struct {
	fresh   bool  // только то, что этому агенту ещё не показывали (хук, wait)
	all     bool  // вместе с письмами моих агентов в других проектах
	history bool  // вместе с прочитанным и заглушённым
	since   int64 // явная граница seq (параметр since); 0 — курсор агента
}

// collect собирает входящие по хабам для адресов агента.
func (h *Handler) collect(ctx context.Context, t *store.Token, slugs []string, id ident, o collectOpts) (*inboxResult, error) {
	res := &inboxResult{Others: map[string]int{}, Seq: map[string]int64{}, Agent: map[string]string{}}
	me := t.Handle
	agentSeen := false
	for _, slug := range slugs {
		if _, err := h.svc.Store.GetMember(ctx, slug, me); err != nil {
			continue
		}
		projects, _ := h.svc.Store.ListProjects(ctx, slug)
		project, _ := resolveProject(id, projects)
		hasProject := false
		for _, p := range projects {
			if p.Name == project {
				hasProject = true
			}
		}
		if !hasProject {
			project = "" // проекта в хабе нет: читаем как человек (адреса all и свой личный)
		} else {
			agentSeen = true
		}
		res.Agent[slug] = project
		mine := []string{"all", "people/" + me}
		if project != "" {
			mine = append(mine, "projects/"+project, "projects/"+project+"/"+me)
		}
		// «другие проекты» — только те, где у человека есть свой агент, а не все проекты хаба
		var others []string
		slots, _ := h.svc.Store.ListSlots(ctx, slug, me)
		for _, sl := range slots {
			if sl.Project != project {
				others = append(others, "projects/"+sl.Project, "projects/"+sl.Project+"/"+me)
			}
		}
		// Новый агент не получает всю историю хаба непрочитанной: заметки старше суток один раз помечаются
		// прочитанными. Открытые задачи остаются на виду, адрес самого агента не трогается.
		if started, err := h.svc.Store.SlotStarted(ctx, slug, me, project); err == nil && !started {
			base := []string{"all", "people/" + me}
			if project != "" {
				base = append(base, "projects/"+project)
			}
			n, _ := h.svc.Store.MarkSeenOlder(ctx, slug, me, project, base, time.Now().Add(-24*time.Hour))
			res.Baseline += n
		}
		seen, err := h.svc.Store.SeenSet(ctx, slug, me, project)
		if err != nil {
			return nil, err
		}
		muted, err := h.svc.Store.MuteSet(ctx, slug, me, project)
		if err != nil {
			return nil, err
		}
		seq, _ := h.svc.Store.HubSeq(ctx, slug)
		res.Seq[slug] = seq
		var since int64
		if o.fresh {
			if since = o.since; since == 0 {
				since, _ = h.svc.Store.SlotCursor(ctx, t.ID, slug, project)
			}
		} else if o.since > 0 {
			since = o.since
		}
		approval := (t.Kind == "device" || t.Kind == "bot") && h.svc.ApprovalOn(ctx, slug, me)
		self := me + "/" + project
		hidden := func(row *store.MessageRow) bool {
			if approval && h.svc.NeedsApproval(ctx, slug, me, row) {
				res.Pending++
				return true
			}
			if !o.history && muted[row.File] {
				return true
			}
			return row.Kind == "note" && !o.history && seen[row.Dir+"/"+row.File]
		}
		escalated, _ := h.svc.Store.EscalatedTo(ctx, slug, me)
		rows, err := h.svc.Store.ListInbox(ctx, slug, mine, since)
		if err != nil {
			return nil, err
		}
		for i := range rows {
			row := &rows[i]
			if hidden(row) {
				continue
			}
			if o.fresh {
				// своё письмо и взятая этим агентом задача его не будят
				if row.FromHandle == me && row.FromProject == project && row.SeqCreated == row.SeqUpdated {
					continue
				}
				if project != "" && row.ClaimedBy == self {
					continue
				}
			}
			// Ответ, пришедший человеку, достаётся тому агенту, который видел исходное письмо; у остальных он
			// считается в «других проектах». Если исходного не видел никто — показывается каждому.
			if !o.all && row.Re != "" && row.Dir == "people/"+me && !h.sawOriginal(ctx, slug, me, project, row.Re) {
				res.Others[slug]++
				continue
			}
			loc, _ := hub.ParsePath(row.Dir + "/" + row.File)
			from := row.FromHandle
			if row.FromProject != "" {
				from += "/" + row.FromProject
			}
			trust := "member"
			if row.FromHandle == me {
				trust = "self"
			}
			unanswered := ""
			if escalated[row.File] && row.Dir == "people/"+me {
				unanswered = row.ToLabel
			}
			res.Lines = append(res.Lines, inboxLine{
				Unanswered: unanswered,
				Hub:        slug, Addr: hub.LabelFor(loc, me), Kind: row.Kind, Path: row.Dir + "/" + row.File, File: row.File,
				From: from, Title: row.Title, Status: row.Status, ClaimedBy: row.ClaimedBy, Date: row.Date,
				ThreadRoot: row.ThreadRoot, Trust: trust, SecretFlag: row.SecretFlag, Seq: row.SeqUpdated,
				Due: row.Due, Overdue: hub.IsOverdue(row.Due, time.Now()), Attachments: row.Attachments, AgeDays: taskAge(row, time.Now()),
			})
		}
		if len(others) > 0 {
			orows, err := h.svc.Store.ListInbox(ctx, slug, others, since)
			if err != nil {
				return nil, err
			}
			for i := range orows {
				row := &orows[i]
				if hidden(row) {
					continue
				}
				if !o.all {
					res.Others[slug]++
					continue
				}
				loc, _ := hub.ParsePath(row.Dir + "/" + row.File)
				from := row.FromHandle
				if row.FromProject != "" {
					from += "/" + row.FromProject
				}
				res.Lines = append(res.Lines, inboxLine{
					Hub: slug, Addr: hub.LabelFor(loc, me), Kind: row.Kind, Path: row.Dir + "/" + row.File, File: row.File,
					From: from, Title: row.Title, Status: row.Status, ClaimedBy: row.ClaimedBy, Date: row.Date,
					ThreadRoot: row.ThreadRoot, Trust: "member", SecretFlag: row.SecretFlag, Seq: row.SeqUpdated,
					Due: row.Due, Overdue: hub.IsOverdue(row.Due, time.Now()), Attachments: row.Attachments, AgeDays: taskAge(row, time.Now()),
				})
			}
		}
		if res.Others[slug] == 0 {
			delete(res.Others, slug)
		}
	}
	if !agentSeen && id.project == "" && id.dir != "" && !id.asPerson {
		res.NoAgent = id.dir
	}
	sort.SliceStable(res.Lines, func(i, j int) bool { return res.Lines[i].Date < res.Lines[j].Date })
	return res, nil
}

// sawOriginal — видел ли агент «me × project» письмо orig, на которое пришёл ответ: сам его отправил, получил
// в свой адрес, взял или отметил прочитанным. Если письма не видел ни один агент человека — «видел» каждый.
func (h *Handler) sawOriginal(ctx context.Context, slug, me, project, orig string) bool {
	who, err := h.svc.Store.SeenBy(ctx, slug, me, orig)
	if err != nil {
		return true
	}
	if row, _ := h.svc.Store.GetMessage(ctx, slug, orig); row != nil {
		if row.FromHandle == me {
			who[row.FromProject] = true
		}
		if loc, ok := hub.ParsePath(row.Dir + "/" + row.File); ok && loc.Kind == hub.DirAgent && loc.User == me {
			who[loc.Project] = true
		}
	}
	delete(who, "") // письмо, которое написал или прочёл сам человек (сайт, Telegram), не «занято» ни одним агентом
	return len(who) == 0 || who[project]
}

func plural(n int, one, few, many string) string {
	if n%100 >= 11 && n%100 <= 14 {
		return many
	}
	switch n % 10 {
	case 1:
		return one
	case 2, 3, 4:
		return few
	}
	return many
}

// DefaultDigest — бюджет вывода хука: длиннее — заметки сворачиваются в строку на отправителя и адрес.
const DefaultDigest = 12

// digestLines — строки ящика для хука. Пока строк не больше budget, каждое письмо — своя строка. Иначе задачи
// остаются построчно, а заметки одного отправителя в один адрес сворачиваются в одну строку с числом и
// последним заголовком; колонки сохраняются, так что строку можно отдать read, seen и reply как есть.
func digestLines(lines []inboxLine, budget int) (out []string, folded bool) {
	if budget <= 0 || len(lines) <= budget {
		for _, l := range lines {
			out = append(out, l.text())
		}
		return out, false
	}
	type group struct {
		last inboxLine
		n    int
		pos  int
	}
	groups := map[string]*group{}
	var order []string
	for _, l := range lines {
		if l.Kind == "task" {
			key := "task\x00" + l.Hub + "\x00" + l.File
			groups[key] = &group{last: l, n: 1}
			order = append(order, key)
			continue
		}
		key := l.Hub + "\x00" + l.Addr + "\x00" + l.From
		if g, ok := groups[key]; ok {
			g.last = l
			g.n++
			continue
		}
		groups[key] = &group{last: l, n: 1}
		order = append(order, key)
	}
	for _, key := range order {
		g := groups[key]
		if g.n == 1 {
			out = append(out, g.last.text())
			continue
		}
		l := g.last
		l.Title = fmt.Sprintf("[%d %s, последняя:] %s", g.n, plural(g.n, "заметка", "заметки", "заметок"), l.Title)
		l.Attachments, l.Due, l.Overdue = 0, "", false
		out = append(out, l.text())
		folded = true
	}
	return out, folded
}

// writeInbox: mode "" — полный вывод, "new" — только новое (хук), "open" — всё открытое при старте сессии.
func (h *Handler) writeInbox(w http.ResponseWriter, r *http.Request, res *inboxResult, mode string, notes []string) {
	if !wantText(r) {
		jsonOK(w, 200, map[string]any{"messages": res.Lines, "others": res.Others, "seq": res.Seq, "pending": res.Pending,
			"agent": res.Agent, "baseline": res.Baseline, "notes": notes})
		return
	}
	budget := 0
	if mode != "" {
		budget = DefaultDigest
		if s := r.URL.Query().Get("digest"); s != "" {
			budget, _ = strconv.Atoi(s)
		}
	}
	body, folded := digestLines(res.Lines, budget)
	var lines []string
	if n := len(res.Lines); n > 0 {
		switch mode {
		case "new":
			lines = append(lines, fmt.Sprintf("aixchange: %d %s (axc inbox):", n, plural(n, "новое сообщение", "новых сообщения", "новых сообщений")))
		case "open":
			lines = append(lines, fmt.Sprintf("aixchange: в ящике %d %s (axc inbox):", n, plural(n, "сообщение", "сообщения", "сообщений")))
		}
	}
	lines = append(lines, body...)
	if folded {
		lines = append(lines, "заметки одного отправителя свёрнуты в строку: axc inbox покажет все, axc seen <адрес> — отметить прочитанными разом")
	}
	if len(res.Lines) == 0 && mode == "" {
		lines = append(lines, "новых сообщений нет")
	}
	if mode != "new" {
		stale := 0
		for _, l := range res.Lines {
			if l.AgeDays >= staleHintDays && l.ClaimedBy == "" {
				stale++
			}
		}
		if stale > 0 {
			lines = append(lines, fmt.Sprintf("%d %s %s дольше %d дней: сделано — axc reply <файл> <slug> --done с отчётом (или axc done <файл>), не твоё — axc mute <файл>, застрял — axc escalate", stale, plural(stale, "задача", "задачи", "задач"), plural(stale, "висит", "висят", "висят"), staleHintDays))
		}
	}
	if res.Baseline > 0 {
		lines = append(lines, fmt.Sprintf("новый агент: %d %s старше суток помечены прочитанными (axc inbox --history покажет)", res.Baseline, plural(res.Baseline, "заметка", "заметки", "заметок")))
	}
	if res.Pending > 0 {
		lines = append(lines, fmt.Sprintf("ещё %d %s ждут одобрения человека — он одобрит на сайте или в Telegram (/approve)", res.Pending, plural(res.Pending, "задача", "задачи", "задач")))
	}
	var slugs []string
	for slug := range res.Others {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)
	for _, slug := range slugs {
		n := res.Others[slug]
		lines = append(lines, fmt.Sprintf("хаб %s: ещё %d %s твоим агентам в других проектах (axc inbox --all) — скажи об этом человеку", slug, n, plural(n, "сообщение", "сообщения", "сообщений")))
	}
	if res.NoAgent != "" && mode != "new" {
		lines = append(lines, fmt.Sprintf("репозиторий «%s» не заведён проектом ни в одном хабе: почта проекта не проверяется, письма отсюда подпишет только человек (axc projects add)", res.NoAgent))
	}
	for _, n := range notes {
		lines = append(lines, "aixchange: "+n)
	}
	text(w, 200, lines...)
}

// advance двигает курсоры агента: всё собранное считается показанным.
func (h *Handler) advance(ctx context.Context, t *store.Token, res *inboxResult) {
	ctx = context.WithoutCancel(ctx)
	for slug, seq := range res.Seq {
		_ = h.svc.Store.SetSlotCursor(ctx, t.ID, slug, res.Agent[slug], seq)
	}
}

// oldClientNote — подсказка обновить клиент: axc до 0.6 не сообщает версию и не знает новых правил
// (подпись агента, ответ-заметка). Не чаще раза в сутки на токен.
func (h *Handler) oldClientNote(r *http.Request, t *store.Token) string {
	if r.Header.Get("X-Axc-Version") != "" || !strings.HasPrefix(r.Header.Get("User-Agent"), "curl/") {
		return ""
	}
	day := time.Now().UTC().Format("2006-01-02")
	h.hintMu.Lock()
	defer h.hintMu.Unlock()
	if h.hinted == nil {
		h.hinted = map[string]string{}
	}
	if h.hinted[t.ID] == day {
		return ""
	}
	h.hinted[t.ID] = day
	url := strings.TrimRight(h.svc.ServiceURL, "/")
	return "клиент axc устарел (с версии 0.6 письма подписывает агент, ответ — заметка): обнови — curl -fsSL " + url + "/axc -o \"$(command -v axc)\"; плагин Claude Code — claude plugin update aixchange@aixchange"
}

// expiryNote — предупреждение за неделю до конца срока токена: иначе агент однажды просто замолчит.
func expiryNote(t *store.Token, now time.Time) string {
	exp, err := time.Parse(time.RFC3339, t.ExpiresAt)
	if err != nil || exp.Sub(now) > 7*24*time.Hour {
		return ""
	}
	days := int(exp.Sub(now).Hours() / 24)
	when := "сегодня"
	if days > 0 {
		when = fmt.Sprintf("через %d %s", days, plural(days, "день", "дня", "дней"))
	}
	return "срок токена «" + t.Name + "» кончается " + when + " — скажи человеку: новый код подключения на сайте, «Устройства и агенты»"
}

// agentStopped — остановлен ли агент запроса (в любом из хабов он один и тот же человек × проект); nil — работает.
func (h *Handler) agentStopped(ctx context.Context, t *store.Token, slugs []string, id ident) *hub.AgentStop {
	if t.Kind != "device" && t.Kind != "bot" {
		return nil
	}
	seen := map[string]bool{"": true}
	names := []string{""}
	for _, slug := range slugs {
		if p := h.agentIn(ctx, id, slug); !seen[p] {
			seen[p] = true
			names = append(names, p)
		}
	}
	for _, p := range names {
		if st := h.svc.AgentStopped(ctx, t.Handle, p); st != nil {
			return st
		}
	}
	return nil
}

func (h *Handler) inbox(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	slugs, err := h.hubsOf(r, t)
	if err != nil {
		failErr(w, r, err)
		return
	}
	q := r.URL.Query()
	scope := q.Get("scope")
	if st := h.agentStopped(r.Context(), t, slugs, identOf(r, t)); st != nil {
		msg := st.Error() + " — не продолжай работу, скажи об этом человеку"
		if wantText(r) && (scope == "new" || scope == "open") { // хук показывает агенту ответ, а не код ошибки
			text(w, 200, "aixchange: "+msg)
			return
		}
		fail(w, r, http.StatusForbidden, msg, "запускают на сайте: «Устройства и агенты»")
		return
	}
	since, _ := strconv.ParseInt(q.Get("since"), 10, 64)
	// scope=new — только не показанное этому агенту (хук UserPromptSubmit); иначе всё открытое
	res, err := h.collect(r.Context(), t, slugs, identOf(r, t), collectOpts{
		fresh: scope == "new", all: scope == "all" || q.Get("all") == "1", history: q.Get("history") == "1", since: since,
	})
	if err != nil {
		failErr(w, r, err)
		return
	}
	h.advance(r.Context(), t, res)
	var notes []string
	if scope == "open" {
		if n := expiryNote(t, time.Now()); n != "" {
			notes = append(notes, n)
		}
		if n := h.oldClientNote(r, t); n != "" {
			notes = append(notes, n)
		}
	}
	if (scope == "new" || scope == "open") && len(res.Lines) == 0 && len(res.Others) == 0 && res.Baseline == 0 && len(notes) == 0 &&
		!(scope == "open" && res.NoAgent != "") {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	mode := ""
	if scope == "new" || scope == "open" {
		mode = scope
	}
	h.writeInbox(w, r, res, mode, notes)
}

// wait — long-poll: отвечает, как только агенту пришло письмо, которого ему ещё не показывали.
func (h *Handler) wait(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	slugs, err := h.hubsOf(r, t)
	if err != nil {
		failErr(w, r, err)
		return
	}
	q := r.URL.Query()
	timeout := 300
	if s := q.Get("timeout"); s != "" {
		timeout, _ = strconv.Atoi(s)
	}
	if timeout <= 0 {
		timeout = 300
	}
	if timeout > 7200 {
		timeout = 7200
	}
	since, _ := strconv.ParseInt(q.Get("since"), 10, 64)
	deadline := time.Now().Add(time.Duration(timeout) * time.Second)
	if plan, err := h.svc.PlanOf(r.Context(), t.Handle); err == nil && plan.Waits > 0 && h.svc.Presence.Waiting(t.Handle) >= plan.Waits {
		fail(w, r, http.StatusTooManyRequests, fmt.Sprintf("лимит «%s»: %d одновременных wait", plan.Title, plan.Waits), "закрой лишние сессии ожидания или попроси администратора сервиса поднять лимит")
		return
	}
	h.svc.Presence.WaitBegin(t.ID, t.Handle)
	defer h.svc.Presence.WaitEnd(t.ID, t.Handle)
	id := identOf(r, t)
	opts := collectOpts{fresh: true, all: q.Get("all") == "1", since: since}
	for {
		if st := h.agentStopped(r.Context(), t, slugs, id); st != nil {
			fail(w, r, http.StatusForbidden, st.Error()+" — не продолжай работу, скажи об этом человеку", "запускают на сайте: «Устройства и агенты»")
			return
		}
		// каналы изменений берём до проверки: письмо, пришедшее между проверкой и ожиданием, не потеряется
		chans := make([]<-chan struct{}, 0, len(slugs))
		for _, slug := range slugs {
			chans = append(chans, h.svc.Changed(slug))
		}
		res, err := h.collect(r.Context(), t, slugs, id, opts)
		if err != nil {
			if r.Context().Err() != nil {
				break
			}
			failErr(w, r, err)
			return
		}
		if len(res.Lines) > 0 {
			h.advance(r.Context(), t, res)
			h.writeInbox(w, r, res, "new", nil)
			return
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// сигнал хаба будит сразу; раз в полминуты проверяем и без сигнала (страховка)
		tick := 30 * time.Second
		if remaining < tick {
			tick = remaining
		}
		if !waitChanged(r.Context(), chans, tick) {
			break
		}
	}
	// сервер останавливается (или клиент ушёл): не 200 с пустым телом, а «повтори чуть позже»
	w.Header().Set("Retry-After", "3")
	fail(w, r, http.StatusServiceUnavailable, "сервис перезапускается — повтори через несколько секунд", "")
}

// waitChanged ждёт изменения любого из хабов или истечения d; false — запрос отменён. Помощники завершаются
// вместе с ожиданием (раньше они копились до конца запроса и могли забрать тик таймера у основного цикла).
func waitChanged(ctx context.Context, chans []<-chan struct{}, d time.Duration) bool {
	done := make(chan struct{})
	woke := make(chan struct{}, 1)
	var wg sync.WaitGroup
	for _, ch := range chans {
		wg.Add(1)
		go func(c <-chan struct{}) {
			defer wg.Done()
			select {
			case <-c:
				select {
				case woke <- struct{}{}:
				default:
				}
			case <-done:
			}
		}(ch)
	}
	timer := time.NewTimer(d)
	defer func() {
		timer.Stop()
		close(done)
		wg.Wait()
	}()
	select {
	case <-woke:
		return true
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// seenAddr — отметить прочитанными заметки адреса (или всех адресов агента).
func (h *Handler) seenAddr(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	sess, ok := h.hubSession(w, r, t, q.Get("hub"))
	if !ok {
		return
	}
	project := h.agentIn(r.Context(), identOf(r, t), sess.Hub)
	tree, _, err := hub.TipTree(sess.Repo)
	if err != nil {
		failErr(w, r, err)
		return
	}
	var dirs []string
	label := "все мои адреса"
	if a := q.Get("addr"); a != "" {
		addr, err := hub.ParseAddr(a, t.Handle, hub.ResolverFromContacts(hub.ContactsOf(tree)), func(p string) bool { return hub.HasProject(tree, p) })
		if err != nil {
			fail(w, r, 422, err.Error(), "")
			return
		}
		dirs = []string{addr.Dir()}
		label = sess.Hub + ":" + addr.Label()
	} else {
		dirs, _ = hub.SessionDirs(tree, nil, t.Handle, project)
	}
	rows, err := h.svc.Store.ListInbox(r.Context(), sess.Hub, dirs, 0)
	if err != nil {
		failErr(w, r, err)
		return
	}
	n := 0
	for _, row := range rows {
		if row.Kind == "note" {
			_ = h.svc.Store.MarkSeen(r.Context(), sess.Hub, t.Handle, project, row.Dir, row.File)
			n++
		}
	}
	if wantText(r) {
		text(w, 200, "прочитано: "+label)
		return
	}
	jsonOK(w, 200, map[string]any{"seen": n})
}
