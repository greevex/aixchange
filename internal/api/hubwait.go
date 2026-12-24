package api

import (
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// hubWait — сигнал изменений хаба для программ и клонов: ждать, пока seq хаба не станет больше since.
// Без since — текущий seq сразу. 200 и новый seq — есть изменения, 204 — таймаут.
func (h *Handler) hubWait(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	slug := r.PathValue("hub")
	if t.Hub != "" && t.Hub != slug {
		fail(w, r, http.StatusForbidden, "токен выдан на другой хаб", "")
		return
	}
	if _, err := h.svc.Store.GetMember(r.Context(), slug, t.Handle); err != nil {
		fail(w, r, http.StatusForbidden, t.Handle+" не участник хаба "+slug, "")
		return
	}
	hubRec, err := h.svc.Store.GetHub(r.Context(), slug)
	if err != nil {
		fail(w, r, http.StatusNotFound, "хаба "+slug+" нет", "")
		return
	}
	respond := func(seq int64) {
		if wantText(r) {
			text(w, 200, strconv.FormatInt(seq, 10))
			return
		}
		jsonOK(w, 200, map[string]any{"hub": slug, "seq": seq})
	}
	q := r.URL.Query()
	if q.Get("since") == "" {
		respond(int64(hubRec.Seq))
		return
	}
	since, _ := strconv.ParseInt(q.Get("since"), 10, 64)
	timeout, _ := strconv.Atoi(q.Get("timeout"))
	if timeout <= 0 {
		timeout = 300
	}
	if timeout > 3600 {
		timeout = 3600
	}
	if plan, err := h.svc.PlanOf(r.Context(), t.Handle); err == nil && plan.Waits > 0 && h.svc.Presence.Waiting(t.Handle) >= plan.Waits {
		fail(w, r, http.StatusTooManyRequests, fmt.Sprintf("лимит «%s»: %d одновременных wait", plan.Title, plan.Waits), "закрой лишние сессии ожидания или попроси администратора сервиса поднять лимит")
		return
	}
	h.svc.Presence.WaitBegin(t.ID, t.Handle)
	defer h.svc.Presence.WaitEnd(t.ID, t.Handle)
	deadline := time.Now().Add(time.Duration(timeout) * time.Second)
	for {
		ch := h.svc.Changed(slug)
		hubRec, err = h.svc.Store.GetHub(r.Context(), slug)
		if err != nil {
			fail(w, r, http.StatusNotFound, "хаба "+slug+" нет", "")
			return
		}
		if int64(hubRec.Seq) > since {
			respond(int64(hubRec.Seq))
			return
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		tick := 5 * time.Second
		if remaining < tick {
			tick = remaining
		}
		timer := time.NewTimer(tick)
		select {
		case <-ch:
		case <-timer.C:
		case <-r.Context().Done():
			timer.Stop()
			// сервер останавливается (или клиент ушёл): не пустой 200, а «повтори чуть позже»
			w.Header().Set("Retry-After", "3")
			fail(w, r, http.StatusServiceUnavailable, "сервис перезапускается — повтори через несколько секунд", "")
			return
		}
		timer.Stop()
	}
}
