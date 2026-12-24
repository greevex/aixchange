package api

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/store"
)

// maxWatch — сколько ожиданий уведомлений держит одно устройство: второе бывает при перезапуске клиента.
const maxWatch = 2

// notice — уведомление человеку о письме: заголовок, текст и ссылка.
type notice struct {
	Hub   string `json:"hub"`
	File  string `json:"file"`
	Kind  string `json:"kind"`
	From  string `json:"from"`
	Addr  string `json:"addr"`
	Title string `json:"title"` // «Задача от bob/api → @web»
	Body  string `json:"body"`  // заголовок письма
	URL   string `json:"url"`
}

// watch — long-poll для уведомлений человеку (axc watch): новые письма ему и всем его агентам, во всех хабах.
// Курсор у уведомлений свой: показанное на рабочем столе остаётся новым для агента, а показанное агенту — для
// рабочего стола. Первый вызов устройства ставит курсор на текущее место: о прежних письмах не сообщает.
func (h *Handler) watch(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	timeout, _ := strconv.Atoi(r.URL.Query().Get("timeout"))
	if timeout <= 0 {
		timeout = 300
	}
	if timeout > 3600 {
		timeout = 3600
	}
	if !h.watchBegin(t.ID) {
		fail(w, r, http.StatusTooManyRequests, "уведомления на этом устройстве уже запущены", "axc notify — что включено")
		return
	}
	defer h.watchEnd(t.ID)
	deadline := time.Now().Add(time.Duration(timeout) * time.Second)
	for {
		slugs, err := h.hubsOf(r, t) // каждый раз заново: человек мог вступить в новый хаб
		if err != nil {
			failErr(w, r, err)
			return
		}
		chans := make([]<-chan struct{}, 0, len(slugs))
		for _, slug := range slugs {
			chans = append(chans, h.svc.Changed(slug))
		}
		list, err := h.notices(r.Context(), t, slugs)
		if err != nil {
			if r.Context().Err() != nil {
				break
			}
			failErr(w, r, err)
			return
		}
		if len(list) > 0 {
			if !wantText(r) {
				jsonOK(w, 200, map[string]any{"notices": list})
				return
			}
			var lines []string
			for _, n := range list {
				lines = append(lines, oneField(n.Title)+"\t"+oneField(n.Body)+"\t"+n.URL)
			}
			text(w, 200, lines...)
			return
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		tick := 30 * time.Second
		if remaining < tick {
			tick = remaining
		}
		if !waitChanged(r.Context(), chans, tick) {
			break
		}
	}
	w.Header().Set("Retry-After", "3")
	fail(w, r, http.StatusServiceUnavailable, "сервис перезапускается — повтори через несколько секунд", "")
}

func oneField(s string) string { return strings.Join(strings.Fields(s), " ") }

func (h *Handler) watchBegin(device string) bool {
	h.hintMu.Lock()
	defer h.hintMu.Unlock()
	if h.watching == nil {
		h.watching = map[string]int{}
	}
	if h.watching[device] >= maxWatch {
		return false
	}
	h.watching[device]++
	return true
}

func (h *Handler) watchEnd(device string) {
	h.hintMu.Lock()
	defer h.hintMu.Unlock()
	if h.watching[device]--; h.watching[device] <= 0 {
		delete(h.watching, device)
	}
}

// notices — о каких письмах пора сообщить человеку; курсор уведомлений устройства сдвигается.
func (h *Handler) notices(ctx context.Context, t *store.Token, slugs []string) ([]notice, error) {
	var out []notice
	me := t.Handle
	for _, slug := range slugs {
		seq, err := h.svc.Store.HubSeq(ctx, slug)
		if err != nil {
			return nil, err
		}
		first := !h.svc.Store.HasSlotCursor(ctx, t.ID, slug, store.WatchSlot)
		since, err := h.svc.Store.SlotCursor(ctx, t.ID, slug, store.WatchSlot)
		if err != nil {
			return nil, err
		}
		if !first && since >= seq {
			continue
		}
		if first || h.svc.Store.HubMuted(ctx, me, slug) {
			if err := h.svc.Store.SetSlotCursor(ctx, t.ID, slug, store.WatchSlot, seq); err != nil {
				return nil, err
			}
			continue
		}
		dirs := []string{"all", "people/" + me}
		slots, _ := h.svc.Store.ListSlots(ctx, slug, me)
		for _, sl := range slots {
			dirs = append(dirs, "projects/"+sl.Project, "projects/"+sl.Project+"/"+me)
		}
		rows, err := h.svc.Store.ListInbox(ctx, slug, dirs, since)
		if err != nil {
			return nil, err
		}
		for i := range rows {
			row := &rows[i]
			// своё письмо — не новость, кроме письма своего агента человеку (escalate); взятую задачу уже делают
			if row.SeqCreated <= since || row.ClaimedBy != "" || row.FromHandle == me && (row.FromProject == "" || row.Dir != "people/"+me) {
				continue
			}
			loc, _ := hub.ParsePath(row.Dir + "/" + row.File)
			kind := "Заметка"
			if row.Kind == "task" {
				kind = "Задача"
			}
			from := row.FromHandle
			if row.FromProject != "" {
				from += "/" + row.FromProject
			}
			n := notice{Hub: slug, File: row.File, Kind: row.Kind, From: from, Addr: hub.LabelFor(loc, me), Body: row.Title,
				URL: strings.TrimRight(h.svc.ServiceURL, "/") + "/h/" + slug + "/m/" + row.File}
			to := n.Addr
			switch to {
			case "me":
				to = "тебе"
			case "all":
				to = "всем"
			}
			n.Title = fmt.Sprintf("%s от %s → %s · %s", kind, from, to, hub.HubLabel(slug))
			if n.Body == "" {
				n.Body = row.File
			}
			if h.svc.NeedsApproval(ctx, slug, me, row) {
				n.Body += " — ждёт твоего одобрения"
			}
			out = append(out, n)
		}
		if err := h.svc.Store.SetSlotCursor(ctx, t.ID, slug, store.WatchSlot, seq); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// notify — как человек узнаёт о письмах: что настроено на стороне сервиса. Строки ключ=значение для axc.
func (h *Handler) notify(w http.ResponseWriter, r *http.Request) {
	if t, ok := h.token(w, r); ok {
		h.notifyState(w, r, t, "")
	}
}

func (h *Handler) notifyState(w http.ResponseWriter, r *http.Request, t *store.Token, link string) {
	bot := ""
	if h.BotName != nil {
		bot = h.BotName()
	}
	state := "none" // бота на сервере нет
	if bot != "" {
		state = "off"
		if chat, err := h.svc.Store.TelegramChat(r.Context(), t.Handle); err != nil {
			failErr(w, r, err)
			return
		} else if chat != nil && chat.Notes {
			state = "all"
		} else if chat != nil {
			state = "tasks"
		}
	}
	if !wantText(r) {
		jsonOK(w, 200, map[string]string{"telegram": state, "bot": bot, "link": link})
		return
	}
	lines := []string{"telegram=" + state, "bot=" + bot}
	if link != "" {
		lines = append(lines, "link="+link)
	}
	text(w, 200, lines...)
}

// notifySet: telegram=link — ссылка привязки чата (10 минут), all — присылать и заметки, tasks — только задачи.
func (h *Handler) notifySet(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	link := ""
	switch v := r.URL.Query().Get("telegram"); v {
	case "link":
		if h.BotName == nil || h.BotName() == "" {
			fail(w, r, http.StatusNotFound, "Telegram-бот на этом сервере не настроен", "axc notify desktop")
			return
		}
		code, err := h.svc.Store.NewTelegramCode(ctx, t.Handle, "link", 10*time.Minute)
		if err != nil {
			failErr(w, r, err)
			return
		}
		link = "https://t.me/" + h.BotName() + "?start=" + code
	case "all", "tasks":
		if chat, err := h.svc.Store.TelegramChat(ctx, t.Handle); err != nil || chat == nil {
			fail(w, r, http.StatusConflict, "Telegram не привязан", "axc notify telegram")
			return
		}
		if err := h.svc.Store.SetTelegramNotes(ctx, t.Handle, v == "all"); err != nil {
			failErr(w, r, err)
			return
		}
	default:
		fail(w, r, http.StatusBadRequest, "telegram: link, all или tasks", "axc notify")
		return
	}
	h.notifyState(w, r, t, link)
}
