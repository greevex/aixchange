package hub

import (
	"context"
	"fmt"
	"log"
	"strings"
)

// Offboarded — итог ухода человека.
type Offboarded struct {
	Tokens     int64    // отозвано токенов и сессий
	Hubs, Bots []string // переданы преемнику
	Tasks      int      // открытых задач передано
	Left       []string // хабы, где задачи остались: преемник — не участник
}

// Offboard — уход человека одной кнопкой: аккаунт отключается, все токены, сессии, коды и ссылки входа гаснут,
// Telegram отвязывается; общие хабы, боты и открытые задачи достаются преемнику to. to "" — только закрыть
// доступ (если передавать нечего). Письма и личный хаб остаются как есть. Повторить можно: сделанное не повторяется.
func (s *Service) Offboard(ctx context.Context, handle, to, by string) (*Offboarded, error) {
	acc, err := s.Store.GetAccountInfo(ctx, handle)
	if err != nil {
		return nil, fmt.Errorf("аккаунта %s нет", handle)
	}
	if acc.BotOwner != "" {
		return nil, fmt.Errorf("%s — бот: его останавливают вместе с владельцем", handle)
	}
	if to != "" {
		if to == handle {
			return nil, fmt.Errorf("преемник — другой человек")
		}
		if err := s.livePerson(ctx, to); err != nil {
			return nil, err
		}
	} else {
		owned, _ := s.Store.HubsOwned(ctx, handle)
		bots, _ := s.Store.ListBots(ctx, handle)
		if n := len(owned); n > 1 || (n == 1 && owned[0] != PersonalHub(handle)) || len(bots) > 0 {
			return nil, fmt.Errorf("за %s числятся общие хабы или боты: назови преемника", handle)
		}
	}
	// сначала доступ: дальше может что-то не выйти, а войти человек уже не должен
	if err := s.UpdateAccount(ctx, handle, acc.Plan, acc.InviteQuota, false, true); err != nil {
		return nil, err
	}
	out := &Offboarded{}
	if out.Tokens, err = s.Store.RevokeAll(ctx, handle); err != nil {
		return nil, err
	}
	if err := s.Store.UnlinkTelegram(ctx, handle); err != nil {
		return nil, err
	}
	if to != "" {
		if out.Hubs, out.Bots, err = s.Handover(ctx, handle, to, by); err != nil {
			return out, err
		}
		if err := s.passTasks(ctx, handle, to, out); err != nil {
			return out, err
		}
	}
	s.Record(ctx, "account.offboard", handle, "", fmt.Sprintf("преемник %s; токенов %d, хабов %d, ботов %d, задач %d", orDash(to), out.Tokens, len(out.Hubs), len(out.Bots), out.Tasks))
	return out, nil
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

// passTasks переносит открытые задачи человека (ему лично, его агентам, взятые ими) в личный ящик преемника:
// одним системным коммитом на хаб.
func (s *Service) passTasks(ctx context.Context, from, to string, out *Offboarded) error {
	hubs, err := s.Store.ListHubs(ctx, from)
	if err != nil {
		return err
	}
	for _, h := range hubs {
		if h.Slug == PersonalHub(from) {
			continue
		}
		n, err := s.passHubTasks(ctx, h.Slug, from, to)
		if err != nil {
			return fmt.Errorf("задачи хаба %s: %w", h.Slug, err)
		}
		if n < 0 {
			out.Left = append(out.Left, h.Slug)
			continue
		}
		out.Tasks += n
	}
	return nil
}

func (s *Service) passHubTasks(ctx context.Context, slug, from, to string) (int, error) {
	unlock := s.Lock(slug)
	defer unlock()
	dirs := []string{"people/" + from}
	slots, _ := s.Store.ListSlots(ctx, slug, from)
	for _, sl := range slots {
		dirs = append(dirs, "projects/"+sl.Project+"/"+from)
	}
	rows, err := s.Store.ListInbox(ctx, slug, dirs, 0) // только открытые
	if err != nil {
		return 0, err
	}
	var paths []string
	for _, r := range rows {
		if r.Kind == "task" {
			paths = append(paths, r.Dir+"/"+r.File)
		}
	}
	if len(paths) == 0 {
		return 0, nil
	}
	if _, err := s.Store.GetMember(ctx, slug, to); err != nil {
		return -1, nil
	}
	repo, err := s.Open(slug)
	if err != nil {
		return 0, err
	}
	tip, err := Tip(repo)
	if err != nil {
		return 0, err
	}
	if err := s.IndexTo(ctx, repo, slug, tip); err != nil {
		return 0, err
	}
	tree, err := TreeOf(repo, tip)
	if err != nil {
		return 0, err
	}
	changes := map[string][]byte{}
	for _, p := range paths {
		content, ok, err := FileContent(tree, p)
		if err != nil {
			return 0, err
		}
		if !ok {
			continue
		}
		changes[p] = nil
		changes["people/"+to+"/"+p[strings.LastIndexByte(p, '/')+1:]] = []byte(content)
	}
	h, err := Commit(repo, tip, changes, sig(), sig(), fmt.Sprintf("[aixchange] задачи %s передаёт %s", from, to))
	if err != nil {
		return 0, err
	}
	if err := s.IndexTo(context.WithoutCancel(ctx), repo, slug, h); err != nil {
		log.Printf("hub %s: задачи %s переданы, индекс отстал: %v", slug, from, err)
	}
	s.Notify(slug)
	return len(changes) / 2, nil
}
