package api

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/greevex/aixchange/internal/hub"
)

// search — GET /v1/search?q=…[&hub=…&limit=…]: письма хабов токена по заголовку, отправителю, адресу и имени
// файла, включая закрытые; без учёта регистра (и для кириллицы — сравнение на стороне Go). Чужие задачи,
// ждущие одобрения человека, агентам не показываются.
func (h *Handler) search(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	if q == "" {
		fail(w, r, 400, "укажи q — что искать", "axc search since")
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	slugs, err := h.hubsOf(r, t)
	if err != nil {
		failErr(w, r, err)
		return
	}
	ctx := r.Context()
	var found []inboxLine
	for _, slug := range slugs {
		if _, err := h.svc.Store.GetMember(ctx, slug, t.Handle); err != nil {
			continue
		}
		rows, err := h.svc.Store.ListMessages(ctx, slug, 2000)
		if err != nil {
			continue
		}
		var pending map[string]bool
		if t.Kind == "device" || t.Kind == "bot" {
			pending = h.svc.PendingSet(ctx, slug, t.Handle, rows)
		}
		bodyHits, _ := h.svc.Store.SearchBodies(ctx, slug, q, 500) // по тексту письма (FTS5)
		for _, row := range rows {
			if pending[row.File] {
				continue
			}
			from := row.FromHandle
			if row.FromProject != "" {
				from += "/" + row.FromProject
			}
			hay := strings.ToLower(row.Title + " " + from + " " + row.ToLabel + " " + row.File + " " + row.ClaimedBy)
			if !strings.Contains(hay, q) && !bodyHits[row.File] {
				continue
			}
			loc, _ := hub.ParsePath(row.Dir + "/" + row.File)
			path := row.Dir + "/" + row.File
			if row.Status == "done" {
				path = row.Dir + "/done/" + row.File
			}
			found = append(found, inboxLine{Hub: slug, Addr: hub.LabelFor(loc, t.Handle), Kind: row.Kind, Path: path, File: row.File, From: from, Title: row.Title,
				Status: row.Status, ClaimedBy: row.ClaimedBy, Date: row.Date, ThreadRoot: row.ThreadRoot, Trust: "member", SecretFlag: row.SecretFlag, Seq: row.SeqUpdated,
				Due: row.Due, Overdue: hub.IsOverdue(row.Due, time.Now()), Attachments: row.Attachments})
			if len(found) >= limit {
				break
			}
		}
		if len(found) >= limit {
			break
		}
	}
	if wantText(r) {
		if len(found) == 0 {
			text(w, 200, "ничего не найдено: "+q)
			return
		}
		lines := make([]string, 0, len(found))
		for _, l := range found {
			mark := ""
			switch {
			case l.Status == "done":
				mark = " (закрыто)"
			case l.ClaimedBy != "":
				mark = " (в работе: " + l.ClaimedBy + ")"
			}
			if l.Attachments > 0 {
				mark += fmt.Sprintf(" · вложений: %d", l.Attachments)
			}
			kind := "заметка"
			if l.Kind == "task" {
				kind = "задача"
			}
			lines = append(lines, fmt.Sprintf("%-8s %-12s %-7s %-44s %-12s %s%s", l.Hub, l.Addr, kind, l.Path, l.From, l.Title, mark))
		}
		text(w, 200, lines...)
		return
	}
	jsonOK(w, 200, map[string]any{"q": q, "messages": found})
}
