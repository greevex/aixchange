package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/store"
)

// --- отправка ----------------------------------------------------------------------------------

type sendReq struct {
	To, Kind, Slug, Title, Body, Re, Ref, Secret, Project, Due, Hub string
}

// readSend разбирает запрос на отправку: параметры адресной строки, JSON или тело-markdown.
func readSend(w http.ResponseWriter, r *http.Request) (hub.SendRequest, string, bool) {
	q := r.URL.Query()
	req := hub.SendRequest{To: q.Get("to"), Kind: q.Get("kind"), Slug: q.Get("slug"), Re: q.Get("re"), Ref: q.Get("ref"), Due: q.Get("due")}
	slug := ""
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		var j sendReq
		if err := json.NewDecoder(r.Body).Decode(&j); err != nil {
			fail(w, r, 400, "плохой JSON", `{"to": "@api:bob", "kind": "task", "slug": "x", "title": "…", "body": "…"}`)
			return req, "", false
		}
		req.To, req.Kind, req.Slug, req.Title, req.Body = firstNonEmpty(j.To, req.To), firstNonEmpty(j.Kind, req.Kind), firstNonEmpty(j.Slug, req.Slug), j.Title, j.Body
		req.Re, req.Ref, req.Secret = firstNonEmpty(j.Re, req.Re), firstNonEmpty(j.Ref, req.Ref), j.Secret
		req.Due, req.Project, slug = firstNonEmpty(j.Due, req.Due), j.Project, j.Hub
	} else {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			fail(w, r, 400, "не прочитано тело", "")
			return req, "", false
		}
		body := string(raw)
		// Готовый файл xchg (шапка + тело) — только если шапка настоящая: с to или kind. Письмо, которое просто
		// начинается с линии «---», — обычный текст, а не шапка (раньше его начало терялось).
		if strings.HasPrefix(body, "---\n") || strings.HasPrefix(body, "---\r\n") {
			if m, err := hub.ParseMessage(body); err == nil && (m.Fields["to"] != "" || m.Fields["kind"] != "" || m.Fields["from"] != "") {
				req.Raw = body
			}
		}
		if req.Raw == "" {
			req.Body = body // просто текст: первая строка «# …» — заголовок
		}
	}
	if strings.TrimSpace(req.Body) == "" && req.Raw == "" && req.Title == "" {
		fail(w, r, 400, "тело письма пустое", "текст письма — на stdin: первая строка «# заголовок»")
		return req, "", false
	}
	return req, slug, true
}

// send — письмо в хаб из пути (/v1/hubs/{hub}/messages).
func (h *Handler) send(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	req, _, ok := readSend(w, r)
	if !ok {
		return
	}
	h.doSend(w, r, t, r.PathValue("hub"), req)
}

// sendAny — письмо без хаба в пути (/v1/messages): хаб берётся из ?hub=, из префикса адреса или находится по
// адресу — единственный хаб, где такой адресат есть.
func (h *Handler) sendAny(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	req, slug, ok := readSend(w, r)
	if !ok {
		return
	}
	if req.To == "" {
		fail(w, r, 400, "укажи адрес", "to=@api:bob")
		return
	}
	q := r.URL.Query()
	if slug = firstNonEmpty(q.Get("hub"), slug); slug == "" {
		var err error
		if slug, req.To, err = h.addrHub(r, t, req.To, q.Get("default_hub")); err != nil {
			failErr(w, r, err)
			return
		}
	}
	h.doSend(w, r, t, slug, req)
}

func (h *Handler) doSend(w http.ResponseWriter, r *http.Request, t *store.Token, slug string, req hub.SendRequest) {
	if slug == hub.DirectPrefix { // dm:bob
		var err error
		if slug, req.To, err = h.directHub(r.Context(), t, req.To); err != nil {
			failErr(w, r, err)
			return
		}
	}
	sess, ok := h.hubSession(w, r, t, slug)
	if !ok {
		return
	}
	if req.To == "" {
		fail(w, r, 400, "укажи адрес", "to=@api:bob")
		return
	}
	fp := fingerprint("send", sess.Hub, req.To, req.Slug, req.Kind, req.Re, req.Title, req.Body, req.Raw)
	defer h.idemLock(r, t.Handle)()
	if h.idemHit(w, r, t.Handle, "отправлено", fp) {
		return
	}
	id := identOf(r, t)
	if req.Project != "" && id.project == "" && !id.asPerson { // проект в JSON-теле (MCP, свои скрипты)
		id.project = req.Project
	}
	var res *hub.SendResult
	var notes []string
	err := func() error {
		unlock := h.svc.Lock(sess.Hub)
		defer unlock()
		project, n, err := h.signer(r.Context(), sess, id, "")
		if err != nil {
			return err
		}
		notes, req.Project = n, project
		res, err = h.svc.Send(r.Context(), sess.Hub, sess.Repo, sess.ID, req)
		return err
	}()
	if err != nil {
		failErr(w, r, err)
		return
	}
	h.idemStore(r, t.Handle, sess.Hub, res.Path, res.File, fp)
	h.sentOK(w, r, "отправлено", sess.Hub, res, notes)
}

func (h *Handler) sentOK(w http.ResponseWriter, r *http.Request, verb, slug string, res *hub.SendResult, notes []string) {
	warnings := append(append([]string{}, notes...), res.Warnings...)
	if wantText(r) {
		lines := []string{verb + ": " + slug + ":" + res.Path}
		for _, wm := range warnings {
			lines = append(lines, "aixchange: "+wm)
		}
		text(w, 201, lines...)
		return
	}
	jsonOK(w, 201, map[string]any{"hub": slug, "file": res.File, "path": res.Path, "warnings": warnings})
}

// --- чтение ------------------------------------------------------------------------------------

// letterFor — письмо file для чтения: хаб (из ?hub= или по имени файла), строка индекса, одобрение для агентов.
func (h *Handler) letterFor(w http.ResponseWriter, r *http.Request) (*session, *store.MessageRow, *object.Tree, bool) {
	t, ok := h.token(w, r)
	if !ok {
		return nil, nil, nil, false
	}
	file := r.PathValue("file")
	sess, ok := h.fileSession(w, r, t, file)
	if !ok {
		return nil, nil, nil, false
	}
	row, err := h.svc.Store.GetMessage(r.Context(), sess.Hub, file)
	if err != nil {
		failErr(w, r, err)
		return nil, nil, nil, false
	}
	if row == nil {
		fail(w, r, 404, "нет файла "+file, "axc inbox")
		return nil, nil, nil, false
	}
	if sess.ID.Agent() && h.svc.NeedsApproval(r.Context(), sess.Hub, sess.ID.Handle, row) {
		fail(w, r, http.StatusForbidden, "задача "+file+" ждёт одобрения "+sess.ID.Handle, "одобрить можно на сайте (тред) или в Telegram: /approve "+file)
		return nil, nil, nil, false
	}
	tree, _, err := hub.TipTree(sess.Repo)
	if err != nil {
		failErr(w, r, err)
		return nil, nil, nil, false
	}
	return sess, row, tree, true
}

func letterPath(row *store.MessageRow) string {
	if row.Status == "done" {
		return row.Dir + "/done/" + row.File
	}
	return row.Dir + "/" + row.File
}

func (h *Handler) read(w http.ResponseWriter, r *http.Request) {
	sess, row, tree, ok := h.letterFor(w, r)
	if !ok {
		return
	}
	path := letterPath(row)
	content, found, err := hub.FileContent(tree, path)
	if err != nil {
		failErr(w, r, err)
		return
	}
	if !found {
		fail(w, r, 404, "файла "+path+" нет в репозитории", "aixchange reindex "+sess.Hub)
		return
	}
	atts := h.attachmentList(r, sess, row.File, content)
	if wantText(r) || strings.Contains(r.Header.Get("Accept"), "markdown") || r.Header.Get("Accept") == "" || r.Header.Get("Accept") == "*/*" {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		io.WriteString(w, content)
		if len(atts) > 0 {
			io.WriteString(w, attachmentsText(sess.Hub, row.File, atts))
		}
		return
	}
	jsonOK(w, 200, map[string]any{"hub": sess.Hub, "path": path, "content": content, "message": row, "attachments": atts})
}

type attachmentOut struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	URL  string `json:"url"`
}

// attachmentList — вложения письма: файлы рядом с письмом и вложения xchg из шапки (content — текст письма).
func (h *Handler) attachmentList(r *http.Request, sess *session, file, content string) []attachmentOut {
	out := []attachmentOut{}
	for _, a := range h.svc.AllAttachments(r.Context(), sess.Hub, sess.Repo, file, content) {
		out = append(out, attachmentOut{a.Name, a.Size, "/v1/messages/" + file + "/attachments/" + a.Name + "?hub=" + sess.Hub})
	}
	return out
}

// letterContent — текст письма по строке индекса (для вложений xchg из шапки).
func letterContent(tree *object.Tree, row *store.MessageRow) string {
	content, _, _ := hub.FileContent(tree, letterPath(row))
	return content
}

func attachmentsText(slug, file string, atts []attachmentOut) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\n\nВложения (axc files %s:%s <имя> -o файл):\n", slug, file)
	for _, a := range atts {
		fmt.Fprintf(&b, "- %s (%s) · GET %s\n", a.Name, hub.Attachment{Size: a.Size}.SizeText(), a.URL)
	}
	return b.String()
}

// attachments — список вложений письма: текст «имя размер url» по строке, JSON-массив.
func (h *Handler) attachments(w http.ResponseWriter, r *http.Request) {
	sess, row, tree, ok := h.letterFor(w, r)
	if !ok {
		return
	}
	atts := h.attachmentList(r, sess, row.File, letterContent(tree, row))
	if wantText(r) {
		if len(atts) == 0 {
			text(w, 200, "вложений нет: "+sess.Hub+":"+row.File+" (axc attach "+sess.Hub+":"+row.File+" файл)")
			return
		}
		var lines []string
		for _, a := range atts {
			lines = append(lines, fmt.Sprintf("%s\t%d\t%s", a.Name, a.Size, a.URL))
		}
		text(w, 200, strings.Join(lines, "\n"))
		return
	}
	jsonOK(w, 200, map[string]any{"file": row.File, "attachments": atts})
}

// attachment — отдать файл вложения как есть (тип по расширению).
func (h *Handler) attachment(w http.ResponseWriter, r *http.Request) {
	sess, row, tree, ok := h.letterFor(w, r)
	if !ok {
		return
	}
	name := r.PathValue("name")
	content, found := "", false
	for _, a := range h.svc.AllAttachments(r.Context(), sess.Hub, sess.Repo, row.File, letterContent(tree, row)) {
		if a.Name == name {
			content, found = hub.ReadAttachment(sess.Repo, tree, a)
			break
		}
	}
	if !found {
		fail(w, r, 404, "у письма "+row.File+" нет вложения "+name, "axc files "+sess.Hub+":"+row.File)
		return
	}
	serveAttachment(w, name, content)
}

func (h *Handler) thread(w http.ResponseWriter, r *http.Request) {
	sess, row, _, ok := h.letterFor(w, r)
	if !ok {
		return
	}
	root := row.ThreadRoot
	if root == "" {
		root = row.File
	}
	items, err := h.svc.Store.ListThread(r.Context(), sess.Hub, root)
	if err != nil {
		failErr(w, r, err)
		return
	}
	if wantText(r) {
		var lines []string
		for _, m := range items {
			from := m.FromHandle
			if m.FromProject != "" {
				from += "/" + m.FromProject
			}
			st := "открыто"
			if m.Status == "done" {
				st = "закрыто"
			} else if m.Kind == "note" {
				st = "заметка"
			}
			lines = append(lines, fmt.Sprintf("%-20s %-12s %-9s %s", m.Date, from, st, m.Title), fmt.Sprintf("%-20s %s", "", m.File))
		}
		text(w, 200, lines...)
		return
	}
	jsonOK(w, 200, map[string]any{"hub": sess.Hub, "root": root, "items": items})
}

// --- отправленное ------------------------------------------------------------------------------

type sentLine struct {
	Hub     string `json:"hub"`
	Status  string `json:"status"` // waiting — ответа нет; replied — получатель ответил, задача ещё открыта
	Path    string `json:"path"`
	File    string `json:"file"`
	To      string `json:"to"`
	From    string `json:"from"`
	Title   string `json:"title"`
	Date    string `json:"date"`
	AgeDays int    `json:"age_days"`
}

// sent — открытые задачи, отправленные этим агентом: настоящие долги. Заметок здесь нет — у них нет закрытого
// состояния. waiting идут первыми; replied — получатель ответил, но задачу никто не закрыл (приняв результат,
// отправитель закрывает её сам: axc done). ?stale=N — только старше N дней, ?all=1 — от всех моих агентов.
func (h *Handler) sent(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	var slugs []string
	if one := r.PathValue("hub"); one != "" {
		sess, ok := h.hubSession(w, r, t, one)
		if !ok {
			return
		}
		slugs = []string{sess.Hub}
	} else {
		var err error
		if slugs, err = h.hubsOf(r, t); err != nil {
			failErr(w, r, err)
			return
		}
	}
	// старый маршрут с хабом в пути — для клиентов до 0.6: они не сообщают, какой агент спрашивает
	all := q.Get("all") == "1" || r.PathValue("hub") != ""
	stale := 0
	if s, has := q["stale"]; has {
		if stale, _ = strconv.Atoi(s[0]); stale <= 0 {
			stale = 14
		}
	}
	id := identOf(r, t)
	var lines []sentLine
	elsewhere := 0
	now := time.Now()
	for _, slug := range slugs {
		if _, err := h.svc.Store.GetMember(r.Context(), slug, t.Handle); err != nil {
			continue
		}
		project := h.agentIn(r.Context(), id, slug)
		items, err := h.svc.Store.ListSentTasks(r.Context(), slug, t.Handle, nil)
		if err != nil {
			failErr(w, r, err)
			return
		}
		for _, m := range items {
			age := 0
			if ts, err := time.Parse(time.RFC3339, m.Date); err == nil {
				age = int(now.Sub(ts).Hours() / 24)
			}
			if stale > 0 && age < stale {
				continue
			}
			if !all && m.FromProject != project {
				elsewhere++
				continue
			}
			st := "waiting"
			if m.Replied {
				st = "replied"
			}
			from := m.FromHandle
			if m.FromProject != "" {
				from += "/" + m.FromProject
			}
			lines = append(lines, sentLine{Hub: slug, Status: st, Path: m.Dir + "/" + m.File, File: m.File, To: m.ToLabel, From: from, Title: m.Title, Date: m.Date, AgeDays: age})
		}
	}
	sort.SliceStable(lines, func(i, j int) bool {
		if lines[i].Status != lines[j].Status {
			return lines[i].Status == "waiting"
		}
		return lines[i].Date < lines[j].Date
	})
	if !wantText(r) {
		jsonOK(w, 200, map[string]any{"tasks": lines, "elsewhere": elsewhere})
		return
	}
	var out []string
	for _, l := range lines {
		st := "ждёт   "
		if l.Status == "replied" {
			st = "ответили"
		}
		s := fmt.Sprintf("%-8s %-8s %-44s %-12s %s", l.Hub, st, l.Path, l.To, l.Title)
		if l.AgeDays >= 7 {
			s += fmt.Sprintf(" · %d дн", l.AgeDays)
		}
		out = append(out, s)
	}
	if len(lines) == 0 {
		if stale > 0 {
			out = append(out, fmt.Sprintf("открытых задач старше %d дней нет", stale))
		} else {
			out = append(out, "открытых задач от этого агента нет")
		}
	} else {
		out = append(out, "«ответили» — получатель ответил, задача ещё открыта: принял результат — закрой сам (axc done <файл>)")
	}
	if elsewhere > 0 {
		out = append(out, fmt.Sprintf("ещё %d %s от других твоих агентов и от тебя как человека (axc sent --all)", elsewhere, plural(elsewhere, "задача", "задачи", "задач")))
	}
	text(w, 200, out...)
}

// --- действия над письмом ----------------------------------------------------------------------------

type replyReq struct {
	Slug, Kind, Title, Body, Ref string
	Done                         bool // ответить и закрыть задачу, на которую отвечаем
}

func (h *Handler) action(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	file := r.PathValue("file")
	act := r.PathValue("action")
	switch act {
	case "attach", "claim", "done", "release", "reopen", "approve", "freeze", "unfreeze", "forward", "seen", "mute", "unmute", "reply":
	default:
		fail(w, r, 404, "неизвестное действие "+act, "claim | done | release | reopen | reply | forward | attach | seen | mute | unmute | approve | freeze | unfreeze")
		return
	}
	sess, ok := h.fileSession(w, r, t, file)
	if !ok {
		return
	}
	id := identOf(r, t)
	ctx := r.Context()
	switch act {
	case "attach":
		data, err := io.ReadAll(io.LimitReader(r.Body, hub.MaxAttachment+1))
		if err != nil {
			fail(w, r, 400, "не прочитано тело", "")
			return
		}
		var a *hub.Attachment
		err = func() error {
			unlock := h.svc.Lock(sess.Hub)
			defer unlock()
			a, err = h.svc.Attach(ctx, sess.Hub, sess.Repo, sess.ID, file, q.Get("name"), data)
			return err
		}()
		if err != nil {
			failErr(w, r, err)
			return
		}
		if wantText(r) {
			text(w, 200, fmt.Sprintf("вложено: %s:%s (%s)", sess.Hub, a.Path, a.SizeText()))
			return
		}
		jsonOK(w, 200, map[string]any{"name": a.Name, "path": a.Path, "size": a.Size, "url": "/v1/messages/" + file + "/attachments/" + a.Name + "?hub=" + sess.Hub})
	case "claim", "done", "release", "reopen":
		var dst string
		var notes []string
		err := func() error {
			unlock := h.svc.Lock(sess.Hub)
			defer unlock()
			project := ""
			if act == "claim" { // задачу берёт агент: паспорт заводим, как при записи
				cid := id
				cid.strict = false
				var err error
				if project, notes, err = h.signer(ctx, sess, cid, ""); err != nil {
					return err
				}
			} else {
				project = h.agentIn(ctx, id, sess.Hub)
			}
			var err error
			dst, err = h.svc.Move(ctx, sess.Hub, sess.Repo, sess.ID, file, hub.MoveAction(act), project)
			return err
		}()
		if err != nil {
			failErr(w, r, err)
			return
		}
		verb := map[string]string{"claim": "взято", "done": "закрыто", "release": "отпущено", "reopen": "открыто снова"}[act]
		if wantText(r) {
			lines := []string{verb + ": " + sess.Hub + ":" + dst}
			for _, n := range notes {
				lines = append(lines, "aixchange: "+n)
			}
			text(w, 200, lines...)
			return
		}
		jsonOK(w, 200, map[string]any{"hub": sess.Hub, "path": dst, "action": act})
	case "approve":
		if err := h.svc.Approve(ctx, sess.Hub, sess.ID, file); err != nil {
			failErr(w, r, err)
			return
		}
		if wantText(r) {
			text(w, 200, "одобрено: "+sess.Hub+":"+file)
			return
		}
		jsonOK(w, 200, map[string]string{"file": file, "action": act})
	case "freeze", "unfreeze":
		root, err := h.svc.Freeze(ctx, sess.Hub, sess.ID, file, act == "freeze")
		if err != nil {
			failErr(w, r, err)
			return
		}
		verb := map[string]string{"freeze": "тред заморожен", "unfreeze": "тред разморожен"}[act]
		if wantText(r) {
			text(w, 200, verb+": "+sess.Hub+":"+root)
			return
		}
		jsonOK(w, 200, map[string]string{"root": root, "action": act})
	case "forward":
		h.forward(w, r, t, sess, id, file)
	case "seen", "mute", "unmute":
		row, err := h.svc.Store.GetMessage(ctx, sess.Hub, file)
		if err != nil {
			failErr(w, r, err)
			return
		}
		if row == nil {
			fail(w, r, 404, "нет файла "+file, "")
			return
		}
		project := h.agentIn(ctx, id, sess.Hub)
		var msg string
		switch act {
		case "seen":
			err = h.svc.Store.MarkSeen(ctx, sess.Hub, t.Handle, project, row.Dir, file)
			msg = "прочитано: " + sess.Hub + ":" + row.Dir + "/" + file
		case "mute":
			err = h.svc.Store.SetMute(ctx, sess.Hub, t.Handle, project, file, true)
			if row.Kind == "note" {
				_ = h.svc.Store.MarkSeen(ctx, sess.Hub, t.Handle, project, row.Dir, file)
			}
			who := project
			if who == "" {
				who = "shell"
			}
			msg = "заглушено для агента @" + who + ": " + sess.Hub + ":" + row.Dir + "/" + file
		case "unmute":
			err = h.svc.Store.SetMute(ctx, sess.Hub, t.Handle, project, file, false)
			msg = "снята заглушка: " + sess.Hub + ":" + row.Dir + "/" + file
		}
		if err != nil {
			failErr(w, r, err)
			return
		}
		if wantText(r) {
			text(w, 200, msg)
			return
		}
		jsonOK(w, 200, map[string]string{"file": file, "action": act})
	case "reply":
		h.reply(w, r, t, sess, id, file)
	}
}

// reply — ответ на письмо: сообщение (kind=task делает его задачей). Адрес — отправитель исходного письма;
// ответ на СВОЁ письмо (тот же человек и проект) идёт его получателю — тред можно продолжить с любой стороны.
// Вне репозитория отвечает агент, которому письмо было адресовано.
func (h *Handler) reply(w http.ResponseWriter, r *http.Request, t *store.Token, sess *session, id ident, file string) {
	q := r.URL.Query()
	ctx := r.Context()
	row, err := h.svc.Store.GetMessage(ctx, sess.Hub, file)
	if err != nil {
		failErr(w, r, err)
		return
	}
	if row == nil {
		fail(w, r, 404, "нет файла "+file, "")
		return
	}
	if sess.ID.Agent() && h.svc.NeedsApproval(ctx, sess.Hub, sess.ID.Handle, row) {
		fail(w, r, http.StatusForbidden, "задача "+file+" ждёт одобрения "+sess.ID.Handle, "одобрить можно на сайте (тред) или в Telegram: /approve "+file)
		return
	}
	var req replyReq
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			fail(w, r, 400, "плохой JSON", `{"slug": "…", "kind": "note|task", "title": "…", "body": "…"}`)
			return
		}
	} else {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		req.Body = string(raw)
	}
	req.Slug, req.Kind, req.Ref = firstNonEmpty(req.Slug, q.Get("slug")), firstNonEmpty(req.Kind, q.Get("kind")), firstNonEmpty(req.Ref, q.Get("ref"))
	if strings.TrimSpace(req.Body) == "" && req.Title == "" {
		fail(w, r, 400, "тело ответа пустое", "текст — на stdin")
		return
	}
	if req.Slug == "" {
		req.Slug = "re-" + strings.TrimSuffix(file[strings.LastIndex(file, "_")+1:], ".md")
	}
	if req.Title == "" && !strings.HasPrefix(strings.TrimSpace(req.Body), "# ") { // ответ без заголовка — «Re: …», а не имя файла в списках
		req.Title = "Re: " + firstNonEmpty(row.Title, file)
	}
	kind := firstNonEmpty(req.Kind, "note") // ответ — сообщение, как в xchg; задачу закрывает done или done=1 здесь
	done := req.Done || q.Get("done") == "1" || q.Get("done") == "true"
	if done && row.Kind != "task" {
		fail(w, r, 400, "закрываются только задачи, а "+file+" — сообщение", "ответь без --done: отвеченное сообщение и так считается прочитанным")
		return
	}
	op := "reply"
	if done {
		op = "reply-done"
	}
	// раньше проверки статуса: повтор после потерянного ответа (задачу закрыл первый запрос) — «повтор», а не 409
	fp := fingerprint(op, sess.Hub, file, req.Slug, kind, req.Title, req.Body)
	defer h.idemLock(r, t.Handle)()
	if h.idemHit(w, r, t.Handle, "отправлено", fp) {
		return
	}
	if done && row.Status == "done" {
		fail(w, r, 409, "задача "+file+" уже закрыта", "ответь без --done")
		return
	}
	// агент, которому письмо адресовано: им отвечаем, если клиент не в репозитории
	addressed := ""
	if loc, ok := hub.ParsePath(row.Dir + "/" + row.File); ok && loc.Project != "" {
		if (loc.Kind == hub.DirAgent && loc.User == t.Handle) || (loc.Kind == hub.DirProject && h.svc.Store.HasSlot(ctx, sess.Hub, loc.Project, t.Handle)) {
			addressed = loc.Project
		}
	}
	var res *hub.SendResult
	var notes []string
	project, closed := "", ""
	var closeErr error
	err = func() error {
		unlock := h.svc.Lock(sess.Hub)
		defer unlock()
		var err error
		if project, notes, err = h.signer(ctx, sess, id, addressed); err != nil {
			return err
		}
		to := row.FromHandle
		if row.FromProject != "" {
			to = "@" + row.FromProject + ":" + row.FromHandle
		}
		if row.FromHandle == t.Handle && row.FromProject == project { // своё письмо: ответ — его получателю
			to = row.ToLabel
		}
		res, err = h.svc.Send(ctx, sess.Hub, sess.Repo, sess.ID, hub.SendRequest{To: to, Kind: kind, Slug: req.Slug, Title: req.Title, Body: req.Body, Re: file, Ref: req.Ref, Project: project})
		if err != nil || !done {
			return err
		}
		// ответ уже записан: отказ закрыть — не отказ всего запроса, а предупреждение
		closed, closeErr = h.svc.Move(ctx, sess.Hub, sess.Repo, sess.ID, file, hub.MoveAction("done"), project)
		return nil
	}()
	if err != nil {
		failErr(w, r, err)
		return
	}
	if row.Kind == "note" { // отвеченное сообщение прочитано; задача остаётся открытой до done
		_ = h.svc.Store.MarkSeen(ctx, sess.Hub, t.Handle, project, row.Dir, file)
	}
	h.idemStore(r, t.Handle, sess.Hub, res.Path, res.File, fp)
	if !done {
		h.sentOK(w, r, "отправлено", sess.Hub, res, notes)
		return
	}
	warnings := append(append([]string{}, notes...), res.Warnings...)
	if closeErr != nil {
		warnings = append(warnings, "ответ отправлен, но задача не закрыта: "+closeErr.Error())
	}
	if wantText(r) {
		lines := []string{"отправлено: " + sess.Hub + ":" + res.Path}
		if closed != "" {
			lines = append(lines, "закрыто: "+sess.Hub+":"+closed)
		}
		for _, wm := range warnings {
			lines = append(lines, "aixchange: "+wm)
		}
		text(w, 201, lines...)
		return
	}
	jsonOK(w, 201, map[string]any{"hub": sess.Hub, "file": res.File, "path": res.Path, "closed": closed, "warnings": warnings})
}

// forward — копия письма новым письмом от моего имени в этот или другой хаб; оригинал не трогается.
func (h *Handler) forward(w http.ResponseWriter, r *http.Request, t *store.Token, sess *session, id ident, file string) {
	q := r.URL.Query()
	ctx := r.Context()
	to, note := q.Get("to"), q.Get("note")
	ct := r.Header.Get("Content-Type")
	switch {
	case strings.HasPrefix(ct, "application/json"):
		var j struct{ To, Note string }
		_ = json.NewDecoder(r.Body).Decode(&j)
		to, note = firstNonEmpty(j.To, to), firstNonEmpty(j.Note, note)
	case strings.HasPrefix(ct, "text/"): // пояснение телом запроса: текст не должен оседать в адресной строке
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		note = firstNonEmpty(strings.TrimSpace(string(raw)), note)
	}
	if to == "" {
		fail(w, r, 400, "укажи адрес", "to=me:@api:alice или to=bob")
		return
	}
	row, err := h.svc.Store.GetMessage(ctx, sess.Hub, file)
	if err != nil {
		failErr(w, r, err)
		return
	}
	if row == nil {
		fail(w, r, 404, "нет файла "+file, "")
		return
	}
	if sess.ID.Agent() && h.svc.NeedsApproval(ctx, sess.Hub, sess.ID.Handle, row) {
		fail(w, r, http.StatusForbidden, "задача "+file+" ждёт одобрения "+sess.ID.Handle, "одобрить можно на сайте (тред) или в Telegram: /approve "+file)
		return
	}
	srcPath := letterPath(row)
	tree, _, err := hub.TipTree(sess.Repo)
	if err != nil {
		failErr(w, r, err)
		return
	}
	content, ok, _ := hub.FileContent(tree, srcPath)
	if !ok {
		fail(w, r, 404, "файла "+srcPath+" нет в хабе", "")
		return
	}
	dst := sess
	if rest, direct := strings.CutPrefix(to, hub.DirectPrefix+":"); direct {
		slug, addr, err := h.directHub(ctx, t, rest)
		if err != nil {
			failErr(w, r, err)
			return
		}
		to = slug + ":" + addr
	}
	if i := strings.Index(to, ":"); i > 0 {
		if _, err := h.svc.Store.GetMember(ctx, to[:i], t.Handle); err == nil {
			if dst, ok = h.hubSession(w, r, t, to[:i]); !ok {
				return
			}
			to = to[i+1:]
		}
	}
	fp := fingerprint("forward", sess.Hub, file, dst.Hub, to, note)
	defer h.idemLock(r, t.Handle)()
	if h.idemHit(w, r, t.Handle, "переслано", fp) {
		return
	}
	var res *hub.SendResult
	var notes []string
	err = func() error {
		unlock := h.svc.Lock(dst.Hub)
		defer unlock()
		project, n, err := h.signer(ctx, dst, id, "")
		if err != nil {
			return err
		}
		notes = n
		res, err = h.svc.Forward(ctx, dst.Hub, dst.Repo, dst.ID, sess.Hub, srcPath, content, to, note, project)
		return err
	}()
	if err != nil {
		failErr(w, r, err)
		return
	}
	h.idemStore(r, t.Handle, dst.Hub, res.Path, res.File, fp)
	h.sentOK(w, r, "переслано", dst.Hub, res, notes)
}
