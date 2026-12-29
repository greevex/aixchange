package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Ссылки входа: одноразовые коды, по которым человек попадает в свой аккаунт без токена.
// Виды: admin — выписал администратор сервиса, mail — ушла письмом восстановления,
// device — попросило своё же устройство (axc web), email — подтверждение новой почты (data = адрес).
// В базе лежит хеш кода: сама ссылка показывается или отправляется один раз, как токен.
const schemaLoginLinks = `
CREATE TABLE IF NOT EXISTS login_links (
  hash TEXT PRIMARY KEY, handle TEXT NOT NULL, kind TEXT NOT NULL, created_by TEXT NOT NULL DEFAULT '',
  data TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, expires_at TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS login_links_handle ON login_links (handle, kind);
`

// LoginLink — выписанная ссылка входа (без самого кода: его знает только тот, кому её дали).
type LoginLink struct {
	Handle, Kind, CreatedBy, Data, CreatedAt, ExpiresAt string
}

// ErrNoLoginLink — кода нет, он истёк или уже использован.
var ErrNoLoginLink = errors.New("ссылка не найдена, истекла или уже использована")

const loginLinkCols = `handle, kind, created_by, data, created_at, expires_at`

// NewLoginLink выписывает одноразовый код аккаунту. replace — прежние ссылки того же вида у аккаунта
// перестают действовать (ссылка от админа, от устройства, подтверждение почты); без replace живут все
// невышедшие по сроку (письма восстановления: человек мог попросить дважды и открыть первое письмо).
func (s *Store) NewLoginLink(ctx context.Context, handle, kind, createdBy, data string, ttl time.Duration, replace bool) (string, error) {
	// давно истёкшие строки не нужны даже для счётчика лимита писем
	if _, err := s.db.ExecContext(ctx, `DELETE FROM login_links WHERE expires_at < ?`, time.Now().UTC().Add(-24*time.Hour).Format(time.RFC3339)); err != nil {
		return "", err
	}
	if replace {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM login_links WHERE handle = ? AND kind = ?`, handle, kind); err != nil {
			return "", err
		}
	}
	code := randomID("", 20)
	_, err := s.db.ExecContext(ctx, `INSERT INTO login_links (hash, handle, kind, created_by, data, created_at, expires_at) VALUES (?,?,?,?,?,?,?)`,
		hashToken(code), handle, kind, createdBy, data, now(), time.Now().UTC().Add(ttl).Format(time.RFC3339))
	return code, err
}

func kindFilter(kinds []string) (string, []any) {
	if len(kinds) == 0 {
		return "", nil
	}
	args := make([]any, len(kinds))
	for i, k := range kinds {
		args[i] = k
	}
	return ` AND kind IN (?` + strings.Repeat(",?", len(kinds)-1) + `)`, args
}

// PeekLoginLink — живая ссылка по коду; код не гасится (страница подтверждения входа: её открывают
// и предпросмотры мессенджеров, и почтовые сканеры). kinds — допустимые виды, пусто — любой.
func (s *Store) PeekLoginLink(ctx context.Context, code string, kinds ...string) (*LoginLink, error) {
	l := &LoginLink{}
	filter, args := kindFilter(kinds)
	err := s.rdb.QueryRowContext(ctx, `SELECT `+loginLinkCols+` FROM login_links WHERE hash = ? AND expires_at > ?`+filter,
		append([]any{hashToken(strings.TrimSpace(code)), now()}, args...)...).Scan(&l.Handle, &l.Kind, &l.CreatedBy, &l.Data, &l.CreatedAt, &l.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoLoginLink
	}
	return l, err
}

// UseLoginLink гасит код и возвращает ссылку: одним запросом, второй раз тот же код не сработает.
// После входа по письму остальные письма восстановления этого аккаунта тоже перестают действовать.
func (s *Store) UseLoginLink(ctx context.Context, code string, kinds ...string) (*LoginLink, error) {
	l := &LoginLink{}
	filter, args := kindFilter(kinds)
	err := s.db.QueryRowContext(ctx, `DELETE FROM login_links WHERE hash = ? AND expires_at > ?`+filter+` RETURNING `+loginLinkCols,
		append([]any{hashToken(strings.TrimSpace(code)), now()}, args...)...).Scan(&l.Handle, &l.Kind, &l.CreatedBy, &l.Data, &l.CreatedAt, &l.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoLoginLink
	}
	if err != nil {
		return nil, err
	}
	if l.Kind == "mail" {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM login_links WHERE handle = ? AND kind = 'mail'`, l.Handle)
	}
	return l, nil
}

// DropLoginLink отменяет один код (письмо с ним не ушло).
func (s *Store) DropLoginLink(ctx context.Context, code string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM login_links WHERE hash = ?`, hashToken(strings.TrimSpace(code)))
	return err
}

// ListLoginLinks — живые ссылки входа всех аккаунтов (админка): кому, какая, кто выписал, до когда.
func (s *Store) ListLoginLinks(ctx context.Context) ([]LoginLink, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT `+loginLinkCols+` FROM login_links WHERE expires_at > ? AND kind <> 'email' ORDER BY created_at DESC, handle`, now())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LoginLink
	for rows.Next() {
		var l LoginLink
		if err := rows.Scan(&l.Handle, &l.Kind, &l.CreatedBy, &l.Data, &l.CreatedAt, &l.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// LatestLoginLink — самая свежая живая ссылка аккаунта такого вида (nil — нет): например, почта, ждущая подтверждения.
func (s *Store) LatestLoginLink(ctx context.Context, handle, kind string) (*LoginLink, error) {
	l := &LoginLink{}
	err := s.rdb.QueryRowContext(ctx, `SELECT `+loginLinkCols+` FROM login_links WHERE handle = ? AND kind = ? AND expires_at > ? ORDER BY created_at DESC LIMIT 1`, handle, kind, now()).
		Scan(&l.Handle, &l.Kind, &l.CreatedBy, &l.Data, &l.CreatedAt, &l.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return l, err
}

// RevokeLoginLinks отменяет живые ссылки аккаунта; kind пустой — все виды. Возвращает, сколько отменено.
func (s *Store) RevokeLoginLinks(ctx context.Context, handle, kind string) (int, error) {
	q, args := `DELETE FROM login_links WHERE handle = ?`, []any{handle}
	if kind != "" {
		q, args = q+` AND kind = ?`, append(args, kind)
	}
	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// CountLoginLinks — сколько ссылок такого вида выписано аккаунту после since и ещё не использовано
// (лимит писем на аккаунт: использованная ссылка из счёта выбывает, неоткрытые — копятся).
func (s *Store) CountLoginLinks(ctx context.Context, handle, kind string, since time.Time) (int, error) {
	var n int
	err := s.rdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM login_links WHERE handle = ? AND kind = ? AND created_at >= ?`, handle, kind, since.UTC().Format(time.RFC3339)).Scan(&n)
	return n, err
}

// SetAccountEmail меняет почту аккаунта: контакт для новых хабов и адрес для восстановления доступа.
// Строки contacts.md в хабах, куда человек уже вступил, не трогаются.
func (s *Store) SetAccountEmail(ctx context.Context, handle, email string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE accounts SET email = ? WHERE handle = ?`, email, handle)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("аккаунта " + handle + " нет")
	}
	return nil
}

// AccountsByEmail — включённые аккаунты людей с такой почтой (без учёта регистра); ботов среди них нет.
func (s *Store) AccountsByEmail(ctx context.Context, email string) ([]Account, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return nil, nil
	}
	rows, err := s.rdb.QueryContext(ctx, `SELECT handle, name, email, bot_owner FROM accounts
		WHERE lower(email) = ? AND bot_owner = '' AND disabled_at IS NULL ORDER BY created_at LIMIT 10`, email)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		var a Account
		if err := rows.Scan(&a.Handle, &a.Name, &a.Email, &a.BotOwner); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
