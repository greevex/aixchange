package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// OverdueTick находит открытые задачи с прошедшим сроком, пишет событие task.overdue (лента, исходящие
// вебхуки, ожидающие агенты) и сообщает автору и взявшему в Telegram — один раз на задачу. Возвращает число задач.
func (s *Service) OverdueTick(ctx context.Context, now time.Time) int {
	rows, err := s.Store.ListOverdue(ctx, now)
	if err != nil {
		return 0
	}
	n := 0
	for _, row := range rows {
		if err := s.Store.MarkOverdue(ctx, row.Hub, row.File); err != nil {
			continue
		}
		title := row.Title
		if title == "" {
			title = row.File
		}
		payload, _ := json.Marshal(map[string]string{"path": row.Dir + "/" + row.File, "title": title, "from": row.FromHandle, "due": row.Due, "by": row.ClaimedBy})
		if seq, err := s.Store.AppendEvent(ctx, row.Hub, "task.overdue", row.File, string(payload)); err == nil {
			_ = s.Store.TouchSeq(ctx, row.Hub, row.File, seq) // срок вышел — агент услышит о задаче ещё раз
			s.Notify(row.Hub)
		}
		n++
		if s.Alerts == nil {
			continue
		}
		text := fmt.Sprintf("Задача «%s» в хабе %s просрочена: срок %s.", title, row.Hub, row.Due)
		if row.ClaimedBy != "" {
			text += " Взял " + row.ClaimedBy + "."
		} else {
			text += " Её никто не взял."
		}
		text += " " + s.ServiceURL + "/h/" + row.Hub + "/m/" + row.File
		sent := map[string]bool{}
		for _, h := range []string{row.FromHandle, strings.SplitN(row.ClaimedBy, "/", 2)[0]} {
			if h == "" || sent[h] {
				continue
			}
			sent[h] = true
			_ = s.Alerts.SendTo(ctx, h, text)
		}
	}
	return n
}
