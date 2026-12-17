package web

import (
	"net/http"
	"strconv"
)

// limits — лимиты аккаунта и их использование. Лимиты задаёт администратор сервиса (набор лимитов у аккаунта).
func (h *Handler) limits(w http.ResponseWriter, r *http.Request) {
	t := h.require(w, r)
	if t == nil {
		return
	}
	ctx := r.Context()
	acc, _ := h.svc.Store.GetAccountInfo(ctx, t.Handle)
	plan, _ := h.svc.PlanOf(ctx, t.Handle)
	owned, _ := h.svc.Store.CountHubsOwned(ctx, t.Handle)
	msgs, _ := h.svc.Store.CountMessagesMonth(ctx, t.Handle)
	invUsed, invLimit := h.svc.InviteQuota(ctx, t.Handle)
	secrets, _ := h.svc.Store.CountActiveSecrets(ctx, t.Handle)
	all, _ := h.svc.Store.ListDevices(ctx, t.Handle)
	devices := 0
	for _, d := range all {
		if d.Kind != "web" { // сессии браузеров — не устройства
			devices++
		}
	}
	type usage struct {
		Name       string
		Used, Lim  int
		Pct        int
		LimitLabel string
	}
	mk := func(name string, used, lim int) usage {
		u := usage{Name: name, Used: used, Lim: lim, LimitLabel: "без лимита"}
		if lim > 0 {
			u.LimitLabel = strconv.Itoa(lim)
			u.Pct = used * 100 / lim
			if u.Pct > 100 {
				u.Pct = 100
			}
		}
		return u
	}
	usages := []usage{
		mk("Хабов во владении", owned, plan.Hubs),
		mk("Писем в этом месяце", msgs, plan.MessagesMonth),
		mk("Приглашений выписано", invUsed, invLimit),
		mk("Активных секретов", secrets, plan.Secrets),
		mk("Агентов в ожидании сейчас", h.svc.Presence.Waiting(t.Handle), plan.Waits),
	}
	h.render(w, "limits", withFlash(w, r, h.page(t, map[string]any{"Title": "лимиты", "Nav": "limits", "Acc": acc, "Plan": plan,
		"Usage": usages, "Devices": devices})))
}
