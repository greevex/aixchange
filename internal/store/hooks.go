package store

import (
	"context"
	"database/sql"
	"errors"
)

// Вебхуки: внешний сервис (Jira, GitHub, скрипт) пишет в хаб письмом от имени участника-бота.
const schemaHooks = `
CREATE TABLE IF NOT EXISTS webhooks (
  id TEXT PRIMARY KEY, hub TEXT NOT NULL, bot TEXT NOT NULL, to_addr TEXT NOT NULL, kind TEXT NOT NULL DEFAULT 'note',
  name TEXT NOT NULL DEFAULT '', secret TEXT NOT NULL, created_by TEXT NOT NULL, created_at TEXT NOT NULL,
  calls INTEGER NOT NULL DEFAULT 0, last_at TEXT NOT NULL DEFAULT '');
`

// Hook — вебхук хаба.
type Hook struct {
	ID, Hub, Bot, To, Kind, Name, Secret, CreatedBy, CreatedAt, LastAt string
	Calls                                                              int
	LastError                                                          string // последний отказ сервера (пусто после удачного вызова)
}

// CreateHook заводит вебхук и возвращает его (id и секрет случайные).
func (s *Store) CreateHook(ctx context.Context, hub, bot, to, kind, name, createdBy string) (*Hook, error) {
	h := &Hook{ID: randomID("h_", 8), Hub: hub, Bot: bot, To: to, Kind: kind, Name: name, Secret: randomID("", 16), CreatedBy: createdBy, CreatedAt: now()}
	_, err := s.db.ExecContext(ctx, `INSERT INTO webhooks (id, hub, bot, to_addr, kind, name, secret, created_by, created_at) VALUES (?,?,?,?,?,?,?,?,?)`,
		h.ID, h.Hub, h.Bot, h.To, h.Kind, h.Name, h.Secret, h.CreatedBy, h.CreatedAt)
	return h, err
}

const hookCols = `id, hub, bot, to_addr, kind, name, secret, created_by, created_at, calls, last_at, last_error`

func scanHook(sc interface{ Scan(...any) error }) (*Hook, error) {
	h := &Hook{}
	if err := sc.Scan(&h.ID, &h.Hub, &h.Bot, &h.To, &h.Kind, &h.Name, &h.Secret, &h.CreatedBy, &h.CreatedAt, &h.Calls, &h.LastAt, &h.LastError); err != nil {
		return nil, err
	}
	return h, nil
}

// GetHook — вебхук по id (nil, если нет).
func (s *Store) GetHook(ctx context.Context, id string) (*Hook, error) {
	h, err := scanHook(s.rdb.QueryRowContext(ctx, `SELECT `+hookCols+` FROM webhooks WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return h, err
}

// ListHooks — вебхуки хаба.
func (s *Store) ListHooks(ctx context.Context, hub string) ([]Hook, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT `+hookCols+` FROM webhooks WHERE hub = ? ORDER BY created_at`, hub)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Hook
	for rows.Next() {
		h, err := scanHook(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *h)
	}
	return out, rows.Err()
}

// ListHooksByBot — вебхуки, пишущие от имени бота (во всех хабах).
func (s *Store) ListHooksByBot(ctx context.Context, bot string) ([]Hook, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT `+hookCols+` FROM webhooks WHERE bot = ? ORDER BY created_at`, bot)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Hook
	for rows.Next() {
		h, err := scanHook(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *h)
	}
	return out, rows.Err()
}

// DeleteHooksByBot удаляет все вебхуки бота (при удалении бота).
func (s *Store) DeleteHooksByBot(ctx context.Context, bot string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM webhooks WHERE bot = ?`, bot)
	return err
}

// DeleteHook удаляет вебхук хаба.
func (s *Store) DeleteHook(ctx context.Context, hub, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM webhooks WHERE id = ? AND hub = ?`, id, hub)
	return err
}

// TouchHook считает вызов.
func (s *Store) TouchHook(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE webhooks SET calls = calls + 1, last_at = ?, last_error = '' WHERE id = ?`, now(), id)
	return err
}

// HookFailed запоминает отказ (лимит, квота, правило) — админ увидит его в настройках хаба.
func (s *Store) HookFailed(ctx context.Context, id, errText string) error {
	if len(errText) > 300 {
		errText = errText[:300]
	}
	_, err := s.db.ExecContext(ctx, `UPDATE webhooks SET last_at = ?, last_error = ? WHERE id = ?`, now(), errText, id)
	return err
}
