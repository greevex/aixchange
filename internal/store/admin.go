package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Лимиты и администрирование: набор лимитов у аккаунта (plan), лимиты у набора, квота приглашений,
// признак админа, отключение аккаунта.
const schemaAdmin = `
CREATE TABLE IF NOT EXISTS plans (
  name TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT '',
  hubs INTEGER NOT NULL DEFAULT 0, members INTEGER NOT NULL DEFAULT 0, projects INTEGER NOT NULL DEFAULT 0,
  slots INTEGER NOT NULL DEFAULT 0, messages_month INTEGER NOT NULL DEFAULT 0, repo_mb INTEGER NOT NULL DEFAULT 0,
  invites INTEGER NOT NULL DEFAULT 0, waits INTEGER NOT NULL DEFAULT 0, updated_at TEXT NOT NULL);
`

// Plan — набор лимитов аккаунта (у аккаунта поле plan); 0 = без ограничения. Лимиты хаба считаются по набору владельца.
type Plan struct {
	Name, Title                                                           string
	Hubs, Members, Projects, Slots, MessagesMonth, RepoMB, Invites, Waits int
	Secrets, SecretDays                                                   int // vault: активных секретов, максимальный срок в днях
}

var defaultPlans = []Plan{
	{Name: "free", Title: "Базовые", Hubs: 3, Members: 5, Projects: 5, Slots: 10, MessagesMonth: 2000, RepoMB: 100, Invites: 3, Waits: 2, Secrets: 20, SecretDays: 7},
	{Name: "pro", Title: "Расширенные", Hubs: 20, Members: 25, Projects: 50, Slots: 100, MessagesMonth: 50000, RepoMB: 2048, Invites: 20, Waits: 10, Secrets: 500, SecretDays: 90},
	{Name: "team", Title: "Командные", Hubs: 0, Members: 0, Projects: 0, Slots: 0, MessagesMonth: 0, RepoMB: 20480, Invites: 0, Waits: 0, Secrets: 0, SecretDays: 0},
}

// oldPlanTitles — прежние названия стартовых наборов: при старте меняются на новые, если админ их не правил.
var oldPlanTitles = map[string]string{"free": "Free", "pro": "Pro", "team": "Team"}

const planCols = `name, title, hubs, members, projects, slots, messages_month, repo_mb, invites, waits, secrets, secret_days`

func (p *Plan) fields() []any {
	return []any{&p.Name, &p.Title, &p.Hubs, &p.Members, &p.Projects, &p.Slots, &p.MessagesMonth, &p.RepoMB, &p.Invites, &p.Waits, &p.Secrets, &p.SecretDays}
}

func (s *Store) migrateAdmin() error {
	for _, ddl := range []string{
		`ALTER TABLE accounts ADD COLUMN plan TEXT NOT NULL DEFAULT 'free'`,
		`ALTER TABLE accounts ADD COLUMN is_admin INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE accounts ADD COLUMN invite_quota INTEGER NOT NULL DEFAULT -1`,
		`ALTER TABLE accounts ADD COLUMN disabled_at TEXT`,
		`ALTER TABLE accounts ADD COLUMN bot_owner TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE telegram_chats ADD COLUMN digest INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE telegram_chats ADD COLUMN digest_sent TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE telegram_chats ADD COLUMN notes INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE messages ADD COLUMN frozen INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE hubs ADD COLUMN approval INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE memberships ADD COLUMN approval INTEGER NOT NULL DEFAULT 0`,
		`CREATE TABLE IF NOT EXISTS approvals (hub TEXT NOT NULL, file TEXT NOT NULL, handle TEXT NOT NULL, at TEXT NOT NULL, PRIMARY KEY (hub, file, handle))`,
		`ALTER TABLE hubs ADD COLUMN daily_budget INTEGER NOT NULL DEFAULT 200`,
		`CREATE TABLE IF NOT EXISTS frozen_threads (hub TEXT NOT NULL, root TEXT NOT NULL, at TEXT NOT NULL, PRIMARY KEY (hub, root))`,
		`ALTER TABLE webhooks ADD COLUMN last_error TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE messages ADD COLUMN due TEXT NOT NULL DEFAULT ''`,
		`CREATE TABLE IF NOT EXISTS overdue_sent (hub TEXT NOT NULL, file TEXT NOT NULL, at TEXT NOT NULL, PRIMARY KEY (hub, file))`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(hub UNINDEXED, file UNINDEXED, title, body, tokenize = 'unicode61 remove_diacritics 2')`,
		// Номер строки FTS по письму (PutBody). Сверка на каждом старте: наполняет таблицу в базе, где её не было, и
		// подбирает письма, которые записал прежний бинарник после отката.
		`CREATE TABLE IF NOT EXISTS fts_rows (id INTEGER PRIMARY KEY, hub TEXT NOT NULL, file TEXT NOT NULL, UNIQUE (hub, file))`,
		`INSERT OR REPLACE INTO fts_rows (id, hub, file) SELECT f.rowid, f.hub, f.file FROM messages_fts f
			LEFT JOIN fts_rows r ON r.id = f.rowid AND r.hub = f.hub AND r.file = f.file WHERE r.id IS NULL`,
		`ALTER TABLE messages ADD COLUMN attachments INTEGER NOT NULL DEFAULT 0`,
		`CREATE TABLE IF NOT EXISTS telegram_mutes (handle TEXT NOT NULL, hub TEXT NOT NULL, at TEXT NOT NULL, PRIMARY KEY (handle, hub))`,
		`INSERT OR IGNORE INTO frozen_threads (hub, root, at) SELECT hub, file, date FROM messages WHERE frozen = 1`,
	} {
		if _, err := s.db.Exec(ddl); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			return err
		}
	}
	// Колонки vault появились позже: у уже существующих наборов лимитов проставляем стартовые значения. ALTER и UPDATE
	// умолчаний — в одной транзакции: сбой между ними откатывает и колонку, и следующий старт повторит оба шага. Иначе
	// он увидел бы «колонка уже есть», пропустил UPDATE, и наборы остались бы с 0 — «без лимита». Проверять вместо
	// этого «значение 0» нельзя: 0 мог поставить администратор (без лимита), старт не должен его перетирать.
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	addCols := func(ddls ...string) (bool, error) {
		added := false
		for _, ddl := range ddls {
			if _, err := tx.Exec(ddl); err == nil {
				added = true
			} else if !strings.Contains(err.Error(), "duplicate column") {
				return false, err
			}
		}
		return added, nil
	}
	addedVault, err := addCols(
		`ALTER TABLE plans ADD COLUMN secrets INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE plans ADD COLUMN secret_days INTEGER NOT NULL DEFAULT 0`)
	if err != nil {
		return err
	}
	for _, p := range defaultPlans {
		_, err := tx.Exec(`INSERT OR IGNORE INTO plans (`+planCols+`, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			p.Name, p.Title, p.Hubs, p.Members, p.Projects, p.Slots, p.MessagesMonth, p.RepoMB, p.Invites, p.Waits, p.Secrets, p.SecretDays, now())
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE plans SET title = ? WHERE name = ? AND title = ?`, p.Title, p.Name, oldPlanTitles[p.Name]); err != nil {
			return err
		}
		if addedVault {
			if _, err := tx.Exec(`UPDATE plans SET secrets = ?, secret_days = ? WHERE name = ?`, p.Secrets, p.SecretDays, p.Name); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// GetPlan — набор лимитов по имени (неизвестный → free).
func (s *Store) GetPlan(ctx context.Context, name string) (*Plan, error) {
	p := &Plan{}
	err := s.rdb.QueryRowContext(ctx, `SELECT `+planCols+` FROM plans WHERE name = ?`, name).Scan(p.fields()...)
	if errors.Is(err, sql.ErrNoRows) && name != "free" {
		return s.GetPlan(ctx, "free")
	}
	return p, err
}

// ListPlans — все наборы лимитов.
func (s *Store) ListPlans(ctx context.Context) ([]Plan, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT `+planCols+` FROM plans ORDER BY CASE name WHEN 'free' THEN 0 WHEN 'pro' THEN 1 WHEN 'team' THEN 2 ELSE 3 END, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Plan
	for rows.Next() {
		var p Plan
		if err := rows.Scan(p.fields()...); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// UpsertPlan создаёт или меняет набор лимитов.
func (s *Store) UpsertPlan(ctx context.Context, p Plan) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO plans (`+planCols+`, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(name) DO UPDATE SET title=excluded.title, hubs=excluded.hubs, members=excluded.members, projects=excluded.projects, slots=excluded.slots,
		messages_month=excluded.messages_month, repo_mb=excluded.repo_mb, invites=excluded.invites, waits=excluded.waits,
		secrets=excluded.secrets, secret_days=excluded.secret_days, updated_at=excluded.updated_at`,
		p.Name, p.Title, p.Hubs, p.Members, p.Projects, p.Slots, p.MessagesMonth, p.RepoMB, p.Invites, p.Waits, p.Secrets, p.SecretDays, now())
	return err
}

// AccountInfo — аккаунт с набором лимитов и счётчиками для админки.
type AccountInfo struct {
	Account
	Plan          string
	IsAdmin       bool
	InviteQuota   int // -1 = по набору лимитов
	Disabled      bool
	CreatedAt     string
	HubsOwned     int
	MessagesMonth int
	InvitesMade   int
	Devices       int
}

// GetAccountInfo — аккаунт с набором лимитов.
func (s *Store) GetAccountInfo(ctx context.Context, handle string) (*AccountInfo, error) {
	a := &AccountInfo{}
	var admin int
	var disabled sql.NullString
	err := s.rdb.QueryRowContext(ctx, `SELECT handle, name, email, bot_owner, plan, is_admin, invite_quota, disabled_at, created_at FROM accounts WHERE handle = ?`, handle).
		Scan(&a.Handle, &a.Name, &a.Email, &a.BotOwner, &a.Plan, &admin, &a.InviteQuota, &disabled, &a.CreatedAt)
	if err != nil {
		return nil, err
	}
	a.IsAdmin = admin == 1
	a.Disabled = disabled.Valid
	return a, nil
}

// ListAccounts — все аккаунты со счётчиками.
func (s *Store) ListAccounts(ctx context.Context) ([]AccountInfo, error) {
	month := time.Now().UTC().Format("2006-01")
	rows, err := s.rdb.QueryContext(ctx, `SELECT a.handle, a.name, a.email, a.bot_owner, a.plan, a.is_admin, a.invite_quota, a.disabled_at, a.created_at,
		(SELECT COUNT(*) FROM memberships m WHERE m.handle = a.handle AND m.role = 'owner' AND m.left_at IS NULL),
		(SELECT COUNT(*) FROM messages ms WHERE ms.from_handle = a.handle AND ms.received_at >= ?),
		(SELECT COUNT(*) FROM invites i WHERE i.created_by = a.handle),
		(SELECT COUNT(*) FROM tokens t WHERE t.handle = a.handle AND t.revoked_at IS NULL AND t.kind <> 'web')
		FROM accounts a ORDER BY a.created_at`, month)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AccountInfo
	for rows.Next() {
		var a AccountInfo
		var admin int
		var disabled sql.NullString
		if err := rows.Scan(&a.Handle, &a.Name, &a.Email, &a.BotOwner, &a.Plan, &admin, &a.InviteQuota, &disabled, &a.CreatedAt, &a.HubsOwned, &a.MessagesMonth, &a.InvitesMade, &a.Devices); err != nil {
			return nil, err
		}
		a.IsAdmin = admin == 1
		a.Disabled = disabled.Valid
		out = append(out, a)
	}
	return out, rows.Err()
}

// SetAccount меняет набор лимитов, квоту приглашений, права и отключение.
func (s *Store) SetAccount(ctx context.Context, handle, plan string, inviteQuota int, admin, disabled bool) error {
	dis := sql.NullString{}
	if disabled {
		dis = sql.NullString{String: now(), Valid: true}
	}
	adm := 0
	if admin {
		adm = 1
	}
	res, err := s.db.ExecContext(ctx, `UPDATE accounts SET plan = ?, invite_quota = ?, is_admin = ?, disabled_at = ? WHERE handle = ?`, plan, inviteQuota, adm, dis, handle)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("аккаунта %s нет", handle)
	}
	return nil
}

// AccountDisabled — отключён ли аккаунт (токены тогда не работают); бот отключён и тогда, когда отключён или
// удалён его владелец.
func (s *Store) AccountDisabled(ctx context.Context, handle string) bool {
	var live bool
	if err := s.rdb.QueryRowContext(ctx, `SELECT `+liveAccount+` FROM accounts a WHERE a.handle = ?`, handle).Scan(&live); err != nil {
		return false
	}
	return !live
}

// SetBotOwner передаёт бота другому человеку.
func (s *Store) SetBotOwner(ctx context.Context, bot, owner string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE accounts SET bot_owner = ? WHERE handle = ? AND bot_owner != ''`, owner, bot)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("бота %s нет", bot)
	}
	return nil
}

// HubsOwned — хабы, где handle владелец (вместе с личным).
func (s *Store) HubsOwned(ctx context.Context, handle string) ([]string, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT hub FROM memberships WHERE handle = ? AND role = 'owner' AND left_at IS NULL ORDER BY hub`, handle)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// CountHubsOwned — сколько хабов принадлежит аккаунту.
func (s *Store) CountHubsOwned(ctx context.Context, handle string) (int, error) {
	var n int
	err := s.rdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM memberships WHERE handle = ? AND role = 'owner' AND left_at IS NULL`, handle).Scan(&n)
	return n, err
}

// CountMembers — участников в хабе.
func (s *Store) CountMembers(ctx context.Context, hub string) (int, error) {
	var n int
	err := s.rdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM memberships WHERE hub = ? AND left_at IS NULL`, hub).Scan(&n)
	return n, err
}

// CountMessagesMonth — писем от аккаунта в текущем месяце: по времени приёма сервером, а не по дате из шапки
// (дату пишет клиент — письмом «задним числом» лимит обходился бы).
func (s *Store) CountMessagesMonth(ctx context.Context, handle string) (int, error) {
	var n int
	err := s.rdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE from_handle = ? AND received_at >= ?`, handle, time.Now().UTC().Format("2006-01")).Scan(&n)
	return n, err
}

// CountInvitesBy — сколько приглашений создал аккаунт.
func (s *Store) CountInvitesBy(ctx context.Context, handle string) (int, error) {
	var n int
	err := s.rdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM invites WHERE created_by = ?`, handle).Scan(&n)
	return n, err
}

// HubOwner — владелец хаба (первый owner).
func (s *Store) HubOwner(ctx context.Context, hub string) (string, error) {
	var h string
	err := s.rdb.QueryRowContext(ctx, `SELECT handle FROM memberships WHERE hub = ? AND role = 'owner' AND left_at IS NULL ORDER BY joined_at LIMIT 1`, hub).Scan(&h)
	return h, err
}

// ListAllInvites — все живые приглашения (админка).
func (s *Store) ListAllInvites(ctx context.Context) ([]Invite, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT code, hub, role, expires_at, created_by, max_uses, uses, handle FROM invites WHERE expires_at > ? ORDER BY created_at DESC`, now())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Invite
	for rows.Next() {
		var inv Invite
		if err := rows.Scan(&inv.Code, &inv.Hub, &inv.Role, &inv.ExpiresAt, &inv.CreatedBy, &inv.MaxUses, &inv.Uses, &inv.Handle); err != nil {
			return nil, err
		}
		if inv.MaxUses == 0 || inv.Uses < inv.MaxUses {
			out = append(out, inv)
		}
	}
	return out, rows.Err()
}

// ListInvitesBy — приглашения, созданные аккаунтом.
func (s *Store) ListInvitesBy(ctx context.Context, handle string) ([]Invite, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT code, hub, role, expires_at, created_by, max_uses, uses, handle FROM invites WHERE created_by = ? ORDER BY created_at DESC`, handle)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Invite
	for rows.Next() {
		var inv Invite
		if err := rows.Scan(&inv.Code, &inv.Hub, &inv.Role, &inv.ExpiresAt, &inv.CreatedBy, &inv.MaxUses, &inv.Uses, &inv.Handle); err != nil {
			return nil, err
		}
		out = append(out, inv)
	}
	return out, rows.Err()
}

// RevokeInvite удаляет приглашение.
func (s *Store) RevokeInvite(ctx context.Context, code string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM invites WHERE code = ?`, code)
	return err
}

// HubStats — хаб со счётчиками для админки.
type HubStats struct {
	Hub
	Owner    string
	Members  int
	Messages int
}

// ListHubStats — хабы со счётчиками.
func (s *Store) ListHubStats(ctx context.Context) ([]HubStats, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT h.slug, h.name, h.history, h.secrets_policy, h.indexed_commit, h.contract, h.thread_limit, h.epoch, h.seq,
		COALESCE((SELECT handle FROM memberships m WHERE m.hub = h.slug AND m.role = 'owner' AND m.left_at IS NULL ORDER BY joined_at LIMIT 1), ''),
		(SELECT COUNT(*) FROM memberships m WHERE m.hub = h.slug AND m.left_at IS NULL),
		(SELECT COUNT(*) FROM messages ms WHERE ms.hub = h.slug)
		FROM hubs h WHERE h.kind <> 'dm' ORDER BY h.slug`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HubStats
	for rows.Next() {
		var h HubStats
		if err := rows.Scan(&h.Slug, &h.Name, &h.History, &h.SecretsPolicy, &h.IndexedCommit, &h.Contract, &h.ThreadLimit, &h.Epoch, &h.Seq, &h.Owner, &h.Members, &h.Messages); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// SetHubSettings меняет политику секретов и лимит треда.
func (s *Store) SetHubSettings(ctx context.Context, slug, secretsPolicy string, threadLimit, dailyBudget int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE hubs SET secrets_policy = ?, thread_limit = ?, daily_budget = ? WHERE slug = ?`, secretsPolicy, threadLimit, dailyBudget, slug)
	return err
}

// CountMessagesDay — писем от участника в хабе за сегодня (UTC, по времени приёма сервером) — для дневного бюджета агентов.
func (s *Store) CountMessagesDay(ctx context.Context, hub, handle string) (int, error) {
	var n int
	err := s.rdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE hub = ? AND from_handle = ? AND received_at >= ?`, hub, handle, time.Now().UTC().Format("2006-01-02")).Scan(&n)
	return n, err
}

// SetMemberRole меняет роль участника.
func (s *Store) SetMemberRole(ctx context.Context, hub, handle, role string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE memberships SET role = ? WHERE hub = ? AND handle = ? AND left_at IS NULL`, role, hub, handle)
	return err
}

// RemoveMember помечает участника ушедшим (строку contacts.md убирает сервис коммитом).
func (s *Store) RemoveMember(ctx context.Context, hub, handle string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE memberships SET left_at = ?, in_contacts = 0 WHERE hub = ? AND handle = ? AND left_at IS NULL`, now(), hub, handle)
	return err
}

// DeleteAccount удаляет аккаунт: токены, курсоры, приглашения; членства помечаются ушедшими.
// Письма в хабах остаются — это история.
func (s *Store) DeleteAccount(ctx context.Context, handle string) error {
	for _, q := range []string{
		`UPDATE tokens SET revoked_at = ? WHERE handle = ? AND revoked_at IS NULL`,
		`UPDATE memberships SET left_at = ? WHERE handle = ? AND left_at IS NULL`,
	} {
		if _, err := s.db.ExecContext(ctx, q, now(), handle); err != nil {
			return err
		}
	}
	for _, q := range []string{
		`DELETE FROM cursors_seen WHERE handle = ?`, `DELETE FROM mutes WHERE handle = ?`, `DELETE FROM pairing_codes WHERE handle = ?`,
		`DELETE FROM invites WHERE created_by = ?`, `DELETE FROM telegram_chats WHERE handle = ?`, `DELETE FROM telegram_mutes WHERE handle = ?`, `DELETE FROM approvals WHERE handle = ?`,
		`DELETE FROM idem WHERE handle = ?`, `DELETE FROM webhooks WHERE bot = ?`, `DELETE FROM login_links WHERE handle = ?`, `DELETE FROM telegram_codes WHERE handle = ?`,
		`DELETE FROM agents WHERE handle = ?`, `DELETE FROM slot_init WHERE handle = ?`, `DELETE FROM web_seen WHERE handle = ?`, `DELETE FROM told WHERE handle = ?`, `DELETE FROM reminded WHERE handle = ?`, `DELETE FROM hints WHERE handle = ?`, `DELETE FROM agent_ctl WHERE handle = ?`, `DELETE FROM group_members WHERE handle = ?`, `DELETE FROM sso_identities WHERE handle = ?`, `DELETE FROM mail_cursors WHERE handle = ?`,
		`DELETE FROM accounts WHERE handle = ?`,
	} {
		if _, err := s.db.ExecContext(ctx, q, handle); err != nil {
			return err
		}
	}
	// логин больше не выдаётся: с ним новому владельцу достались бы боты и упоминания прежнего
	return s.RetireHandle(ctx, handle)
}
