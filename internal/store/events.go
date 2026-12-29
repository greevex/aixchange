package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// ListRecentEvents — последние события хаба, новые сверху (лента).
func (s *Store) ListRecentEvents(ctx context.Context, hub string, limit int) ([]Event, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.rdb.QueryContext(ctx, `SELECT hub, seq, type, file, payload, commit_sha, created_at FROM events WHERE hub = ? ORDER BY seq DESC LIMIT ?`, hub, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.Hub, &e.Seq, &e.Type, &e.File, &e.Payload, &e.CommitSHA, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// AppendEvent пишет событие без коммита (эскалация, заморозка): seq хаба растёт, ожидающие просыпаются.
func (s *Store) AppendEvent(ctx context.Context, hub, typ, file, payload string) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var seq int64
	if err := tx.QueryRowContext(ctx, `UPDATE hubs SET seq = seq + 1 WHERE slug = ? RETURNING seq`, hub).Scan(&seq); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO events (hub, seq, type, file, payload, commit_sha, created_at) VALUES (?,?,?,?,?,?,?)`, hub, seq, typ, file, payload, "", now()); err != nil {
		return 0, err
	}
	return seq, tx.Commit()
}

// --- пересборка индекса -----------------------------------------------------------------------

// ServiceEvents — события хаба без коммита (участники, настройки, треды, одобрения, просрочки, бюджет) в порядке seq.
// В git их нет, поэтому пересборка индекса переносит их, а не стирает.
func (t *Tx) ServiceEvents(hub string) ([]Event, error) {
	rows, err := t.tx.QueryContext(t.ctx, `SELECT hub, seq, type, file, payload, commit_sha, created_at FROM events WHERE hub = ? AND commit_sha = '' ORDER BY seq`, hub)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.Hub, &e.Seq, &e.Type, &e.File, &e.Payload, &e.CommitSHA, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// RestoreEvent заново пишет перенесённое событие без коммита: новый seq хаба, прежние тип, файл, данные и время.
func (t *Tx) RestoreEvent(e Event) error {
	seq, err := t.NextSeq(e.Hub)
	if err != nil {
		return err
	}
	_, err = t.tx.ExecContext(t.ctx, `INSERT INTO events (hub, seq, type, file, payload, commit_sha, created_at) VALUES (?,?,?,?,?,'',?)`,
		e.Hub, seq, e.Type, e.File, e.Payload, e.CreatedAt)
	return err
}

// HubSeq — seq хаба внутри транзакции.
func (t *Tx) HubSeq(hub string) (int64, error) {
	var seq int64
	err := t.tx.QueryRowContext(t.ctx, `SELECT seq FROM hubs WHERE slug = ?`, hub).Scan(&seq)
	return seq, err
}

// StampEvents ставит время at событиям хаба с seq > after: при пересборке события коммита получают время коммита,
// а не время пересборки (иначе вся история попала бы в дайджест «за сегодня»).
func (t *Tx) StampEvents(hub string, after int64, at time.Time) error {
	_, err := t.tx.ExecContext(t.ctx, `UPDATE events SET created_at = ? WHERE hub = ? AND seq > ?`, at.UTC().Format(time.RFC3339), hub, after)
	return err
}

// SlotTimesFromEvents после пересборки возвращает слотам время появления паспорта (первое событие slot.added) вместо
// времени пересборки: по нему решается, кто читает секрет проекта (слот не позже секрета).
func (t *Tx) SlotTimesFromEvents(hub string) error {
	_, err := t.tx.ExecContext(t.ctx, `UPDATE slots SET created_at = COALESCE((SELECT MIN(e.created_at) FROM events e
		WHERE e.hub = slots.hub AND e.type = 'slot.added' AND e.file = 'projects/' || slots.project || '/' || slots.handle || '/README.md'), created_at)
		WHERE hub = ?`, hub)
	return err
}

// CountThread — писем в треде с корнем root (включая корень).
func (s *Store) CountThread(ctx context.Context, hub, root string) (int, error) {
	var n int
	err := s.rdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE hub = ? AND (thread_root = ? OR file = ?)`, hub, root, root).Scan(&n)
	return n, err
}

// Заморозки тредов живут отдельно от индекса (messages стирается при reindex).
const schemaFrozen = `
CREATE TABLE IF NOT EXISTS frozen_threads (hub TEXT NOT NULL, root TEXT NOT NULL, at TEXT NOT NULL, PRIMARY KEY (hub, root));
`

// ThreadFrozen — заморожен ли тред (по корневому письму).
func (s *Store) ThreadFrozen(ctx context.Context, hub, root string) (bool, error) {
	var n int
	err := s.rdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM frozen_threads WHERE hub = ? AND root = ?`, hub, root).Scan(&n)
	return n > 0, err
}

// SetThreadFrozen ставит или снимает заморозку треда.
func (s *Store) SetThreadFrozen(ctx context.Context, hub, root string, on bool) error {
	if on {
		_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO frozen_threads (hub, root, at) VALUES (?,?,?)`, hub, root, now())
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM frozen_threads WHERE hub = ? AND root = ?`, hub, root)
	return err
}

// AfterReindex — после пересборки индекса seq хаба начинается заново: курсоры исходящих вебхуков, Telegram,
// устройств и агентов встают на новый seq, иначе старые события ушли бы наружу второй раз, а курсор агента,
// оставшийся выше нового seq (назад он сам не ходит), прятал бы от него новые письма.
func (s *Store) AfterReindex(ctx context.Context, hub string, seq int64) error {
	for _, q := range []string{
		`UPDATE outhooks SET cursor = ?, fails = 0, next_at = '' WHERE hub = ?`,
		`UPDATE notify_cursors SET seq = ? WHERE hub = ?`,
		`UPDATE cursors_device SET last_seq = ? WHERE hub = ?`,
		`UPDATE cursors_slot SET last_seq = ? WHERE hub = ?`,
		`UPDATE told SET seq = ? WHERE hub = ?`,
	} {
		if _, err := s.db.ExecContext(ctx, q, seq, hub); err != nil {
			return err
		}
	}
	return nil
}

// --- подтверждение чужих задач ----------------------------------------------------------------

// HubApproval — включено ли в хабе одобрение чужих задач для всех.
func (s *Store) HubApproval(ctx context.Context, slug string) (bool, error) {
	var n int
	err := s.rdb.QueryRowContext(ctx, `SELECT approval FROM hubs WHERE slug = ?`, slug).Scan(&n)
	return n == 1, err
}

// SetHubApproval включает или выключает одобрение на весь хаб.
func (s *Store) SetHubApproval(ctx context.Context, slug string, on bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE hubs SET approval = ? WHERE slug = ?`, b2i(on), slug)
	return err
}

// MemberApproval — включил ли участник одобрение для своих агентов.
func (s *Store) MemberApproval(ctx context.Context, hub, handle string) (bool, error) {
	var n int
	err := s.rdb.QueryRowContext(ctx, `SELECT approval FROM memberships WHERE hub = ? AND handle = ? AND left_at IS NULL`, hub, handle).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return n == 1, err
}

// SetMemberApproval — личная настройка участника.
func (s *Store) SetMemberApproval(ctx context.Context, hub, handle string, on bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE memberships SET approval = ? WHERE hub = ? AND handle = ? AND left_at IS NULL`, b2i(on), hub, handle)
	return err
}

// Approve запоминает одобрение задачи участником.
func (s *Store) Approve(ctx context.Context, hub, file, handle string) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO approvals (hub, file, handle, at) VALUES (?,?,?,?)`, hub, file, handle, now())
	return err
}

// Approved — одобрил ли участник задачу.
func (s *Store) Approved(ctx context.Context, hub, file, handle string) (bool, error) {
	var n int
	err := s.rdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM approvals WHERE hub = ? AND file = ? AND handle = ?`, hub, file, handle).Scan(&n)
	return n > 0, err
}

// ApprovedSet — все одобренные участником файлы хаба.
func (s *Store) ApprovedSet(ctx context.Context, hub, handle string) (map[string]bool, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT file FROM approvals WHERE hub = ? AND handle = ?`, hub, handle)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			return nil, err
		}
		out[f] = true
	}
	return out, rows.Err()
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Stats — сводные счётчики сервиса (для /metrics).
type Stats struct {
	Hubs, Accounts, Messages, OpenTasks, Members, Secrets, TelegramChats int
	Webhooks, Outhooks, OuthooksDisabled, FrozenThreads                  int
}

// Stats считает сводку одним проходом по базе.
func (s *Store) Stats(ctx context.Context) (Stats, error) {
	var st Stats
	for _, q := range []struct {
		sql string
		dst *int
	}{
		{`SELECT COUNT(*) FROM hubs`, &st.Hubs},
		{`SELECT COUNT(*) FROM accounts WHERE disabled_at IS NULL`, &st.Accounts},
		{`SELECT COUNT(*) FROM messages`, &st.Messages},
		{`SELECT COUNT(*) FROM messages WHERE status = 'open' AND kind = 'task'`, &st.OpenTasks},
		{`SELECT COUNT(*) FROM memberships WHERE left_at IS NULL`, &st.Members},
		{`SELECT COUNT(*) FROM secrets WHERE revoked_at IS NULL AND length(ciphertext) > 0`, &st.Secrets},
		{`SELECT COUNT(*) FROM telegram_chats`, &st.TelegramChats},
		{`SELECT COUNT(*) FROM webhooks`, &st.Webhooks},
		{`SELECT COUNT(*) FROM outhooks`, &st.Outhooks},
		{`SELECT COUNT(*) FROM outhooks WHERE enabled = 0`, &st.OuthooksDisabled},
		{`SELECT COUNT(*) FROM frozen_threads`, &st.FrozenThreads},
	} {
		if err := s.rdb.QueryRowContext(ctx, q.sql).Scan(q.dst); err != nil {
			return st, err
		}
	}
	return st, nil
}
