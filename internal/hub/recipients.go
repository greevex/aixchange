package hub

import (
	"context"

	"github.com/greevex/aixchange/internal/store"
)

// Recipients — кому из людей пришло письмо (кроме отправителя). Только живые участники хаба: слот и каталог человека
// переживают его уход, членство — нет.
func (s *Service) Recipients(ctx context.Context, m *store.MessageRow) []string {
	loc, ok := ParsePath(m.Dir + "/" + m.File)
	if !ok {
		return nil
	}
	members, err := s.Store.ListMembers(ctx, m.Hub)
	if err != nil {
		return nil
	}
	live := map[string]bool{}
	for _, mem := range members {
		live[mem.Handle] = true
	}
	var out []string
	switch loc.Kind {
	case DirPerson, DirAgent:
		out = []string{loc.User}
	case DirProject:
		slots, _ := s.Store.ListSlots(ctx, m.Hub, "")
		for _, sl := range slots {
			if sl.Project == loc.Project {
				out = append(out, sl.Handle)
			}
		}
	case DirAll:
		for _, mem := range members {
			out = append(out, mem.Handle)
		}
	}
	seen := map[string]bool{m.FromHandle: true}
	var uniq []string
	for _, h := range out {
		if !seen[h] && live[h] {
			seen[h] = true
			uniq = append(uniq, h)
		}
	}
	return uniq
}

// IsRecipient — пришло ли письмо этому человеку.
func (s *Service) IsRecipient(ctx context.Context, m *store.MessageRow, handle string) bool {
	for _, h := range s.Recipients(ctx, m) {
		if h == handle {
			return true
		}
	}
	return false
}
