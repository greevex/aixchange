package store

import (
	"context"
	"time"
)

// ListOverdue — открытые задачи, у которых срок прошёл и о которых ещё не сообщали. Срок-дата (YYYY-MM-DD)
// считается просроченным со следующего дня, срок со временем (RFC3339) — с этого момента.
func (s *Store) ListOverdue(ctx context.Context, now time.Time) ([]MessageRow, error) {
	day, ts := now.UTC().Format("2006-01-02"), now.UTC().Format(time.RFC3339)
	rows, err := s.db.QueryContext(ctx, `SELECT hub, file, dir, from_handle, from_project, to_label, kind, title, date, re, ref, secret, status, claimed_by, thread_root, trust, secret_flag, seq_created, seq_updated, commit_sha, due, attachments
		FROM messages m WHERE kind = 'task' AND status = 'open' AND due <> ''
		AND ((length(due) = 10 AND due < ?) OR (length(due) > 10 AND due < ?))
		AND NOT EXISTS (SELECT 1 FROM overdue_sent o WHERE o.hub = m.hub AND o.file = m.file)
		ORDER BY hub, due LIMIT 200`, day, ts)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

// MarkOverdue запоминает, что о просрочке сообщили (один раз на задачу; при reindex запись остаётся).
func (s *Store) MarkOverdue(ctx context.Context, hub, file string) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO overdue_sent (hub, file, at) VALUES (?, ?, ?)`, hub, file, now())
	return err
}
