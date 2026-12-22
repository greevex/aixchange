package hub

import (
	"context"
	"fmt"
	"log"
	"strings"

	"github.com/greevex/aixchange/internal/store"
)

// SyncGroups приводит участие человека в хабах к его группам: добавляет в положенные хабы, меняет роль, убирает
// оттуда, куда он попал только через группу. Кого позвали лично, того группа не трогает: ни роль, ни участие.
// Возвращает, сколько хабов добавлено и убрано. Сбой одного хаба остальным не мешает.
func (s *Service) SyncGroups(ctx context.Context, handle string) (added, removed int) {
	want, err := s.Store.GroupHubsOf(ctx, handle)
	if acc, aerr := s.Store.GetAccountInfo(ctx, handle); aerr != nil || acc.Disabled {
		want = nil // отключённому хабы не положены; приостановленный до входа через SSO их не теряет
	}
	var have map[string]string
	if err == nil {
		have, err = s.Store.ViaGroup(ctx, handle)
	}
	if err != nil {
		log.Printf("группы %s: %v", handle, err)
		return 0, 0
	}
	fail := func(slug string, err error) { log.Printf("группы: %s в хабе %s: %v", handle, slug, err) }
	for slug, role := range want {
		if cur, ok := have[slug]; ok {
			if cur != role && cur != "owner" {
				if err := s.Store.SetMemberRole(ctx, slug, handle, role); err != nil {
					fail(slug, err)
					continue
				}
				s.Audit(ctx, slug, "member.role", map[string]string{"by": "группа", "who": handle, "role": role})
			}
			continue
		}
		if _, err := s.Store.GetMember(ctx, slug, handle); err == nil {
			continue // уже участник сам по себе
		}
		if err := s.addMember(ctx, slug, handle, role, false); err != nil {
			fail(slug, err)
			continue
		}
		if err := s.Store.SetMemberVia(ctx, slug, handle, "group"); err != nil {
			fail(slug, err)
		}
		added++
	}
	for slug, role := range have {
		if _, ok := want[slug]; ok || role == "owner" { // владельцем стал позже — хаб без него не останется
			continue
		}
		if err := s.RemoveMember(ctx, slug, handle); err != nil {
			fail(slug, err)
			continue
		}
		s.Audit(ctx, slug, "member.removed", map[string]string{"by": "группа", "who": handle})
		removed++
	}
	return added, removed
}

// syncGroupMembers пересчитывает участие людей.
func (s *Service) syncGroupMembers(ctx context.Context, handles []string) (added, removed int) {
	for _, h := range handles {
		a, r := s.SyncGroups(ctx, h)
		added, removed = added+a, removed+r
	}
	return added, removed
}

func groupHandles(g *store.Group) []string {
	var out []string
	for _, m := range g.Members {
		out = append(out, m.Handle)
	}
	return out
}

func (s *Service) group(ctx context.Context, name string) (*store.Group, error) {
	g, err := s.Store.GetGroup(ctx, name)
	if err == nil && g == nil {
		err = fmt.Errorf("группы «%s» нет", name)
	}
	return g, err
}

// SaveGroup создаёт группу или меняет название и имя в SSO.
func (s *Service) SaveGroup(ctx context.Context, name, title, ssoName string) error {
	name = strings.ToLower(strings.TrimSpace(name))
	if !ValidProject(name) {
		return fmt.Errorf("имя группы: латиница в нижнем регистре, цифры, точка, дефис (backend, sales)")
	}
	clean := func(v string) string { return strings.Join(strings.Fields(v), " ") }
	if err := s.Store.PutGroup(ctx, name, clean(title), strings.TrimSpace(ssoName)); err != nil {
		return err
	}
	s.Record(ctx, "group.update", name, "", "«"+clean(title)+"», в SSO «"+strings.TrimSpace(ssoName)+"»")
	return nil
}

// DeleteGroup удаляет группу; её люди выходят из хабов, где были только через неё.
func (s *Service) DeleteGroup(ctx context.Context, name string) (removed int, err error) {
	g, err := s.group(ctx, name)
	if err != nil {
		return 0, err
	}
	if err := s.Store.DeleteGroup(ctx, name); err != nil {
		return 0, err
	}
	_, removed = s.syncGroupMembers(ctx, groupHandles(g))
	s.Record(ctx, "group.delete", name, "", fmt.Sprintf("людей %d, участий снято %d", len(g.Members), removed))
	return removed, nil
}

// SetGroupMember добавляет человека в группу или убирает (in = false).
func (s *Service) SetGroupMember(ctx context.Context, name, handle string, in bool) error {
	if _, err := s.group(ctx, name); err != nil {
		return err
	}
	handle = s.canonical(ctx, handle)
	if in {
		if err := s.livePerson(ctx, handle); err != nil {
			return err
		}
		if err := s.Store.AddGroupMember(ctx, name, handle, store.SourceManual); err != nil {
			return err
		}
	} else if err := s.Store.RemoveGroupMember(ctx, name, handle, ""); err != nil {
		return err
	}
	a, r := s.SyncGroups(ctx, handle)
	s.Record(ctx, map[bool]string{true: "group.join", false: "group.leave"}[in], handle, "", fmt.Sprintf("%s: хабов +%d −%d", name, a, r))
	return nil
}

// SetGroupHub даёт группе хаб с ролью member или admin; role "" — забирает.
func (s *Service) SetGroupHub(ctx context.Context, name, slug, role string) (added, removed int, err error) {
	g, err := s.group(ctx, name)
	if err != nil {
		return 0, 0, err
	}
	if role != "" && role != "member" && role != "admin" {
		return 0, 0, fmt.Errorf("роль — member или admin")
	}
	h, err := s.Store.GetHub(ctx, slug)
	if err != nil {
		return 0, 0, fmt.Errorf("хаба «%s» нет", slug)
	}
	if h.Kind == store.KindDirect {
		return 0, 0, s.notDirect(ctx, slug, "группе её не дать")
	}
	if owner, _ := s.Store.HubOwner(ctx, slug); role != "" && owner != "" && slug == PersonalHub(owner) {
		return 0, 0, fmt.Errorf("%s — личный хаб %s: группе его не дать", slug, owner)
	}
	if err := s.Store.SetGroupHub(ctx, name, slug, role); err != nil {
		return 0, 0, err
	}
	added, removed = s.syncGroupMembers(ctx, groupHandles(g))
	s.Record(ctx, "group.hub", name, slug, fmt.Sprintf("роль %s; участий +%d −%d", orDash(role), added, removed))
	return added, removed, nil
}
