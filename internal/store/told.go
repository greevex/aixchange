package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Что человеку уже сказали. Курсор агента (cursors_slot) отвечает за «показано этому агенту», а здесь — за
// человека целиком: письмо лично ему или его агенту в другом проекте называет одна сессия, остальные молчат.
//
// told — до какого seq хаба человеку сообщили (в любой сессии, на любом устройстве);
// reminded — когда в последний раз напоминали об открытых задачах (project = `”` — задачи человека и общие);
// hints — подсказки, которые показывают один раз в жизни.
const schemaTold = `
CREATE TABLE IF NOT EXISTS told (
  handle TEXT NOT NULL, hub TEXT NOT NULL, seq INTEGER NOT NULL DEFAULT 0, PRIMARY KEY (handle, hub));
CREATE TABLE IF NOT EXISTS reminded (
  handle TEXT NOT NULL, hub TEXT NOT NULL, project TEXT NOT NULL DEFAULT '', at TEXT NOT NULL, PRIMARY KEY (handle, hub, project));
CREATE TABLE IF NOT EXISTS hints (
  handle TEXT NOT NULL, key TEXT NOT NULL, at TEXT NOT NULL, PRIMARY KEY (handle, key));
`

// WatchSlot — «проект» курсора уведомлений устройства (axc watch): имя проекта таким не бывает, поэтому с
// курсорами агентов он не пересекается, а чистится и переставляется вместе с ними.
const WatchSlot = "~watch"

// Told — до какого seq хаба человеку уже сообщили о письмах. Отметки ещё нет — берётся самый дальний курсор его
// агентов: что показала хоть одна сессия до появления отметки, второй раз новостью не станет.
func (s *Store) Told(ctx context.Context, handle, hub string) (int64, error) {
	var seq int64
	err := s.rdb.QueryRowContext(ctx, `SELECT seq FROM told WHERE handle = ? AND hub = ?`, handle, hub).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		err = s.rdb.QueryRowContext(ctx, `SELECT COALESCE(MAX(c.last_seq), 0) FROM cursors_slot c JOIN tokens t ON t.id = c.device
			WHERE t.handle = ? AND c.hub = ? AND c.project != ?`, handle, hub, WatchSlot).Scan(&seq)
	}
	return seq, err
}

// SetTold двигает отметку вперёд (назад она не ходит).
func (s *Store) SetTold(ctx context.Context, handle, hub string, seq int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO told (handle, hub, seq) VALUES (?,?,?)
		ON CONFLICT(handle, hub) DO UPDATE SET seq = MAX(seq, excluded.seq)`, handle, hub, seq)
	return err
}

// Reminded — когда напоминали об открытых задачах; ok = false — ещё ни разу.
func (s *Store) Reminded(ctx context.Context, handle, hub, project string) (at time.Time, ok bool) {
	var v string
	if err := s.rdb.QueryRowContext(ctx, `SELECT at FROM reminded WHERE handle = ? AND hub = ? AND project = ?`, handle, hub, project).Scan(&v); err != nil {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339, v)
	return at, err == nil
}

// SetReminded запоминает время напоминания.
func (s *Store) SetReminded(ctx context.Context, handle, hub, project string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO reminded (handle, hub, project, at) VALUES (?,?,?,?)
		ON CONFLICT(handle, hub, project) DO UPDATE SET at = excluded.at`, handle, hub, project, at.UTC().Format(time.RFC3339))
	return err
}

// FirstHint — первый ли раз человеку показывают подсказку key; отметка ставится сразу.
func (s *Store) FirstHint(ctx context.Context, handle, key string) bool {
	res, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO hints (handle, key, at) VALUES (?,?,?)`, handle, key, now())
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

// HasSlotCursor — есть ли у устройства курсор в хабе для этого агента (или уведомлений).
func (s *Store) HasSlotCursor(ctx context.Context, device, hub, project string) bool {
	var n int
	_ = s.rdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM cursors_slot WHERE device = ? AND hub = ? AND project = ?`, device, hub, project).Scan(&n)
	return n > 0
}

// CopyCursors переносит курсоры прежнего токена на новый: повторное подключение того же устройства не делает
// старые письма новыми.
func (s *Store) CopyCursors(ctx context.Context, from, to string) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO cursors_slot (device, hub, project, last_seq)
		SELECT ?, hub, project, last_seq FROM cursors_slot WHERE device = ?`, to, from)
	return err
}
