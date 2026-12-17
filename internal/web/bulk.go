package web

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/greevex/aixchange/internal/hub"
)

// maxBulk — сколько писем можно отметить в списке за одно действие.
const maxBulk = 100

// bulkBack — куда вернуться после действия над выбранными: только свои списки (входящие, хаб), не чужой адрес.
func bulkBack(s string) string {
	if strings.HasPrefix(s, "/inbox") || (strings.HasPrefix(s, "/h/") && !strings.Contains(s, "//") && !strings.ContainsRune(s, '\\')) {
		return s
	}
	return "/inbox"
}

// bulk — действие над письмами, отмеченными в списке (поля f = «хаб:файл»): do=done закрывает задачи.
// Каждое письмо проходит те же правила, что и кнопка «Закрыть» у одного письма; отказ по одному не
// останавливает остальные.
func (h *Handler) bulk(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil || !h.checkCSRF(w, r, t.ID) {
		return
	}
	back := bulkBack(r.FormValue("back"))
	if r.FormValue("do") != "done" {
		h.redirectErr(w, r, back, "неизвестное действие — обнови страницу и повтори")
		return
	}
	picked := r.Form["f"]
	if len(picked) == 0 {
		h.redirectErr(w, r, back, "ничего не выбрано — отметь задачи галочками слева")
		return
	}
	if len(picked) > maxBulk {
		h.redirectErr(w, r, back, fmt.Sprintf("за раз — не больше %d писем", maxBulk))
		return
	}
	byHub := map[string][]string{}
	var order []string
	for _, p := range picked {
		slug, file, ok := strings.Cut(p, ":")
		if !ok || !hub.ValidName(slug) || file == "" || strings.ContainsAny(file, "/\\") {
			continue
		}
		if _, seen := byHub[slug]; !seen {
			order = append(order, slug)
		}
		byHub[slug] = append(byHub[slug], file)
	}
	ctx := r.Context()
	closed := 0
	var failed []string
	for _, slug := range order {
		files := byHub[slug]
		m, err := h.svc.Store.GetMember(ctx, slug, t.Handle)
		if err != nil {
			failed = append(failed, slug+": ты не участник хаба")
			continue
		}
		repo, err := h.svc.Open(slug)
		if err != nil {
			failed = append(failed, slug+": "+err.Error())
			continue
		}
		id := hub.Identity{Handle: t.Handle, Kind: "web", Role: m.Role}
		unlock := h.svc.Lock(slug)
		for _, file := range files {
			if _, err := h.svc.Move(ctx, slug, repo, id, file, hub.MoveAction("done"), ""); err != nil {
				failed = append(failed, file+": "+err.Error())
				continue
			}
			closed++
		}
		unlock()
	}
	msg := fmt.Sprintf("закрыто задач: %d", closed)
	if len(failed) > 0 {
		shown := failed
		if len(shown) > 3 {
			shown = shown[:3]
		}
		msg += fmt.Sprintf(" · не закрыто %d: %s", len(failed), strings.Join(shown, "; "))
		if closed == 0 {
			h.redirectErr(w, r, back, msg)
			return
		}
	}
	h.redirectOK(w, r, back, msg)
}
