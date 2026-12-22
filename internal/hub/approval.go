package hub

import (
	"context"
	"encoding/json"

	"github.com/greevex/aixchange/internal/store"
)

// Подтверждение чужих задач: если у хаба или у участника включено approval, задача от другого человека
// становится видна его агентам (API, MCP, axc) и берётся ими только после одобрения человеком — с сайта
// или из Telegram. Люди (веб, Telegram) видят такие задачи с пометкой «на одобрение».

// Agent — токен устройства или бота (агент), а не человек в вебе или Telegram.
func (id Identity) Agent() bool { return id.Kind == "device" || id.Kind == "bot" }

// ApprovalOn — требуется ли участнику handle одобрять чужие задачи (настройка хаба или его собственная).
func (s *Service) ApprovalOn(ctx context.Context, slug, handle string) bool {
	if s.Org(ctx).ApproveAll && slug != PersonalHub(handle) {
		return true
	}
	if on, _ := s.Store.HubApproval(ctx, slug); on {
		return true
	}
	on, _ := s.Store.MemberApproval(ctx, slug, handle)
	return on
}

// NeedsApproval — ждёт ли задача row одобрения участником handle: открытая задача от другого человека
// при включённом approval, ещё не одобренная им.
func (s *Service) NeedsApproval(ctx context.Context, slug, handle string, row *store.MessageRow) bool {
	if row == nil || row.Kind != "task" || row.Status != "open" || row.FromHandle == handle {
		return false
	}
	if !s.ApprovalOn(ctx, slug, handle) {
		return false
	}
	ok, _ := s.Store.Approved(ctx, slug, row.File, handle)
	return !ok
}

// PendingSet — файлы открытых чужих задач хаба, которые ждут одобрения участником handle (для веба).
func (s *Service) PendingSet(ctx context.Context, slug, handle string, rows []store.MessageRow) map[string]bool {
	if !s.ApprovalOn(ctx, slug, handle) {
		return nil
	}
	approved, _ := s.Store.ApprovedSet(ctx, slug, handle)
	out := map[string]bool{}
	for i := range rows {
		r := &rows[i]
		if r.Kind == "task" && r.Status == "open" && r.FromHandle != handle && !approved[r.File] {
			out[r.File] = true
		}
	}
	return out
}

// Approve — человек одобряет задачу для своих агентов: запись, событие task.approved, сигнал ожидающим.
func (s *Service) Approve(ctx context.Context, slug string, id Identity, file string) error {
	if id.Agent() {
		return &RuleError{Rule: "R7", Msg: "одобрить задачу может только человек — на сайте или в Telegram (/approve)"}
	}
	row, err := s.Store.GetMessage(ctx, slug, file)
	if err != nil {
		return err
	}
	if row == nil {
		return &RuleError{Rule: "R3", Msg: "нет файла " + file}
	}
	if err := s.Store.Approve(ctx, slug, file, id.Handle); err != nil {
		return err
	}
	payload, _ := json.Marshal(map[string]string{"by": id.Handle, "title": row.Title, "from": row.FromHandle})
	if seq, err := s.Store.AppendEvent(ctx, slug, "task.approved", file, string(payload)); err == nil {
		// одобренная задача для агентов — новая: без отметки seq её не показали бы ни wait, ни хук
		_ = s.Store.TouchSeq(ctx, slug, file, seq)
		s.Notify(slug)
	}
	return nil
}

// approvalLookup — проверка для валидатора: нужна ли участнику handle отметка на задаче file.
type approvalLookup struct {
	ctx    context.Context
	s      *Service
	slug   string
	handle string
}

func (l approvalLookup) NeedsApproval(file string) bool {
	row, err := l.s.Store.GetMessage(l.ctx, l.slug, file)
	if err != nil {
		return false
	}
	return l.s.NeedsApproval(l.ctx, l.slug, l.handle, row)
}
