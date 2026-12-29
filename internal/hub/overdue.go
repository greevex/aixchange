package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/greevex/aixchange/internal/store"
)

// OverdueTick находит открытые задачи с прошедшим сроком, пишет событие task.overdue (лента, исходящие
// вебхуки, ожидающие агенты) и сообщает в Telegram автору и тому, за кем задача (overdueHolder), — один раз на
// задачу. Возвращает число задач.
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
		for _, h := range []string{row.FromHandle, s.overdueHolder(ctx, row)} {
			if h == "" || sent[h] {
				continue
			}
			sent[h] = true
			_ = s.Alerts.SendTo(ctx, h, text)
		}
	}
	return n
}

// overdueHolder — за кем просроченная задача: взявший, а если её никто не взял — адресат (сам или его агент), у задачи
// проекту — владелец проекта. Адресат и владелец — только действующие участники хаба: их имена в адресе и в карточке
// проекта переживают уход человека. "" — задача всем или проекту без владельца: сообщение получит один автор.
func (s *Service) overdueHolder(ctx context.Context, row store.MessageRow) string {
	if row.ClaimedBy != "" {
		return strings.SplitN(row.ClaimedBy, "/", 2)[0]
	}
	loc, ok := ParsePath(row.Dir + "/" + row.File)
	if !ok {
		return ""
	}
	who := loc.User
	if who == "" && loc.Project != "" {
		projects, _ := s.Store.ListProjects(ctx, row.Hub)
		for _, p := range projects {
			if p.Name == loc.Project {
				who = p.Owner
			}
		}
	}
	if who == "" || s.livePerson(ctx, who) != nil {
		return ""
	}
	if _, err := s.Store.GetMember(ctx, row.Hub, who); err != nil {
		return ""
	}
	return who
}
