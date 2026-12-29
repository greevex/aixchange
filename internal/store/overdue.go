package store

import (
	"context"
	"time"
)

// ListOverdue — открытые задачи, у которых срок прошёл и о которых ещё не сообщали. Срок-дата (YYYY-MM-DD)
// считается просроченным со следующего дня, срок со временем (RFC3339) — с этого момента.
func (s *Store) ListOverdue(ctx context.Context, now time.Time) ([]MessageRow, error) {
	day, ts := now.UTC().Format("2006-01-02"), now.UTC().Format(time.RFC3339)
	rows, err := s.rdb.QueryContext(ctx, `SELECT hub, file, dir, from_handle, from_project, to_label, kind, title, date, re, ref, secret, status, claimed_by, thread_root, trust, secret_flag, seq_created, seq_updated, commit_sha, due, attachments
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

// --- задачи без ответа -------------------------------------------------------------------------------

// HubEscalateDays — через сколько дней без ответа задача уходит владельцу проекта; 0 — выключено.
func (s *Store) HubEscalateDays(ctx context.Context, slug string) int {
	var n int
	_ = s.rdb.QueryRowContext(ctx, `SELECT escalate_days FROM hubs WHERE slug = ?`, slug).Scan(&n)
	return n
}

// SetHubEscalateDays включает или выключает (0) передачу задач без ответа.
func (s *Store) SetHubEscalateDays(ctx context.Context, slug string, days int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE hubs SET escalate_days = ? WHERE slug = ?`, days, slug)
	return err
}

// EscalatingHubs — хабы, где передача включена: хаб → дней.
func (s *Store) EscalatingHubs(ctx context.Context) (map[string]int, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT slug, escalate_days FROM hubs WHERE escalate_days > 0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var slug string
		var n int
		if err := rows.Scan(&slug, &n); err != nil {
			return nil, err
		}
		out[slug] = n
	}
	return out, rows.Err()
}

// ListUnanswered — открытые задачи проектам и их агентам, принятые больше days дней назад, которые никто не взял
// и на которые не ответил никто, кроме автора. Задача со сроком в будущем ждёт срока; уже переданные не повторяются.
func (s *Store) ListUnanswered(ctx context.Context, hub string, at time.Time, days int) ([]MessageRow, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT hub, file, dir, from_handle, from_project, to_label, kind, title, date, re, ref, secret, status, claimed_by, thread_root, trust, secret_flag, seq_created, seq_updated, commit_sha, due, attachments
		FROM messages m WHERE hub = ? AND kind = 'task' AND status = 'open' AND claimed_by = '' AND dir LIKE 'projects/%' AND received_at < ?
		AND (due = '' OR due < ?)
		AND NOT EXISTS (SELECT 1 FROM messages r WHERE r.hub = m.hub AND r.re = m.file AND r.from_handle <> m.from_handle)
		AND NOT EXISTS (SELECT 1 FROM escalations e WHERE e.hub = m.hub AND e.file = m.file)
		ORDER BY received_at LIMIT 100`, hub, at.AddDate(0, 0, -days).UTC().Format(time.RFC3339), at.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

// MarkEscalated запоминает, что задачу передали (to "" — некому).
func (s *Store) MarkEscalated(ctx context.Context, hub, file, to string) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO escalations (hub, file, to_handle, at) VALUES (?, ?, ?, ?)`, hub, file, to, now())
	return err
}

// EscalatedTo — задачи хаба, переданные человеку как оставшиеся без ответа.
func (s *Store) EscalatedTo(ctx context.Context, hub, handle string) (map[string]bool, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT file FROM escalations WHERE hub = ? AND to_handle = ?`, hub, handle)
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
