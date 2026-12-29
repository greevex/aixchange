package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Исходящие вебхуки: события хаба уходят POST-ом в чужой URL с подписью; курсор по seq, повторы с
// нарастающей паузой, после пяти неудач подряд вебхук выключается.
const schemaOuthooks = `
CREATE TABLE IF NOT EXISTS outhooks (
  id TEXT PRIMARY KEY, hub TEXT NOT NULL, url TEXT NOT NULL, secret TEXT NOT NULL, events TEXT NOT NULL DEFAULT '*',
  name TEXT NOT NULL DEFAULT '', created_by TEXT NOT NULL, created_at TEXT NOT NULL,
  cursor INTEGER NOT NULL DEFAULT 0, enabled INTEGER NOT NULL DEFAULT 1, fails INTEGER NOT NULL DEFAULT 0,
  next_at TEXT NOT NULL DEFAULT '', last_at TEXT NOT NULL DEFAULT '', last_status INTEGER NOT NULL DEFAULT 0,
  last_error TEXT NOT NULL DEFAULT '', sent INTEGER NOT NULL DEFAULT 0);
`

// Outhook — исходящий вебхук хаба.
type Outhook struct {
	ID, Hub, URL, Secret, Events, Name, CreatedBy, CreatedAt string
	Cursor                                                   int64
	Enabled                                                  bool
	Fails, LastStatus, Sent                                  int
	NextAt, LastAt, LastError                                string
}

// Wants — подходит ли событие фильтру: «*», список через запятую, в списке допустим префикс «member.*».
func (o *Outhook) Wants(typ string) bool {
	if o.Events == "" || o.Events == "*" {
		return true
	}
	for _, e := range strings.Split(o.Events, ",") {
		e = strings.TrimSpace(e)
		if e == typ || (strings.HasSuffix(e, ".*") && strings.HasPrefix(typ, strings.TrimSuffix(e, "*"))) {
			return true
		}
	}
	return false
}

// CreateOuthook заводит вебхук; cursor — текущий seq хаба, чтобы старые события не пересылать.
func (s *Store) CreateOuthook(ctx context.Context, hub, url, events, name, createdBy string, cursor int64) (*Outhook, error) {
	if events == "" {
		events = "*"
	}
	o := &Outhook{ID: randomID("o_", 8), Hub: hub, URL: url, Secret: randomID("", 16), Events: events, Name: name, CreatedBy: createdBy, CreatedAt: now(), Cursor: cursor, Enabled: true}
	_, err := s.db.ExecContext(ctx, `INSERT INTO outhooks (id, hub, url, secret, events, name, created_by, created_at, cursor) VALUES (?,?,?,?,?,?,?,?,?)`,
		o.ID, o.Hub, o.URL, o.Secret, o.Events, o.Name, o.CreatedBy, o.CreatedAt, o.Cursor)
	return o, err
}

const outhookCols = `id, hub, url, secret, events, name, created_by, created_at, cursor, enabled, fails, next_at, last_at, last_status, last_error, sent`

func scanOuthook(sc interface{ Scan(...any) error }) (*Outhook, error) {
	o := &Outhook{}
	var en int
	if err := sc.Scan(&o.ID, &o.Hub, &o.URL, &o.Secret, &o.Events, &o.Name, &o.CreatedBy, &o.CreatedAt, &o.Cursor, &en, &o.Fails, &o.NextAt, &o.LastAt, &o.LastStatus, &o.LastError, &o.Sent); err != nil {
		return nil, err
	}
	o.Enabled = en == 1
	return o, nil
}

// GetOuthook — вебхук по id (nil, если нет).
func (s *Store) GetOuthook(ctx context.Context, id string) (*Outhook, error) {
	o, err := scanOuthook(s.rdb.QueryRowContext(ctx, `SELECT `+outhookCols+` FROM outhooks WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return o, err
}

func (s *Store) queryOuthooks(ctx context.Context, where string, args ...any) ([]Outhook, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT `+outhookCols+` FROM outhooks `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Outhook
	for rows.Next() {
		o, err := scanOuthook(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *o)
	}
	return out, rows.Err()
}

// ListOuthooks — вебхуки хаба.
func (s *Store) ListOuthooks(ctx context.Context, hub string) ([]Outhook, error) {
	return s.queryOuthooks(ctx, `WHERE hub = ? ORDER BY created_at`, hub)
}

// ListOuthooksDue — включённые вебхуки, которым пора доставлять (пауза после неудачи прошла).
func (s *Store) ListOuthooksDue(ctx context.Context, at time.Time) ([]Outhook, error) {
	return s.queryOuthooks(ctx, `WHERE enabled = 1 AND (next_at = '' OR next_at <= ?) ORDER BY created_at`, at.UTC().Format(time.RFC3339))
}

// DeleteOuthook удаляет вебхук хаба.
func (s *Store) DeleteOuthook(ctx context.Context, hub, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM outhooks WHERE id = ? AND hub = ?`, id, hub)
	return err
}

// EnableOuthook включает вебхук снова: счётчик неудач обнуляется, курсор — на текущий seq хаба.
func (s *Store) EnableOuthook(ctx context.Context, hub, id string, cursor int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE outhooks SET enabled = 1, fails = 0, next_at = '', last_error = '', cursor = ? WHERE id = ? AND hub = ?`, cursor, id, hub)
	return err
}

// OuthookDelivered отмечает удачную доставку: курсор вперёд, неудачи обнулены.
func (s *Store) OuthookDelivered(ctx context.Context, id string, cursor int64, status int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE outhooks SET cursor = ?, fails = 0, next_at = '', last_at = ?, last_status = ?, last_error = '', sent = sent + 1 WHERE id = ?`, cursor, now(), status, id)
	return err
}

// OuthookFailed отмечает неудачу: пауза до nextAt; enabled=false — вебхук выключен.
func (s *Store) OuthookFailed(ctx context.Context, id string, fails int, nextAt time.Time, status int, errText string, enabled bool) error {
	en := 0
	if enabled {
		en = 1
	}
	if len(errText) > 300 {
		errText = errText[:300]
	}
	_, err := s.db.ExecContext(ctx, `UPDATE outhooks SET fails = ?, next_at = ?, last_at = ?, last_status = ?, last_error = ?, enabled = ? WHERE id = ?`,
		fails, nextAt.UTC().Format(time.RFC3339), now(), status, errText, en, id)
	return err
}

// OuthookCursor двигает курсор без доставки (событие не подошло фильтру).
func (s *Store) OuthookCursor(ctx context.Context, id string, cursor int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE outhooks SET cursor = ? WHERE id = ? AND cursor < ?`, cursor, id, cursor)
	return err
}
