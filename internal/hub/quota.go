package hub

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/greevex/aixchange/internal/store"
)

// ErrQuota — превышение лимита (набор лимитов аккаунта).
type ErrQuota struct{ Msg string }

func (e *ErrQuota) Error() string { return e.Msg }

func quota(format string, a ...any) error { return &ErrQuota{Msg: fmt.Sprintf(format, a...)} }

// PlanOf — набор лимитов аккаунта.
func (s *Service) PlanOf(ctx context.Context, handle string) (*store.Plan, error) {
	acc, err := s.Store.GetAccountInfo(ctx, handle)
	if err != nil {
		return s.Store.GetPlan(ctx, "free")
	}
	return s.Store.GetPlan(ctx, acc.Plan)
}

// HubPlan — набор лимитов владельца хаба (лимиты хаба считаются по владельцу).
func (s *Service) HubPlan(ctx context.Context, slug string) (*store.Plan, string, error) {
	owner, err := s.Store.HubOwner(ctx, slug)
	if err != nil {
		p, err := s.Store.GetPlan(ctx, "free")
		return p, "", err
	}
	p, err := s.PlanOf(ctx, owner)
	return p, owner, err
}

// policyFor — политика приёма для хаба: секреты, лимиты проектов/слотов/писем/размера.
func (s *Service) policyFor(ctx context.Context, slug, sender string) (Policy, error) {
	pol := DefaultPolicy()
	hubRec, err := s.Store.GetHub(ctx, slug)
	if err != nil {
		return pol, err
	}
	pol.SecretsPolicy = stricterSecrets(hubRec.SecretsPolicy, s.Org(ctx).SecretsPolicy)
	pol.ThreadLimit = hubRec.ThreadLimit
	pol.Rewritten = hubRec.Epoch > 1
	pol.Threads = threadLookup{ctx: ctx, s: s, slug: slug}
	pol.Letters = letterLookup{ctx: ctx, s: s, slug: slug}
	if sender != "" {
		pol.Approvals = approvalLookup{ctx: ctx, s: s, slug: slug, handle: sender}
		pol.Agents = agentGate{ctx: ctx, s: s, handle: sender}
		pol.DailyBudget = hubRec.DailyBudget
		if pol.DailyBudget > 0 {
			pol.SentToday, _ = s.Store.CountMessagesDay(ctx, slug, sender)
		}
	}
	plan, _, err := s.HubPlan(ctx, slug)
	if err != nil {
		return pol, err
	}
	pol.MaxProjects, pol.MaxSlots = plan.Projects, plan.Slots
	if hubRec.Kind == store.KindDirect { // владельца нет: агенты двоих людей ничьими лимитами не ограничены
		pol.MaxProjects, pol.MaxSlots = 0, 0
	}
	pol.MaxRepoBytes = int64(plan.RepoMB) << 20
	if sender != "" {
		sp, err := s.PlanOf(ctx, sender)
		if err != nil {
			return pol, err
		}
		if sp.MessagesMonth > 0 {
			used, err := s.Store.CountMessagesMonth(ctx, sender)
			if err != nil {
				return pol, err
			}
			pol.MessagesLeft = sp.MessagesMonth - used
			if pol.MessagesLeft < 0 {
				pol.MessagesLeft = 0
			}
		} else {
			pol.MessagesLeft = -1
		}
	} else {
		pol.MessagesLeft = -1
	}
	return pol, nil
}

// CheckHubQuota — можно ли аккаунту завести ещё один хаб.
func (s *Service) CheckHubQuota(ctx context.Context, owner string) error {
	plan, err := s.PlanOf(ctx, owner)
	if err != nil {
		return err
	}
	if plan.Hubs == 0 {
		return nil
	}
	n, err := s.Store.CountHubsOwned(ctx, owner)
	if err != nil {
		return err
	}
	if n >= plan.Hubs {
		return quota("лимит «%s»: %d хабов", plan.Title, plan.Hubs)
	}
	return nil
}

// CheckMemberQuota — можно ли добавить участника в хаб.
func (s *Service) CheckMemberQuota(ctx context.Context, slug string) error {
	plan, _, err := s.HubPlan(ctx, slug)
	if err != nil {
		return err
	}
	if plan.Members == 0 {
		return nil
	}
	n, err := s.Store.CountMembers(ctx, slug)
	if err != nil {
		return err
	}
	if n >= plan.Members {
		return quota("лимит «%s»: %d участников в хабе", plan.Title, plan.Members)
	}
	return nil
}

// CheckInviteQuota — может ли аккаунт создать ещё одно приглашение.
func (s *Service) CheckInviteQuota(ctx context.Context, handle string) error {
	acc, err := s.Store.GetAccountInfo(ctx, handle)
	if err != nil {
		return err
	}
	if acc.IsAdmin {
		return nil
	}
	limit := acc.InviteQuota
	if limit < 0 {
		plan, err := s.Store.GetPlan(ctx, acc.Plan)
		if err != nil {
			return err
		}
		limit = plan.Invites
	}
	if limit == 0 {
		return nil
	}
	n, err := s.Store.CountInvitesBy(ctx, handle)
	if err != nil {
		return err
	}
	if n >= limit {
		return quota("приглашения закончились: %d из %d", n, limit)
	}
	return nil
}

// InviteQuota — сколько приглашений у аккаунта: использовано и лимит (0 = без лимита).
func (s *Service) InviteQuota(ctx context.Context, handle string) (used, limit int) {
	acc, err := s.Store.GetAccountInfo(ctx, handle)
	if err != nil {
		return 0, 0
	}
	limit = acc.InviteQuota
	if limit < 0 {
		if plan, err := s.Store.GetPlan(ctx, acc.Plan); err == nil {
			limit = plan.Invites
		}
	}
	if acc.IsAdmin {
		limit = 0
	}
	used, _ = s.Store.CountInvitesBy(ctx, handle)
	return used, limit
}

// repoSizeTTL — сколько живёт посчитанный размер хаба для записи писем (letterRepoSize); запись крупнее
// smallWrite (вложения через API, сайт и Telegram) считает размер точно.
const (
	repoSizeTTL = time.Minute
	smallWrite  = 256 << 10
)

type sizeEntry struct {
	bytes int64
	at    time.Time
}

// letterRepoSize — размер хаба для квоты при записи письма: посчитанный не дольше repoSizeTTL назад. Обход
// каталога стоит O(файлов), а до repack каждое письмо добавляет несколько loose-объектов: на каждой записи он
// занимал бы больше времени, чем она сама. Письмо мало, минутная неточность квоте не мешает; push и вложения
// бывают большими и считают размер точно (RepoSize).
func (s *Service) letterRepoSize(slug string, changes map[string][]byte) int64 {
	n := 0
	for _, b := range changes {
		n += len(b)
	}
	if n > smallWrite {
		return s.RepoSize(slug)
	}
	if e, ok := s.sizes.Load(slug); ok && time.Since(e.(sizeEntry).at) < repoSizeTTL {
		return e.(sizeEntry).bytes
	}
	return s.RepoSize(slug)
}

// RepoSize — размер репозитория хаба на диске, посчитанный сейчас, вместе с карантином push. Для писем
// запоминается без карантина: отклонённый push его сотрёт, и письма не должны ждать минуту. Недописанный pack
// упаковки (repack.go) не считается вовсе: он заменит прежние, а не добавится к ним;
// так же и loose-копии упакованного, которые она ещё не успела удалить. Вызывать под Lock: подсчёт без замка может
// застать подмену pack, и завышенный размер, запомненный для писем, закрыл бы им хаб. Без замка — HubSize.
func (s *Service) RepoSize(slug string) int64 {
	total, incoming := s.diskSize(slug)
	s.sizes.Store(slug, sizeEntry{total - incoming, time.Now()})
	return total
}

// HubSize — размер хаба для показа на сайте: без замка хаба, поэтому для квоты не запоминается.
func (s *Service) HubSize(slug string) int64 {
	total, _ := s.diskSize(slug)
	return total
}

// diskSize обходит каталог хаба: total — размер вместе с карантином push, incoming — сам карантин.
func (s *Service) diskSize(slug string) (total, incoming int64) {
	quarantine := filepath.Join(s.RepoPath(slug), "objects", incomingPrefix)
	_ = filepath.Walk(s.RepoPath(slug), func(path string, info os.FileInfo, err error) error {
		if err == nil && info.IsDir() && strings.HasPrefix(info.Name(), repackPrefix) {
			return filepath.SkipDir
		}
		if err == nil && !info.IsDir() {
			total += info.Size()
			if strings.HasPrefix(path, quarantine) {
				incoming += info.Size()
			}
		}
		return nil
	})
	if n, ok := s.copies.Load(slug); ok {
		total -= n.(int64)
	}
	return total, incoming
}

// letterLookup — есть ли в индексе хаба письмо с таким именем (для правила уникальности имени).
type letterLookup struct {
	ctx  context.Context
	s    *Service
	slug string
}

func (l letterLookup) LetterExists(file string) bool {
	row, err := l.s.Store.GetMessage(l.ctx, l.slug, file)
	return err == nil && row != nil
}
