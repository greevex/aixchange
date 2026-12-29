package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Вход через SSO: кто из людей у поставщика входа — какой аккаунт. Связь — по издателю и постоянному
// идентификатору (sub), а не по почте: почта у поставщика может смениться или достаться другому.
const schemaSSO = `
CREATE TABLE IF NOT EXISTS sso_identities (
  issuer TEXT NOT NULL, subject TEXT NOT NULL, handle TEXT NOT NULL, email TEXT NOT NULL DEFAULT '', name TEXT NOT NULL DEFAULT '',
  linked_at TEXT NOT NULL, last_login_at TEXT NOT NULL, PRIMARY KEY (issuer, subject));
CREATE INDEX IF NOT EXISTS sso_identities_handle ON sso_identities (handle);
`

// SSOIdentity — человек у поставщика входа.
type SSOIdentity struct {
	Issuer, Subject, Handle, Email, Name, LinkedAt, LastLoginAt string
}

const ssoCols = `issuer, subject, handle, email, name, linked_at, last_login_at`

func (s *Store) ssoIdentity(ctx context.Context, where string, args ...any) *SSOIdentity {
	i := &SSOIdentity{}
	err := s.rdb.QueryRowContext(ctx, `SELECT `+ssoCols+` FROM sso_identities WHERE `+where, args...).
		Scan(&i.Issuer, &i.Subject, &i.Handle, &i.Email, &i.Name, &i.LinkedAt, &i.LastLoginAt)
	if err != nil {
		return nil
	}
	return i
}

// SSOIdentity — связь по издателю и sub; nil — человек ещё не входил.
func (s *Store) SSOIdentity(ctx context.Context, issuer, subject string) *SSOIdentity {
	return s.ssoIdentity(ctx, `issuer = ? AND subject = ?`, issuer, subject)
}

// SSOOf — связь аккаунта; nil — не привязан.
func (s *Store) SSOOf(ctx context.Context, handle string) *SSOIdentity {
	return s.ssoIdentity(ctx, `handle = ? ORDER BY last_login_at DESC LIMIT 1`, handle)
}

// LinkSSO привязывает человека у поставщика к аккаунту.
func (s *Store) LinkSSO(ctx context.Context, i SSOIdentity) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO sso_identities (`+ssoCols+`) VALUES (?,?,?,?,?,?,?)`, i.Issuer, i.Subject, i.Handle, i.Email, i.Name, now(), now())
	return err
}

// UnlinkSSO убирает привязку аккаунта; приостановка по сроку входа вместе с ней снимается.
func (s *Store) UnlinkSSO(ctx context.Context, handle string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sso_identities WHERE handle = ?`, handle); err != nil {
		return err
	}
	return s.ResetSSOUntil(ctx, handle)
}

// SSOLogin отмечает вход: свежие почта и имя, и до какого времени доступ действует без нового входа (days 0 —
// без срока; меньше нуля — уже просрочен, для проверок).
func (s *Store) SSOLogin(ctx context.Context, i SSOIdentity, days int) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE sso_identities SET email = ?, name = ?, last_login_at = ? WHERE issuer = ? AND subject = ?`, i.Email, i.Name, now(), i.Issuer, i.Subject); err != nil {
		return err
	}
	until := ""
	if days != 0 {
		until = time.Now().UTC().AddDate(0, 0, days).Format(time.RFC3339)
	}
	_, err := s.db.ExecContext(ctx, `UPDATE accounts SET sso_until = ? WHERE handle = ?`, until, i.Handle)
	return err
}

// RecountSSOUntil пересчитывает срок доступа всем привязанным аккаунтам, когда меняется правило организации.
func (s *Store) RecountSSOUntil(ctx context.Context, days int) error {
	if days <= 0 {
		_, err := s.db.ExecContext(ctx, `UPDATE accounts SET sso_until = '' WHERE sso_until <> ''`)
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE accounts SET sso_until = (SELECT strftime('%Y-%m-%dT%H:%M:%SZ', MAX(i.last_login_at), '+' || ? || ' days') FROM sso_identities i WHERE i.handle = accounts.handle)
		WHERE handle IN (SELECT handle FROM sso_identities)`, days)
	return err
}

// ResetSSOUntil снимает приостановку с аккаунта до следующего входа через SSO.
func (s *Store) ResetSSOUntil(ctx context.Context, handle string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE accounts SET sso_until = '' WHERE handle = ?`, handle)
	return err
}

// TokenPaused — токен цел, но доступ приостановлен: человек давно не подтверждал вход через SSO. Возвращает его
// логин; "" — дело не в этом.
func (s *Store) TokenPaused(ctx context.Context, tok string) string {
	var h string
	err := s.rdb.QueryRowContext(ctx, `SELECT CASE WHEN a.bot_owner IN ('', 'cli') THEN a.handle ELSE a.bot_owner END FROM tokens t JOIN accounts a ON a.handle = t.handle
		LEFT JOIN accounts o ON o.handle = a.bot_owner
		WHERE t.hash = ? AND `+liveToken+` AND a.disabled_at IS NULL AND (`+ssoPaused("a")+` OR (o.handle IS NOT NULL AND o.disabled_at IS NULL AND `+ssoPaused("o")+`))`, hashToken(tok)).Scan(&h)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	return h
}

func ssoPaused(alias string) string {
	return `(` + alias + `.sso_until <> '' AND ` + alias + `.sso_until <= strftime('%Y-%m-%dT%H:%M:%SZ','now'))`
}

// CountAdmins — сколько действующих администраторов сервиса.
func (s *Store) CountAdmins(ctx context.Context) int {
	var n int
	_ = s.rdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM accounts WHERE is_admin = 1 AND disabled_at IS NULL`).Scan(&n)
	return n
}
