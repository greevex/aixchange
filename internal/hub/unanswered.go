package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/greevex/aixchange/internal/store"
)

// Задача без ответа. Если хаб так настроен (escalate_days), задача проекту или его агенту, которую за N дней
// никто не взял и на которую никто не ответил, переезжает к владельцу проекта — в его личный ящик, где её
// можно взять, закрыть или передать дальше. Один раз на задачу.

// UnansweredTick обрабатывает такие задачи во всех хабах; возвращает, сколько сдвинулось.
func (s *Service) UnansweredTick(ctx context.Context, now time.Time) int {
	hubs, err := s.Store.EscalatingHubs(ctx)
	if err != nil {
		log.Printf("задачи без ответа: %v", err)
		return 0
	}
	n := 0
	for slug, days := range hubs {
		rows, err := s.Store.ListUnanswered(ctx, slug, now, days)
		if err != nil {
			log.Printf("hub %s: задачи без ответа: %v", slug, err)
			continue
		}
		for i := range rows {
			if err := s.escalateTask(ctx, &rows[i], days); err != nil {
				log.Printf("hub %s: задача %s не передана владельцу проекта: %v", slug, rows[i].File, err)
				continue
			}
			n++
		}
	}
	return n
}

func (s *Service) escalateTask(ctx context.Context, row *store.MessageRow, days int) error {
	loc, ok := ParsePath(row.Dir + "/" + row.File)
	if !ok || loc.Project == "" {
		return fmt.Errorf("не письмо проекта: %s", row.Dir)
	}
	to := s.escalateTo(ctx, row, loc)
	if to != "" {
		if _, err := s.moveTasks(ctx, row.Hub, []string{row.Dir + "/" + row.File}, to, fmt.Sprintf("[aixchange] %s: %d дн. без ответа → %s", row.File, days, to)); err != nil {
			return err
		}
	}
	if err := s.Store.MarkEscalated(ctx, row.Hub, row.File, to); err != nil {
		return err
	}
	title := row.Title
	if title == "" {
		title = row.File
	}
	p, _ := json.Marshal(map[string]string{"title": title, "to": to, "was": row.ToLabel, "from": row.FromHandle, "days": fmt.Sprint(days)})
	if _, err := s.Store.AppendEvent(ctx, row.Hub, "task.escalated", row.File, string(p)); err == nil {
		s.Notify(row.Hub)
	}
	if s.Alerts == nil {
		return nil
	}
	link := s.ServiceURL + "/h/" + row.Hub + "/m/" + row.File
	if to != "" {
		_ = s.Alerts.SendTo(ctx, to, fmt.Sprintf("Задача «%s» для %s (хаб %s) %d дн. без ответа — теперь она у тебя: возьми, закрой или передай. %s", title, row.ToLabel, row.Hub, days, link))
	}
	if row.FromHandle != to {
		text := fmt.Sprintf("На твою задачу «%s» для %s (хаб %s) %d дн. никто не ответил", title, row.ToLabel, row.Hub, days)
		if to != "" {
			text += " — передал её " + to
		}
		_ = s.Alerts.SendTo(ctx, row.FromHandle, text+". "+link)
	}
	return nil
}

// escalateTo — кому передать: владелец проекта, а если он сам автор, адресат, ушёл или не в хабе — владелец
// хаба. "" — некому: автору только сообщат.
func (s *Service) escalateTo(ctx context.Context, row *store.MessageRow, loc Loc) string {
	var candidates []string
	projects, _ := s.Store.ListProjects(ctx, row.Hub)
	for _, p := range projects {
		if p.Name == loc.Project {
			candidates = append(candidates, p.Owner)
		}
	}
	owner, _ := s.Store.HubOwner(ctx, row.Hub)
	for _, c := range append(candidates, owner) {
		if c == "" || c == row.FromHandle || c == loc.User || s.livePerson(ctx, c) != nil {
			continue
		}
		if _, err := s.Store.GetMember(ctx, row.Hub, c); err == nil {
			return c
		}
	}
	return ""
}
