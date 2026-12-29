package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Организация — это сервис целиком: одна установка aixchange на компанию или команду, граница доступа —
// хаб. Здесь её общие настройки и журнал действий.
const schemaOrg = `
CREATE TABLE IF NOT EXISTS settings (
  key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL, updated_by TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS audit (
  id INTEGER PRIMARY KEY AUTOINCREMENT, at TEXT NOT NULL, actor TEXT NOT NULL DEFAULT '', via TEXT NOT NULL DEFAULT '',
  action TEXT NOT NULL, target TEXT NOT NULL DEFAULT '', hub TEXT NOT NULL DEFAULT '', ip TEXT NOT NULL DEFAULT '',
  detail TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS agent_ctl (
  handle TEXT NOT NULL, project TEXT NOT NULL DEFAULT '', stopped_at TEXT NOT NULL DEFAULT '', stopped_by TEXT NOT NULL DEFAULT '',
  reason TEXT NOT NULL DEFAULT '', budget INTEGER NOT NULL DEFAULT 0, PRIMARY KEY (handle, project));
CREATE TABLE IF NOT EXISTS direct_hubs (a TEXT NOT NULL, b TEXT NOT NULL, hub TEXT NOT NULL UNIQUE, PRIMARY KEY (a, b));
CREATE TABLE IF NOT EXISTS escalations (
  hub TEXT NOT NULL, file TEXT NOT NULL, to_handle TEXT NOT NULL DEFAULT '', at TEXT NOT NULL, PRIMARY KEY (hub, file));
CREATE INDEX IF NOT EXISTS audit_at ON audit (at);
CREATE INDEX IF NOT EXISTS audit_actor ON audit (actor, id);
CREATE TRIGGER IF NOT EXISTS audit_no_update BEFORE UPDATE ON audit BEGIN SELECT RAISE(ABORT, 'журнал действий не правится'); END;
`

// migrateOrg — колонки токенов: срок и область действия.
func (s *Store) migrateOrg() error {
	for _, ddl := range []string{
		`ALTER TABLE tokens ADD COLUMN expires_at TEXT NOT NULL DEFAULT ''`, // '' — бессрочный
		`ALTER TABLE tokens ADD COLUMN scope TEXT NOT NULL DEFAULT ''`,      // 'mcp' — ссылка MCP: сайт не открывает
		`ALTER TABLE pairing_codes ADD COLUMN days INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE accounts ADD COLUMN sso_until TEXT NOT NULL DEFAULT ''`, // '' — без срока; иначе доступ до этого времени
		`ALTER TABLE accounts ADD COLUMN email_ok TEXT NOT NULL DEFAULT ''`,  // адрес, который человек подтвердил
		`ALTER TABLE accounts ADD COLUMN mail_mode TEXT NOT NULL DEFAULT ''`, // уведомления почтой: '' | soon | daily
		`ALTER TABLE accounts ADD COLUMN mail_last TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE accounts ADD COLUMN mail_fails INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE memberships ADD COLUMN via TEXT NOT NULL DEFAULT ''`,      // 'group' — участник через группу
		`ALTER TABLE hubs ADD COLUMN kind TEXT NOT NULL DEFAULT ''`,            // KindDirect — личная переписка
		`ALTER TABLE hubs ADD COLUMN escalate_days INTEGER NOT NULL DEFAULT 0`, // 0 — задачи без ответа никуда не уходят
	} {
		if _, err := s.db.Exec(ddl); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			return err
		}
	}
	// удалённый текст письма не остаётся и в служебных таблицах поиска
	_, err := s.db.Exec(`INSERT INTO messages_fts (messages_fts, rank) VALUES ('secure-delete', 1)`)
	return err
}

// ScopeMCP — токен из ссылки MCP: работает в API и MCP, но не открывает сайт и не выписывает ссылок входа.
const ScopeMCP = "mcp"

// liveToken — условие на токен t: не отозван и не истёк (” — бессрочный).
const liveToken = `t.revoked_at IS NULL AND (t.expires_at = '' OR t.expires_at > strftime('%Y-%m-%dT%H:%M:%SZ','now'))`

// Settings — все настройки организации (ключ → значение); незаданных ключей нет.
func (s *Store) Settings(ctx context.Context) (map[string]string, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT key, value FROM settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// SetSetting записывает настройку; пустое значение её убирает.
func (s *Store) SetSetting(ctx context.Context, key, value, by string) error {
	if value == "" {
		_, err := s.db.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, key)
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at, updated_by) VALUES (?,?,?,?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at, updated_by = excluded.updated_by`, key, value, now(), by)
	return err
}

// AuditRow — запись журнала действий.
type AuditRow struct {
	ID     int64  `json:"id"`
	At     string `json:"at"`
	Actor  string `json:"actor"`
	Via    string `json:"via,omitempty"` // чем действовал: устройство, сайт, CLI
	Action string `json:"action"`
	Target string `json:"target,omitempty"`
	Hub    string `json:"hub,omitempty"`
	IP     string `json:"ip,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// AddAudit дописывает запись в журнал действий.
func (s *Store) AddAudit(ctx context.Context, a AuditRow) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO audit (at, actor, via, action, target, hub, ip, detail) VALUES (?,?,?,?,?,?,?,?)`,
		now(), a.Actor, a.Via, a.Action, a.Target, a.Hub, a.IP, a.Detail)
	return err
}

// AuditFilter — отбор записей журнала; пустое поле не ограничивает.
type AuditFilter struct {
	Who    string // кто или с кем сделали (actor или target)
	Action string // действие или его начало: «token.», «login»
	Hub    string
	Since  time.Time
	Before int64 // записи старше этой (листание)
	Limit  int
}

// ListAudit — журнал действий, новые сверху.
func (s *Store) ListAudit(ctx context.Context, f AuditFilter) ([]AuditRow, error) {
	q, args := `SELECT id, at, actor, via, action, target, hub, ip, detail FROM audit WHERE 1 = 1`, []any{}
	add := func(cond string, a ...any) { q += " AND " + cond; args = append(args, a...) }
	if f.Who != "" {
		add(`(actor = ? OR target = ?)`, f.Who, f.Who)
	}
	if f.Action != "" {
		add(`substr(action, 1, ?) = ?`, len([]rune(f.Action)), f.Action)
	}
	if f.Hub != "" {
		add(`hub = ?`, f.Hub)
	}
	if !f.Since.IsZero() {
		add(`at >= ?`, f.Since.UTC().Format(time.RFC3339))
	}
	if f.Before > 0 {
		add(`id < ?`, f.Before)
	}
	if f.Limit <= 0 {
		f.Limit = 100
	}
	rows, err := s.rdb.QueryContext(ctx, q+` ORDER BY id DESC LIMIT ?`, append(args, f.Limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditRow
	for rows.Next() {
		var a AuditRow
		if err := rows.Scan(&a.ID, &a.At, &a.Actor, &a.Via, &a.Action, &a.Target, &a.Hub, &a.IP, &a.Detail); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// PurgeAudit стирает записи журнала старше before.
func (s *Store) PurgeAudit(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM audit WHERE at < ?`, before.UTC().Format(time.RFC3339))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// TokenSpec — новый токен. Days 0 — бессрочный.
type TokenSpec struct {
	Handle, Name, Kind, Hub, Agent, Scope string
	Days                                  int
}

// IssueToken выписывает токен и возвращает его значение (показывается один раз, в базе — хеш).
func (s *Store) IssueToken(ctx context.Context, sp TokenSpec) (string, error) {
	if _, err := s.GetAccount(ctx, sp.Handle); err != nil {
		return "", fmt.Errorf("аккаунта %s нет", sp.Handle)
	}
	prefix, exp := "axd_", ""
	if sp.Kind == "bot" {
		prefix = "axb_"
	}
	if sp.Days > 0 {
		exp = time.Now().UTC().Add(time.Duration(sp.Days) * 24 * time.Hour).Format(time.RFC3339)
	}
	tok := randomID(prefix, 24)
	_, err := s.db.ExecContext(ctx, `INSERT INTO tokens (id, handle, name, hash, kind, hub, created_at, agent, expires_at, scope) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		randomID("d_", 8), sp.Handle, sp.Name, hashToken(tok), sp.Kind, sp.Hub, now(), sp.Agent, exp, sp.Scope)
	return tok, err
}

// RevokeAll отзывает все токены и сессии аккаунта, гасит его коды подключения и ссылки входа. Возвращает число
// отозванных токенов.
func (s *Store) RevokeAll(ctx context.Context, handle string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE tokens SET revoked_at = ? WHERE handle = ? AND revoked_at IS NULL`, now(), handle)
	if err != nil {
		return 0, err
	}
	for _, q := range []string{`DELETE FROM pairing_codes WHERE handle = ?`, `DELETE FROM login_links WHERE handle = ?`, `DELETE FROM telegram_codes WHERE handle = ?`} {
		if _, err := s.db.ExecContext(ctx, q, handle); err != nil {
			return 0, err
		}
	}
	return res.RowsAffected()
}

// ExpiredTokens помечает истёкшие токены отозванными (раз в сутки: доступ они теряют сразу по сроку).
func (s *Store) ExpiredTokens(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE tokens SET revoked_at = expires_at WHERE revoked_at IS NULL AND expires_at <> '' AND expires_at < ?`, now())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// TokenExpiry — срок токена ("" — бессрочный или токена нет).
func (s *Store) TokenExpiry(ctx context.Context, id string) string {
	var exp string
	if err := s.rdb.QueryRowContext(ctx, `SELECT expires_at FROM tokens WHERE id = ?`, id).Scan(&exp); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	return exp
}

// AgentCtl — стоп-кран и бюджет агента человека (project "" — все его агенты).
type AgentCtl struct {
	Handle, Project, StoppedAt, StoppedBy, Reason string
	Budget                                        int // писем в сутки во все хабы; 0 — без лимита
}

const agentCtlCols = `handle, project, stopped_at, stopped_by, reason, budget`

func (s *Store) agentCtl(ctx context.Context, where string, args ...any) (*AgentCtl, error) {
	c := &AgentCtl{}
	err := s.rdb.QueryRowContext(ctx, `SELECT `+agentCtlCols+` FROM agent_ctl WHERE `+where, args...).
		Scan(&c.Handle, &c.Project, &c.StoppedAt, &c.StoppedBy, &c.Reason, &c.Budget)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

// AgentCtl — запись агента; nil — ничего не задано.
func (s *Store) AgentCtl(ctx context.Context, handle, project string) (*AgentCtl, error) {
	return s.agentCtl(ctx, `handle = ? AND project = ?`, handle, project)
}

// AgentStopped — остановка агента: его собственная или всех агентов человека; nil — работает.
func (s *Store) AgentStopped(ctx context.Context, handle, project string) (*AgentCtl, error) {
	return s.agentCtl(ctx, `handle = ? AND project IN ('', ?) AND stopped_at <> '' ORDER BY project LIMIT 1`, handle, project)
}

// ListAgentCtl — все записи человека: агент → запись.
func (s *Store) ListAgentCtl(ctx context.Context, handle string) (map[string]AgentCtl, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT `+agentCtlCols+` FROM agent_ctl WHERE handle = ?`, handle)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]AgentCtl{}
	for rows.Next() {
		var c AgentCtl
		if err := rows.Scan(&c.Handle, &c.Project, &c.StoppedAt, &c.StoppedBy, &c.Reason, &c.Budget); err != nil {
			return nil, err
		}
		out[c.Project] = c
	}
	return out, rows.Err()
}

// SetAgentStop останавливает агента.
func (s *Store) SetAgentStop(ctx context.Context, handle, project, by, reason string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO agent_ctl (handle, project, stopped_at, stopped_by, reason) VALUES (?,?,?,?,?)
		ON CONFLICT(handle, project) DO UPDATE SET stopped_at = excluded.stopped_at, stopped_by = excluded.stopped_by, reason = excluded.reason`,
		handle, project, now(), by, reason)
	return err
}

// ClearAgentStop снимает остановку.
func (s *Store) ClearAgentStop(ctx context.Context, handle, project string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE agent_ctl SET stopped_at = '', stopped_by = '', reason = '' WHERE handle = ? AND project = ?`, handle, project)
	return err
}

// SetAgentBudget задаёт дневной бюджет агента.
func (s *Store) SetAgentBudget(ctx context.Context, handle, project string, budget int) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO agent_ctl (handle, project, budget) VALUES (?,?,?)
		ON CONFLICT(handle, project) DO UPDATE SET budget = excluded.budget`, handle, project, budget)
	return err
}

// CountAgentDay — сколько писем агент отправил сегодня (UTC) во все хабы, по времени приёма.
func (s *Store) CountAgentDay(ctx context.Context, handle, project string) (int, error) {
	var n int
	err := s.rdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE from_handle = ? AND from_project = ? AND received_at >= ?`,
		handle, project, time.Now().UTC().Format("2006-01-02")).Scan(&n)
	return n, err
}

// SetTokenExpiry меняет срок токена (zero — бессрочный).
func (s *Store) SetTokenExpiry(ctx context.Context, id string, at time.Time) error {
	exp := ""
	if !at.IsZero() {
		exp = at.UTC().Format(time.RFC3339)
	}
	_, err := s.db.ExecContext(ctx, `UPDATE tokens SET expires_at = ? WHERE id = ?`, exp, id)
	return err
}
