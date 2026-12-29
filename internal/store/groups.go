package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Группы организации: «отдел → хабы и роли». Человек в группе состоит в её хабах; вышел из группы — вышел и из
// хабов, куда попал только через неё. Участников добавляет администратор или приносит вход через SSO.
const schemaGroups = `
CREATE TABLE IF NOT EXISTS groups (name TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT '', sso_name TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS group_members (
  grp TEXT NOT NULL, handle TEXT NOT NULL, source TEXT NOT NULL DEFAULT 'manual', at TEXT NOT NULL, PRIMARY KEY (grp, handle, source));
CREATE INDEX IF NOT EXISTS group_members_handle ON group_members (handle);
CREATE TABLE IF NOT EXISTS group_hubs (grp TEXT NOT NULL, hub TEXT NOT NULL, role TEXT NOT NULL DEFAULT 'member', PRIMARY KEY (grp, hub));
`

// Откуда человек в группе.
const (
	SourceManual = "manual" // добавил администратор
	SourceSSO    = "sso"    // так сказал поставщик входа; обновляется при каждом входе
)

// Group — группа со счётчиками и составом.
type Group struct {
	Name, Title, SSOName string
	Members              []GroupMember
	Hubs                 []GroupHub
}

// GroupMember — человек группы; Manual и SSO — откуда он в ней (может быть и то и другое).
type GroupMember struct {
	Handle, Name string
	Manual, SSO  bool
}

// GroupHub — хаб группы и роль в нём.
type GroupHub struct{ Hub, Role string }

// PutGroup создаёт группу или меняет её название и имя в SSO.
func (s *Store) PutGroup(ctx context.Context, name, title, ssoName string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO groups (name, title, sso_name, created_at) VALUES (?,?,?,?)
		ON CONFLICT(name) DO UPDATE SET title = excluded.title, sso_name = excluded.sso_name`, name, title, ssoName, now())
	return err
}

// DeleteGroup удаляет группу; участие в хабах пересчитывает сервис.
func (s *Store) DeleteGroup(ctx context.Context, name string) error {
	return s.Batch(ctx, func(t *Tx) error {
		for _, q := range []string{`DELETE FROM group_members WHERE grp = ?`, `DELETE FROM group_hubs WHERE grp = ?`, `DELETE FROM groups WHERE name = ?`} {
			if _, err := t.tx.ExecContext(t.ctx, q, name); err != nil {
				return err
			}
		}
		return nil
	})
}

// GetGroup — группа с составом и хабами; nil — нет такой.
func (s *Store) GetGroup(ctx context.Context, name string) (*Group, error) {
	g := &Group{}
	err := s.rdb.QueryRowContext(ctx, `SELECT name, title, sso_name FROM groups WHERE name = ?`, name).Scan(&g.Name, &g.Title, &g.SSOName)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.rdb.QueryContext(ctx, `SELECT m.handle, COALESCE(a.name, ''), MAX(m.source = 'manual'), MAX(m.source = 'sso') FROM group_members m
		LEFT JOIN accounts a ON a.handle = m.handle WHERE m.grp = ? GROUP BY m.handle ORDER BY m.handle`, name)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var m GroupMember
		if err := rows.Scan(&m.Handle, &m.Name, &m.Manual, &m.SSO); err != nil {
			rows.Close()
			return nil, err
		}
		g.Members = append(g.Members, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	hubs, err := s.rdb.QueryContext(ctx, `SELECT hub, role FROM group_hubs WHERE grp = ? ORDER BY hub`, name)
	if err != nil {
		return nil, err
	}
	defer hubs.Close()
	for hubs.Next() {
		var h GroupHub
		if err := hubs.Scan(&h.Hub, &h.Role); err != nil {
			return nil, err
		}
		g.Hubs = append(g.Hubs, h)
	}
	return g, hubs.Err()
}

// ListGroups — все группы с составом.
func (s *Store) ListGroups(ctx context.Context) ([]Group, error) {
	names, err := s.strings(ctx, `SELECT name FROM groups ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var out []Group
	for _, n := range names {
		g, err := s.GetGroup(ctx, n)
		if err != nil {
			return nil, err
		}
		if g != nil {
			out = append(out, *g)
		}
	}
	return out, nil
}

func (s *Store) strings(ctx context.Context, q string, args ...any) ([]string, error) {
	rows, err := s.rdb.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// AddGroupMember добавляет человека в группу; RemoveGroupMember убирает (source "" — откуда бы он ни был).
func (s *Store) AddGroupMember(ctx context.Context, group, handle, source string) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO group_members (grp, handle, source, at) VALUES (?,?,?,?)`, group, handle, source, now())
	return err
}

// RemoveGroupMember убирает человека из группы; source "" — все источники.
func (s *Store) RemoveGroupMember(ctx context.Context, group, handle, source string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM group_members WHERE grp = ? AND handle = ? AND (? = '' OR source = ?)`, group, handle, source, source)
	return err
}

// GroupsOf — группы человека.
func (s *Store) GroupsOf(ctx context.Context, handle string) ([]string, error) {
	return s.strings(ctx, `SELECT DISTINCT grp FROM group_members WHERE handle = ? ORDER BY grp`, handle)
}

// SetSSOGroups приводит членство из SSO к списку имён групп у поставщика входа. true — что-то изменилось.
func (s *Store) SetSSOGroups(ctx context.Context, handle string, ssoNames []string) (bool, error) {
	want := map[string]bool{}
	if len(ssoNames) > 0 {
		args := make([]any, len(ssoNames))
		for i, n := range ssoNames {
			args[i] = n
		}
		list, err := s.strings(ctx, `SELECT name FROM groups WHERE sso_name <> '' AND sso_name IN (`+strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")+`)`, args...)
		if err != nil {
			return false, err
		}
		for _, n := range list {
			want[n] = true
		}
	}
	have, err := s.strings(ctx, `SELECT grp FROM group_members WHERE handle = ? AND source = ?`, handle, SourceSSO)
	if err != nil {
		return false, err
	}
	changed := false
	for _, g := range have {
		if want[g] {
			delete(want, g)
			continue
		}
		if err := s.RemoveGroupMember(ctx, g, handle, SourceSSO); err != nil {
			return false, err
		}
		changed = true
	}
	for g := range want {
		if err := s.AddGroupMember(ctx, g, handle, SourceSSO); err != nil {
			return false, err
		}
		changed = true
	}
	return changed, nil
}

// SetGroupHub даёт группе хаб с ролью; role "" — убирает.
func (s *Store) SetGroupHub(ctx context.Context, group, hub, role string) error {
	if role == "" {
		_, err := s.db.ExecContext(ctx, `DELETE FROM group_hubs WHERE grp = ? AND hub = ?`, group, hub)
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO group_hubs (grp, hub, role) VALUES (?,?,?) ON CONFLICT(grp, hub) DO UPDATE SET role = excluded.role`, group, hub, role)
	return err
}

// GroupHubsOf — хабы, положенные человеку по его группам: хаб → роль (старшая из групп).
func (s *Store) GroupHubsOf(ctx context.Context, handle string) (map[string]string, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT h.hub, MAX(h.role = 'admin') FROM group_hubs h JOIN group_members m ON m.grp = h.grp
		JOIN hubs x ON x.slug = h.hub WHERE m.handle = ? GROUP BY h.hub`, handle)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var hub string
		var admin bool
		if err := rows.Scan(&hub, &admin); err != nil {
			return nil, err
		}
		out[hub] = "member"
		if admin {
			out[hub] = "admin"
		}
	}
	return out, rows.Err()
}

// ViaGroup — участия, полученные через группы: хаб → роль. Вступивший сам или по приглашению сюда не входит.
func (s *Store) ViaGroup(ctx context.Context, handle string) (map[string]string, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT hub, role FROM memberships WHERE handle = ? AND via = 'group' AND left_at IS NULL`, handle)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var hub, role string
		if err := rows.Scan(&hub, &role); err != nil {
			return nil, err
		}
		out[hub] = role
	}
	return out, rows.Err()
}

// SetMemberVia отмечает, что участник попал в хаб через группу (via = "group") или сам ("").
func (s *Store) SetMemberVia(ctx context.Context, hub, handle, via string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE memberships SET via = ? WHERE hub = ? AND handle = ? AND left_at IS NULL`, via, hub, handle)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%s не участник хаба %s", handle, hub)
	}
	return nil
}
