package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// Агенты аккаунта. В формате xchg агент — это человек × проект: адрес @<имя>:<человек>, каталог
// projects/<имя>/<человек>/. Агент, который живёт в репозитории, получает имя от репозитория; агенту без
// репозитория (ассистент, бот, облачная сессия) имя даёт человек — это именованный агент, запись в agents.
// Токен, привязанный к агенту (tokens.agent), всегда действует как этот агент, из какого бы каталога
// его ни вызвали: письма подписаны «человек/агент», ящик — адреса агента.
const schemaAgents = `
CREATE TABLE IF NOT EXISTS agents (
  handle TEXT NOT NULL, name TEXT NOT NULL, title TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL,
  PRIMARY KEY (handle, name));
CREATE TABLE IF NOT EXISTS slot_init (
  hub TEXT NOT NULL, handle TEXT NOT NULL, project TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL,
  PRIMARY KEY (hub, handle, project));
`

// migrateAgents — колонки привязки токена и кода подключения к агенту; старые слоты считаются «уже начавшими».
func (s *Store) migrateAgents() error {
	fresh := false
	for _, ddl := range []string{
		`ALTER TABLE tokens ADD COLUMN agent TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE pairing_codes ADD COLUMN agent TEXT NOT NULL DEFAULT ''`,
	} {
		if _, err := s.db.Exec(ddl); err == nil {
			fresh = true
		} else if !strings.Contains(err.Error(), "duplicate column") {
			return err
		}
	}
	// Участник без аккаунта (логин из contacts.md импортированного хаба) доступа не имеет: такие членства гасим,
	// иначе хаб достался бы тому, кто первым займёт этот логин.
	if _, err := s.db.Exec(`UPDATE memberships SET left_at = ? WHERE left_at IS NULL AND handle NOT IN (SELECT handle FROM accounts)`, now()); err != nil {
		return err
	}
	if fresh {
		// Агенты, которые уже читали почту до появления «льготы новому агенту», новыми не считаются:
		// их непрочитанное остаётся как было.
		for _, q := range []string{
			`INSERT OR IGNORE INTO slot_init (hub, handle, project, created_at) SELECT DISTINCT hub, handle, project, '' FROM cursors_seen`,
			`INSERT OR IGNORE INTO slot_init (hub, handle, project, created_at) SELECT hub, handle, project, '' FROM slots`,
			`INSERT OR IGNORE INTO slot_init (hub, handle, project, created_at) SELECT hub, handle, '', '' FROM memberships`,
		} {
			if _, err := s.db.Exec(q); err != nil {
				return err
			}
		}
	}
	return nil
}

// Agent — именованный агент аккаунта.
type Agent struct {
	Handle, Name, Title, CreatedAt string
}

// PutAgent заводит именованного агента или меняет его описание (title == "" описание не трогает).
func (s *Store) PutAgent(ctx context.Context, handle, name, title string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO agents (handle, name, title, created_at) VALUES (?,?,?,?)
		ON CONFLICT(handle, name) DO UPDATE SET title = CASE WHEN excluded.title != '' THEN excluded.title ELSE agents.title END`,
		handle, name, title, now())
	return err
}

// GetAgent — именованный агент; nil, если такого нет.
func (s *Store) GetAgent(ctx context.Context, handle, name string) (*Agent, error) {
	a := &Agent{}
	err := s.db.QueryRowContext(ctx, `SELECT handle, name, title, created_at FROM agents WHERE handle = ? AND name = ?`, handle, name).
		Scan(&a.Handle, &a.Name, &a.Title, &a.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return a, err
}

// ListAgents — именованные агенты аккаунта.
func (s *Store) ListAgents(ctx context.Context, handle string) ([]Agent, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT handle, name, title, created_at FROM agents WHERE handle = ? ORDER BY name`, handle)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Agent
	for rows.Next() {
		var a Agent
		if err := rows.Scan(&a.Handle, &a.Name, &a.Title, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// DeleteAgent убирает именованного агента и отзывает его токены. Паспорта и письма в хабах остаются.
func (s *Store) DeleteAgent(ctx context.Context, handle, name string) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE tokens SET revoked_at = ? WHERE handle = ? AND agent = ? AND revoked_at IS NULL`, now(), handle, name); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM agents WHERE handle = ? AND name = ?`, handle, name)
	return err
}

// SlotsOf — паспорта агентов человека во всех хабах.
func (s *Store) SlotsOf(ctx context.Context, handle string) ([]Slot, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT hub, project, handle, repo_url, docs_entry FROM slots WHERE handle = ? ORDER BY project, hub`, handle)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Slot
	for rows.Next() {
		var sl Slot
		if err := rows.Scan(&sl.Hub, &sl.Project, &sl.Handle, &sl.RepoURL, &sl.DocsEntry); err != nil {
			return nil, err
		}
		out = append(out, sl)
	}
	return out, rows.Err()
}

// HasSlot — есть ли у человека паспорт агента на проекте в хабе.
func (s *Store) HasSlot(ctx context.Context, hub, project, handle string) bool {
	var n int
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM slots WHERE hub = ? AND project = ? AND handle = ?`, hub, project, handle).Scan(&n)
	return n > 0
}

// AgentLastSent — когда каждый агент человека последний раз писал: проект → дата ("" — письма от человека).
func (s *Store) AgentLastSent(ctx context.Context, handle string) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT from_project, MAX(date), COUNT(*) FROM messages WHERE from_handle = ? GROUP BY from_project`, handle)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var p, d string
		var n int
		if err := rows.Scan(&p, &d, &n); err != nil {
			return nil, err
		}
		out[p] = d
	}
	return out, rows.Err()
}

// SlotStarted сообщает, читал ли уже этот агент (человек × проект) почту хаба, и запоминает, что теперь читал.
// Первый вызов для новой тройки возвращает false ровно один раз.
func (s *Store) SlotStarted(ctx context.Context, hub, handle, project string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO slot_init (hub, handle, project, created_at) VALUES (?,?,?,?)`, hub, handle, project, now())
	if err != nil {
		return true, err
	}
	n, _ := res.RowsAffected()
	return n == 0, nil
}

// SeenBy — проекты человека (в т. ч. "" — без проекта), чьи агенты видели письмо: отметка о прочтении или своё письмо.
func (s *Store) SeenBy(ctx context.Context, hub, handle, file string) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT project FROM cursors_seen WHERE hub = ? AND handle = ? AND file = ?`, hub, handle, file)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out[p] = true
	}
	return out, rows.Err()
}
