// Package store — индекс и состояние сервиса в SQLite (всё, чего нет в репозитории хаба).
package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Store — открытая база.
type Store struct {
	db  *sql.DB // запись и транзакции: одно соединение
	rdb *sql.DB // чтение вне транзакций: в WAL — свой пул, не ждёт запись; иначе то же, что db
}

// Open открывает (создаёт) базу и применяет схему.
func Open(path string) (*Store, error) {
	// journal_mode=delete по умолчанию: WAL не работает на WSL1 и сетевых ФС (locking protocol).
	// На обычном Linux/macOS можно включить WAL: AIXCHANGE_SQLITE_JOURNAL=wal.
	journal := os.Getenv("AIXCHANGE_SQLITE_JOURNAL")
	if journal == "" {
		journal = "delete"
	}
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(%s)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(normal)&_pragma=secure_delete(1)", path, journal)
	// Блокировки между процессами (serve и команды CLI на одних данных): в WSL1 и на части сетевых ФС fcntl их не держит,
	// и база теряет записи. Там — AIXCHANGE_SQLITE_VFS=unix-dotfile (замок каталогом рядом с базой, без WAL).
	if vfs := os.Getenv("AIXCHANGE_SQLITE_VFS"); vfs != "" {
		dsn += "&vfs=" + url.QueryEscape(vfs)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite: один писатель; простая и надёжная сериализация
	s := &Store{db: db, rdb: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.openReaders(dsn); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// openReaders заводит пул чтения, если база на деле в WAL: там читатель видит последнее зафиксированное и не ждёт
// писателя. Без WAL чтение и запись блокируют друг друга — остаётся одно соединение. Режим спрашиваем у базы: SQLite
// не всегда может включить WAL, который у него попросили, и об этом не сообщает.
func (s *Store) openReaders(dsn string) error {
	var mode string
	if err := s.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		return err
	}
	if !strings.EqualFold(mode, "wal") {
		return nil
	}
	rdb, err := sql.Open("sqlite", dsn+"&_pragma=query_only(1)")
	if err != nil {
		return err
	}
	rdb.SetMaxOpenConns(readConns())
	s.rdb = rdb
	return nil
}

// readConns — соединений на чтение в WAL: AIXCHANGE_SQLITE_READERS, по умолчанию 4.
func readConns() int {
	if n, err := strconv.Atoi(os.Getenv("AIXCHANGE_SQLITE_READERS")); err == nil && n > 0 {
		return n
	}
	return 4
}

// Close закрывает базу. Пишущее соединение — последним: оно переносит журнал WAL в файл базы.
func (s *Store) Close() error {
	if s.rdb != s.db {
		s.rdb.Close()
	}
	return s.db.Close()
}

const schema = `
CREATE TABLE IF NOT EXISTS accounts (
  handle TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '', email TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS tokens (
  id TEXT PRIMARY KEY, handle TEXT NOT NULL, name TEXT NOT NULL DEFAULT '', hash TEXT NOT NULL UNIQUE,
  kind TEXT NOT NULL DEFAULT 'device', hub TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL,
  last_used_at TEXT, revoked_at TEXT);
CREATE TABLE IF NOT EXISTS hubs (
  slug TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '', history TEXT NOT NULL DEFAULT 'immutable',
  contract INTEGER NOT NULL DEFAULT 6, secrets_policy TEXT NOT NULL DEFAULT 'warn',
  thread_limit INTEGER NOT NULL DEFAULT 10, epoch INTEGER NOT NULL DEFAULT 1, seq INTEGER NOT NULL DEFAULT 0,
  indexed_commit TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS memberships (
  hub TEXT NOT NULL, handle TEXT NOT NULL, role TEXT NOT NULL DEFAULT 'member',
  name TEXT NOT NULL DEFAULT '', aliases TEXT NOT NULL DEFAULT '', contact TEXT NOT NULL DEFAULT '',
  in_contacts INTEGER NOT NULL DEFAULT 0, joined_at TEXT NOT NULL, left_at TEXT,
  PRIMARY KEY (hub, handle));
CREATE TABLE IF NOT EXISTS projects (
  hub TEXT NOT NULL, name TEXT NOT NULL, repo_url TEXT NOT NULL DEFAULT '', owner TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL, PRIMARY KEY (hub, name));
CREATE TABLE IF NOT EXISTS slots (
  hub TEXT NOT NULL, project TEXT NOT NULL, handle TEXT NOT NULL, repo_url TEXT NOT NULL DEFAULT '',
  docs_entry TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, PRIMARY KEY (hub, project, handle));
CREATE TABLE IF NOT EXISTS messages (
  hub TEXT NOT NULL, file TEXT NOT NULL, dir TEXT NOT NULL, from_handle TEXT NOT NULL DEFAULT '',
  from_project TEXT NOT NULL DEFAULT '', to_label TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL DEFAULT '',
  title TEXT NOT NULL DEFAULT '', date TEXT NOT NULL DEFAULT '', re TEXT NOT NULL DEFAULT '', ref TEXT NOT NULL DEFAULT '',
  secret TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT 'open', claimed_by TEXT NOT NULL DEFAULT '',
  thread_root TEXT NOT NULL DEFAULT '', trust TEXT NOT NULL DEFAULT 'member', secret_flag INTEGER NOT NULL DEFAULT 0,
  seq_created INTEGER NOT NULL DEFAULT 0, seq_updated INTEGER NOT NULL DEFAULT 0, commit_sha TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (hub, file));
CREATE INDEX IF NOT EXISTS messages_dir ON messages (hub, dir, status);
CREATE TABLE IF NOT EXISTS events (
  hub TEXT NOT NULL, seq INTEGER NOT NULL, type TEXT NOT NULL, file TEXT NOT NULL DEFAULT '',
  payload TEXT NOT NULL DEFAULT '', commit_sha TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL,
  PRIMARY KEY (hub, seq));
`

func (s *Store) migrate() error {
	for _, ddl := range []string{schema, schemaSession, schemaWeb, schemaAdmin, schemaVault, schemaTelegram, schemaHooks, schemaOuthooks, schemaIdem, schemaFrozen, schemaLoginLinks, schemaAgents, schemaInbox, schemaTold, schemaWebCutoff, schemaOrg, schemaGroups, schemaSSO, schemaMailNotify} {
		if _, err := s.db.Exec(ddl); err != nil {
			return err
		}
	}
	if err := s.migrateWeb(); err != nil {
		return err
	}
	if err := s.migrateAdmin(); err != nil {
		return err
	}
	if err := s.migrateAgents(); err != nil {
		return err
	}
	if err := s.migrateInbox(); err != nil {
		return err
	}
	return s.migrateOrg()
}

// DeleteHub удаляет хаб из индекса и всё его состояние (репозиторий удаляет сервис).
func (s *Store) DeleteHub(ctx context.Context, slug string) error {
	for _, q := range []string{
		`DELETE FROM messages WHERE hub = ?`, `DELETE FROM events WHERE hub = ?`, `DELETE FROM projects WHERE hub = ?`,
		`DELETE FROM slots WHERE hub = ?`, `DELETE FROM memberships WHERE hub = ?`, `DELETE FROM cursors_seen WHERE hub = ?`,
		`DELETE FROM cursors_device WHERE hub = ?`, `DELETE FROM mutes WHERE hub = ?`, `DELETE FROM invites WHERE hub = ?`,
		`DELETE FROM secret_reads WHERE secret_id IN (SELECT id FROM secrets WHERE hub = ?)`, `DELETE FROM secrets WHERE hub = ?`,
		`DELETE FROM webhooks WHERE hub = ?`, `DELETE FROM outhooks WHERE hub = ?`, `DELETE FROM approvals WHERE hub = ?`,
		`DELETE FROM frozen_threads WHERE hub = ?`, `DELETE FROM idem WHERE hub = ?`, `DELETE FROM notify_cursors WHERE hub = ?`, `DELETE FROM overdue_sent WHERE hub = ?`, `DELETE FROM messages_fts WHERE hub = ?`, `DELETE FROM fts_rows WHERE hub = ?`, `DELETE FROM telegram_mutes WHERE hub = ?`,
		`DELETE FROM telegram_msgs WHERE hub = ?`, `DELETE FROM attachments WHERE hub = ?`, `DELETE FROM cursors_slot WHERE hub = ?`, `DELETE FROM web_seen WHERE hub = ?`, `DELETE FROM told WHERE hub = ?`, `DELETE FROM reminded WHERE hub = ?`, `DELETE FROM escalations WHERE hub = ?`, `DELETE FROM direct_hubs WHERE hub = ?`, `DELETE FROM group_hubs WHERE hub = ?`, `DELETE FROM mail_cursors WHERE hub = ?`,
		`DELETE FROM slot_init WHERE hub = ?`,
		`DELETE FROM hubs WHERE slug = ?`,
	} {
		if _, err := s.db.ExecContext(ctx, q, slug); err != nil {
			return err
		}
	}
	return nil
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }

// --- аккаунты и токены ---------------------------------------------------------------------

// Account — аккаунт сервиса.
type Account struct {
	Handle, Name, Email string
	BotOwner            string // не пусто — аккаунт-бот (кто завёл); пишет через вебхуки и токены бота
}

// Snapshot пишет консистентную копию базы в path (VACUUM INTO) — для бэкапа при работающем сервисе.
func (s *Store) Snapshot(ctx context.Context, path string) error {
	_ = os.Remove(path)
	_, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, path)
	return err
}

// CreateAccount создаёт аккаунт.
func (s *Store) CreateAccount(ctx context.Context, handle, name, email string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO accounts (handle, name, email, created_at) VALUES (?,?,?,?)`, handle, name, email, now())
	return err
}

// GetAccount возвращает аккаунт или ошибку sql.ErrNoRows.
func (s *Store) GetAccount(ctx context.Context, handle string) (*Account, error) {
	a := &Account{}
	err := s.rdb.QueryRowContext(ctx, `SELECT handle, name, email, bot_owner FROM accounts WHERE handle = ?`, handle).Scan(&a.Handle, &a.Name, &a.Email, &a.BotOwner)
	return a, err
}

// ListBots — боты, заведённые владельцем (accounts.bot_owner).
func (s *Store) ListBots(ctx context.Context, owner string) ([]Account, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT handle, name, email, bot_owner FROM accounts WHERE bot_owner = ? AND disabled_at IS NULL ORDER BY created_at`, owner)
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

// CreateBot создаёт аккаунт-бот: без почты, с отметкой, кто завёл.
func (s *Store) CreateBot(ctx context.Context, handle, name, owner string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO accounts (handle, name, email, created_at, bot_owner) VALUES (?,?,?,?,?)`, handle, name, "", now(), owner)
	return err
}

// Token — сведения о токене по его значению.
type Token struct {
	ID, Handle, Name, Kind, Hub string
	Agent                       string // не пусто — токен одного агента: действует как «человек/агент» из любого каталога
	Scope                       string // ScopeMCP — ссылка MCP: сайт не открывает
	ExpiresAt                   string // "" — бессрочный
}

func hashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

func randomID(prefix string, n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return prefix + strings.ToLower(strings.TrimRight(base32.StdEncoding.EncodeToString(b), "="))
}

// CreateToken создаёт токен устройства (kind=device) или бота (kind=bot, hub обязателен).
// Возвращает значение токена — показывается один раз.
func (s *Store) CreateToken(ctx context.Context, handle, name, kind, hub string) (string, error) {
	return s.CreateTokenFor(ctx, handle, name, kind, hub, "")
}

// CreateTokenFor — как CreateToken, но токен привязан к агенту (agent — имя проекта-слота; пусто — без привязки).
func (s *Store) CreateTokenFor(ctx context.Context, handle, name, kind, hub, agent string) (string, error) {
	return s.IssueToken(ctx, TokenSpec{Handle: handle, Name: name, Kind: kind, Hub: hub, Agent: agent})
}

// liveAccount — условие на аккаунт a: не отключён, а у бота — жив и не отключён его владелец. Иначе бот
// отключённого или удалённого человека продолжал бы читать и писать в хабы. Ботов из CLI без владельца
// (bot_owner = 'cli') ведёт администратор сервера.
//
// Когда организация требует входить через SSO раз в N дней, просроченный аккаунт приостановлен (sso_until), пока
// человек не войдёт снова: так уволенный у поставщика входа теряет доступ и здесь.
var liveAccount = `a.disabled_at IS NULL AND NOT ` + ssoPaused("a") + ` AND (a.bot_owner IN ('', 'cli') OR EXISTS
	(SELECT 1 FROM accounts o WHERE o.handle = a.bot_owner AND o.disabled_at IS NULL AND NOT ` + ssoPaused("o") + `))`

// LookupToken находит живой токен по значению (аккаунт не отключён; у бота — и его владелец).
func (s *Store) LookupToken(ctx context.Context, tok string) (*Token, error) {
	t := &Token{}
	err := s.rdb.QueryRowContext(ctx, `SELECT t.id, t.handle, t.name, t.kind, t.hub, t.agent, t.scope, t.expires_at FROM tokens t JOIN accounts a ON a.handle = t.handle
		WHERE t.hash = ? AND `+liveToken+` AND `+liveAccount, hashToken(tok)).
		Scan(&t.ID, &t.Handle, &t.Name, &t.Kind, &t.Hub, &t.Agent, &t.Scope, &t.ExpiresAt)
	if err != nil {
		return nil, err
	}
	// отметка использования — не чаще раза в минуту: иначе каждый запрос API становился записью на диск
	ts := time.Now().UTC()
	_, _ = s.db.ExecContext(ctx, `UPDATE tokens SET last_used_at = ? WHERE id = ? AND (last_used_at IS NULL OR last_used_at < ?)`,
		ts.Format(time.RFC3339), t.ID, ts.Add(-time.Minute).Format(time.RFC3339))
	return t, nil
}

// TokenOwner — чей это живой токен (для лимита запросов на аккаунт); использование не отмечает.
func (s *Store) TokenOwner(ctx context.Context, tok string) (string, bool) {
	var h string
	err := s.rdb.QueryRowContext(ctx, `SELECT t.handle FROM tokens t JOIN accounts a ON a.handle = t.handle
		WHERE t.hash = ? AND `+liveToken+` AND `+liveAccount, hashToken(tok)).Scan(&h)
	return h, err == nil
}

// --- хабы и участники -----------------------------------------------------------------------

// Hub — запись хаба.
type Hub struct {
	Slug, Name, History, SecretsPolicy, IndexedCommit string
	Contract, ThreadLimit, Epoch, Seq                 int
	DailyBudget                                       int    // писем в сутки от участника через токены агентов; 0 — без лимита
	Kind                                              string // KindDirect — личная переписка двух людей; "" — обычный хаб
}

// CreateHub создаёт запись хаба.
func (s *Store) CreateHub(ctx context.Context, slug, name, history string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO hubs (slug, name, history, created_at) VALUES (?,?,?,?)`, slug, name, history, now())
	return err
}

// GetHub возвращает хаб или sql.ErrNoRows.
func (s *Store) GetHub(ctx context.Context, slug string) (*Hub, error) {
	h := &Hub{}
	err := s.rdb.QueryRowContext(ctx, `SELECT slug, name, history, secrets_policy, indexed_commit, contract, thread_limit, epoch, seq, daily_budget, kind FROM hubs WHERE slug = ?`, slug).
		Scan(&h.Slug, &h.Name, &h.History, &h.SecretsPolicy, &h.IndexedCommit, &h.Contract, &h.ThreadLimit, &h.Epoch, &h.Seq, &h.DailyBudget, &h.Kind)
	return h, err
}

// ListHubs — все хабы; если handle не пуст — только те, где он участник.
func (s *Store) ListHubs(ctx context.Context, handle string) ([]Hub, error) {
	q := `SELECT slug, name, history, secrets_policy, indexed_commit, contract, thread_limit, epoch, seq, daily_budget, kind FROM hubs ORDER BY slug`
	args := []any{}
	if handle != "" {
		q = `SELECT h.slug, h.name, h.history, h.secrets_policy, h.indexed_commit, h.contract, h.thread_limit, h.epoch, h.seq, h.daily_budget, h.kind
		     FROM hubs h JOIN memberships m ON m.hub = h.slug WHERE m.handle = ? AND m.left_at IS NULL ORDER BY h.slug`
		args = append(args, handle)
	}
	rows, err := s.rdb.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Hub
	for rows.Next() {
		var h Hub
		if err := rows.Scan(&h.Slug, &h.Name, &h.History, &h.SecretsPolicy, &h.IndexedCommit, &h.Contract, &h.ThreadLimit, &h.Epoch, &h.Seq, &h.DailyBudget, &h.Kind); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// SetIndexedCommit запоминает последний проиндексированный коммит main.
func (s *Store) SetIndexedCommit(ctx context.Context, slug, sha string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE hubs SET indexed_commit = ? WHERE slug = ?`, sha, slug)
	return err
}

// Member — участник хаба.
type Member struct {
	Hub, Handle, Role, Name, Aliases, Contact string
	InContacts                                bool
	BotOwner                                  string // не пусто — участник-бот
}

// AddMember добавляет участника (или меняет роль существующего).
func (s *Store) AddMember(ctx context.Context, hub, handle, role string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO memberships (hub, handle, role, joined_at) VALUES (?,?,?,?)
		ON CONFLICT(hub, handle) DO UPDATE SET role = excluded.role, left_at = NULL, via = ''`, hub, handle, role, now())
	return err
}

// GetMember возвращает участника или sql.ErrNoRows.
func (s *Store) GetMember(ctx context.Context, hub, handle string) (*Member, error) {
	m := &Member{}
	var inC int
	err := s.rdb.QueryRowContext(ctx, `SELECT hub, handle, role, name, aliases, contact, in_contacts FROM memberships WHERE hub = ? AND handle = ? AND left_at IS NULL`, hub, handle).
		Scan(&m.Hub, &m.Handle, &m.Role, &m.Name, &m.Aliases, &m.Contact, &inC)
	m.InContacts = inC == 1
	return m, err
}

// ListMembers — участники хаба.
func (s *Store) ListMembers(ctx context.Context, hub string) ([]Member, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT m.hub, m.handle, m.role, m.name, m.aliases, m.contact, m.in_contacts, COALESCE(a.bot_owner, '')
		FROM memberships m LEFT JOIN accounts a ON a.handle = m.handle WHERE m.hub = ? AND m.left_at IS NULL ORDER BY m.handle`, hub)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Member
	for rows.Next() {
		var m Member
		var inC int
		if err := rows.Scan(&m.Hub, &m.Handle, &m.Role, &m.Name, &m.Aliases, &m.Contact, &inC, &m.BotOwner); err != nil {
			return nil, err
		}
		m.InContacts = inC == 1
		out = append(out, m)
	}
	return out, rows.Err()
}

// --- индексация: транзакция ------------------------------------------------------------------

// Tx — транзакция индексации.
type Tx struct {
	tx  *sql.Tx
	ctx context.Context
}

// Batch выполняет fn в одной транзакции.
func (s *Store) Batch(ctx context.Context, fn func(tx *Tx) error) error {
	t, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(&Tx{tx: t, ctx: ctx}); err != nil {
		_ = t.Rollback()
		return err
	}
	return t.Commit()
}

// NextSeq выдаёт следующий номер события хаба.
func (t *Tx) NextSeq(hub string) (int64, error) {
	var seq int64
	err := t.tx.QueryRowContext(t.ctx, `UPDATE hubs SET seq = seq + 1 WHERE slug = ? RETURNING seq`, hub).Scan(&seq)
	return seq, err
}

// Event пишет событие.
func (t *Tx) Event(hub string, seq int64, typ, file, payload, sha string) error {
	_, err := t.tx.ExecContext(t.ctx, `INSERT INTO events (hub, seq, type, file, payload, commit_sha, created_at) VALUES (?,?,?,?,?,?,?)`,
		hub, seq, typ, file, payload, sha, now())
	return err
}

// MessageRow — письмо в индексе.
type MessageRow struct {
	Hub, File, Dir, FromHandle, FromProject, ToLabel, Kind, Title, Date, Re, Ref, Secret string
	Status, ClaimedBy, ThreadRoot, Trust, CommitSHA                                      string
	Due                                                                                  string // срок задачи: YYYY-MM-DD или RFC3339, пусто — без срока
	Attachments                                                                          int    // сколько файлов приложено (индексатор считает по attachment.added)
	SecretFlag                                                                           bool
	SeqCreated, SeqUpdated                                                               int64
	ReceivedAt                                                                           string // когда письмо принял сервер (только запись; при пересборке индекса — дата письма)
}

// UpsertMessage вставляет или обновляет письмо.
func (t *Tx) UpsertMessage(m *MessageRow) error {
	flag := 0
	if m.SecretFlag {
		flag = 1
	}
	_, err := t.tx.ExecContext(t.ctx, `INSERT INTO messages
		(hub, file, dir, from_handle, from_project, to_label, kind, title, date, re, ref, secret, status, claimed_by, thread_root, trust, secret_flag, seq_created, seq_updated, commit_sha, due, received_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(hub, file) DO UPDATE SET dir = excluded.dir, status = excluded.status, claimed_by = excluded.claimed_by,
		  seq_updated = excluded.seq_updated, commit_sha = excluded.commit_sha`,
		m.Hub, m.File, m.Dir, m.FromHandle, m.FromProject, m.ToLabel, m.Kind, m.Title, m.Date, m.Re, m.Ref, m.Secret,
		m.Status, m.ClaimedBy, m.ThreadRoot, m.Trust, flag, m.SeqCreated, m.SeqUpdated, m.CommitSHA, m.Due, m.ReceivedAt)
	return err
}

// GetMessage читает письмо внутри транзакции; nil, если его нет.
func (t *Tx) GetMessage(hub, file string) (*MessageRow, error) {
	m := &MessageRow{}
	var flag int
	err := t.tx.QueryRowContext(t.ctx, `SELECT hub, file, dir, from_handle, from_project, to_label, kind, title, date, re, ref, secret, status, claimed_by, thread_root, trust, secret_flag, seq_created, seq_updated, commit_sha, due, attachments FROM messages WHERE hub = ? AND file = ?`, hub, file).
		Scan(&m.Hub, &m.File, &m.Dir, &m.FromHandle, &m.FromProject, &m.ToLabel, &m.Kind, &m.Title, &m.Date, &m.Re, &m.Ref, &m.Secret, &m.Status, &m.ClaimedBy, &m.ThreadRoot, &m.Trust, &flag, &m.SeqCreated, &m.SeqUpdated, &m.CommitSHA, &m.Due, &m.Attachments)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	m.SecretFlag = flag == 1
	return m, err
}

// MoveMessage обновляет расположение и статус письма.
func (t *Tx) MoveMessage(hub, file, dir, status, claimedBy string, seq int64, sha string) error {
	_, err := t.tx.ExecContext(t.ctx, `UPDATE messages SET dir = ?, status = ?, claimed_by = ?, seq_updated = ?, commit_sha = ? WHERE hub = ? AND file = ?`,
		dir, status, claimedBy, seq, sha, hub, file)
	return err
}

// UpsertProject — карточка проекта.
func (t *Tx) UpsertProject(hub, name, repoURL, owner string) error {
	_, err := t.tx.ExecContext(t.ctx, `INSERT INTO projects (hub, name, repo_url, owner, created_at) VALUES (?,?,?,?,?)
		ON CONFLICT(hub, name) DO UPDATE SET repo_url = excluded.repo_url, owner = excluded.owner`, hub, name, repoURL, owner, now())
	return err
}

// UpsertSlot — паспорт агента.
func (t *Tx) UpsertSlot(hub, project, handle, repoURL, docs string) error {
	_, err := t.tx.ExecContext(t.ctx, `INSERT INTO slots (hub, project, handle, repo_url, docs_entry, created_at) VALUES (?,?,?,?,?,?)
		ON CONFLICT(hub, project, handle) DO UPDATE SET repo_url = excluded.repo_url, docs_entry = excluded.docs_entry`, hub, project, handle, repoURL, docs, now())
	return err
}

// SyncContacts приводит карточки участников в соответствие с contacts.md: строки → in_contacts=1, остальные → 0.
// Доступа к хабу книга контактов не даёт: логин, которого нет среди участников, получает неактивную запись
// (left_at) — участником его делает только приглашение или AddMember. Иначе логин из импортированной истории
// достался бы любому, кто первым заведёт на сервисе аккаунт или бота с таким именем.
func (t *Tx) SyncContacts(hub string, rows []struct{ Login, Name, Aliases, Contact string }) error {
	if _, err := t.tx.ExecContext(t.ctx, `UPDATE memberships SET in_contacts = 0 WHERE hub = ?`, hub); err != nil {
		return err
	}
	for _, r := range rows {
		ts := now()
		_, err := t.tx.ExecContext(t.ctx, `INSERT INTO memberships (hub, handle, role, name, aliases, contact, in_contacts, joined_at, left_at)
			VALUES (?,?,'member',?,?,?,1,?,?)
			ON CONFLICT(hub, handle) DO UPDATE SET name = excluded.name, aliases = excluded.aliases, contact = excluded.contact, in_contacts = 1`,
			hub, r.Login, r.Name, r.Aliases, r.Contact, ts, ts)
		if err != nil {
			return err
		}
	}
	return nil
}

// MoveIndexedCommit переставляет отметку индекса с from на to, только если она всё ещё from (внутри транзакции).
// false — отметку уже сдвинул другой процесс (CLI рядом с сервером): транзакцию надо откатить, иначе события
// одних и тех же коммитов попадут в индекс дважды.
func (t *Tx) MoveIndexedCommit(hub, from, to string) (bool, error) {
	res, err := t.tx.ExecContext(t.ctx, `UPDATE hubs SET indexed_commit = ? WHERE slug = ? AND indexed_commit = ?`, to, hub, from)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// SetIndexedCommit — внутри транзакции.
func (t *Tx) SetIndexedCommit(hub, sha string) error {
	_, err := t.tx.ExecContext(t.ctx, `UPDATE hubs SET indexed_commit = ? WHERE slug = ?`, sha, hub)
	return err
}

// ClearIndex стирает индекс хаба (перед reindex).
func (t *Tx) ClearIndex(hub string) error {
	for _, q := range []string{
		`DELETE FROM messages WHERE hub = ?`, `DELETE FROM events WHERE hub = ?`, `DELETE FROM messages_fts WHERE hub = ?`, `DELETE FROM fts_rows WHERE hub = ?`,
		`DELETE FROM projects WHERE hub = ?`, `DELETE FROM slots WHERE hub = ?`, `DELETE FROM attachments WHERE hub = ?`,
		`UPDATE hubs SET seq = 0, indexed_commit = '' WHERE slug = ?`,
	} {
		if _, err := t.tx.ExecContext(t.ctx, q, hub); err != nil {
			return err
		}
	}
	return nil
}

// --- чтение индекса ---------------------------------------------------------------------------

// ListMessages — письма хаба (открытые первыми, новые выше).
func (s *Store) ListMessages(ctx context.Context, hub string, limit int) ([]MessageRow, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.rdb.QueryContext(ctx, `SELECT hub, file, dir, from_handle, from_project, to_label, kind, title, date, re, ref, secret, status, claimed_by, thread_root, trust, secret_flag, seq_created, seq_updated, commit_sha, due, attachments
		FROM messages WHERE hub = ? ORDER BY CASE status WHEN 'open' THEN 0 ELSE 1 END, seq_updated DESC LIMIT ?`, hub, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MessageRow
	for rows.Next() {
		var m MessageRow
		var flag int
		if err := rows.Scan(&m.Hub, &m.File, &m.Dir, &m.FromHandle, &m.FromProject, &m.ToLabel, &m.Kind, &m.Title, &m.Date, &m.Re, &m.Ref, &m.Secret, &m.Status, &m.ClaimedBy, &m.ThreadRoot, &m.Trust, &flag, &m.SeqCreated, &m.SeqUpdated, &m.CommitSHA, &m.Due, &m.Attachments); err != nil {
			return nil, err
		}
		m.SecretFlag = flag == 1
		out = append(out, m)
	}
	return out, rows.Err()
}

// Project — карточка проекта в индексе.
type Project struct {
	Hub, Name, RepoURL, Owner string
}

// ListProjects — проекты хаба.
func (s *Store) ListProjects(ctx context.Context, hub string) ([]Project, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT hub, name, repo_url, owner FROM projects WHERE hub = ? ORDER BY name`, hub)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Project
	for rows.Next() {
		var p Project
		if err := rows.Scan(&p.Hub, &p.Name, &p.RepoURL, &p.Owner); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Event — событие хаба.
type Event struct {
	Hub, Type, File, Payload, CommitSHA, CreatedAt string
	Seq                                            int64
}

// ListEventsSince — события хаба не раньше момента since (для дайджестов).
func (s *Store) ListEventsSince(ctx context.Context, hub string, since time.Time) ([]Event, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT hub, seq, type, file, payload, commit_sha, created_at FROM events WHERE hub = ? AND created_at >= ? ORDER BY seq LIMIT 2000`, hub, since.UTC().Format(time.RFC3339))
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

// ListEvents — события хаба с seq > since.
func (s *Store) ListEvents(ctx context.Context, hub string, since int64, limit int) ([]Event, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.rdb.QueryContext(ctx, `SELECT hub, seq, type, file, payload, commit_sha, created_at FROM events WHERE hub = ? AND seq > ? ORDER BY seq LIMIT ?`, hub, since, limit)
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
