package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Состояние клиентов вне репозитория: курсоры прочитанного (слот × адрес × файл),
// курсор устройства (device × хаб → seq), заглушённые письма (слот × файл).
const schemaSession = `
CREATE TABLE IF NOT EXISTS cursors_seen (
  hub TEXT NOT NULL, handle TEXT NOT NULL, project TEXT NOT NULL DEFAULT '', addr TEXT NOT NULL, file TEXT NOT NULL,
  PRIMARY KEY (hub, handle, project, addr, file));
CREATE TABLE IF NOT EXISTS cursors_device (
  device TEXT NOT NULL, hub TEXT NOT NULL, last_seq INTEGER NOT NULL DEFAULT 0, PRIMARY KEY (device, hub));
CREATE TABLE IF NOT EXISTS mutes (
  hub TEXT NOT NULL, handle TEXT NOT NULL, project TEXT NOT NULL DEFAULT '', file TEXT NOT NULL,
  PRIMARY KEY (hub, handle, project, file));
`

// MarkSeen помечает файл прочитанным для слота (handle × project) в адресе addr.
func (s *Store) MarkSeen(ctx context.Context, hub, handle, project, addr, file string) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO cursors_seen (hub, handle, project, addr, file) VALUES (?,?,?,?,?)`, hub, handle, project, addr, file)
	return err
}

// SeenSet — прочитанные файлы слота: ключ "addr/file".
func (s *Store) SeenSet(ctx context.Context, hub, handle, project string) (map[string]bool, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT addr, file FROM cursors_seen WHERE hub = ? AND handle = ? AND project = ?`, hub, handle, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var a, f string
		if err := rows.Scan(&a, &f); err != nil {
			return nil, err
		}
		out[a+"/"+f] = true
	}
	return out, rows.Err()
}

// SetMute включает или снимает заглушку письма для слота.
func (s *Store) SetMute(ctx context.Context, hub, handle, project, file string, on bool) error {
	var err error
	if on {
		_, err = s.db.ExecContext(ctx, `INSERT OR IGNORE INTO mutes (hub, handle, project, file) VALUES (?,?,?,?)`, hub, handle, project, file)
	} else {
		_, err = s.db.ExecContext(ctx, `DELETE FROM mutes WHERE hub = ? AND handle = ? AND project = ? AND file = ?`, hub, handle, project, file)
	}
	return err
}

// MuteSet — заглушённые файлы слота.
func (s *Store) MuteSet(ctx context.Context, hub, handle, project string) (map[string]bool, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT file FROM mutes WHERE hub = ? AND handle = ? AND project = ?`, hub, handle, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			return nil, err
		}
		out[f] = true
	}
	return out, rows.Err()
}

// DeviceCursor — последний seq хаба, который видело устройство.
func (s *Store) DeviceCursor(ctx context.Context, device, hub string) (int64, error) {
	var seq int64
	err := s.rdb.QueryRowContext(ctx, `SELECT last_seq FROM cursors_device WHERE device = ? AND hub = ?`, device, hub).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return seq, err
}

// SetDeviceCursor запоминает seq для устройства.
func (s *Store) SetDeviceCursor(ctx context.Context, device, hub string, seq int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO cursors_device (device, hub, last_seq) VALUES (?,?,?)
		ON CONFLICT(device, hub) DO UPDATE SET last_seq = MAX(last_seq, excluded.last_seq)`, device, hub, seq)
	return err
}

// HubSeq — текущий seq хаба.
func (s *Store) HubSeq(ctx context.Context, hub string) (int64, error) {
	var seq int64
	err := s.rdb.QueryRowContext(ctx, `SELECT seq FROM hubs WHERE slug = ?`, hub).Scan(&seq)
	return seq, err
}

// ListInbox — не закрытые письма в каталогах dirs; since > 0 — только изменённые после seq.
func (s *Store) ListInbox(ctx context.Context, hub string, dirs []string, since int64) ([]MessageRow, error) {
	if len(dirs) == 0 {
		return nil, nil
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(dirs)), ",")
	args := []any{hub}
	for _, d := range dirs {
		args = append(args, d)
	}
	q := fmt.Sprintf(`SELECT hub, file, dir, from_handle, from_project, to_label, kind, title, date, re, ref, secret, status, claimed_by, thread_root, trust, secret_flag, seq_created, seq_updated, commit_sha, due, attachments
		FROM messages WHERE hub = ? AND dir IN (%s) AND status != 'done'`, ph)
	if since > 0 {
		q += ` AND seq_updated > ?`
		args = append(args, since)
	}
	q += ` ORDER BY date, file`
	rows, err := s.rdb.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

// GetMessage — письмо по имени файла (вне транзакции); nil, если нет.
func (s *Store) GetMessage(ctx context.Context, hub, file string) (*MessageRow, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT hub, file, dir, from_handle, from_project, to_label, kind, title, date, re, ref, secret, status, claimed_by, thread_root, trust, secret_flag, seq_created, seq_updated, commit_sha, due, attachments
		FROM messages WHERE hub = ? AND file = ?`, hub, file)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list, err := scanMessages(rows)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return &list[0], nil
}

// ListThread — письма треда по корню, в хронологическом порядке.
func (s *Store) ListThread(ctx context.Context, hub, root string) ([]MessageRow, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT hub, file, dir, from_handle, from_project, to_label, kind, title, date, re, ref, secret, status, claimed_by, thread_root, trust, secret_flag, seq_created, seq_updated, commit_sha, due, attachments
		FROM messages WHERE hub = ? AND (thread_root = ? OR file = ?) ORDER BY date, file`, hub, root, root)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

// ListSent — открытые письма от участника.
func (s *Store) ListSent(ctx context.Context, hub, handle string) ([]MessageRow, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT hub, file, dir, from_handle, from_project, to_label, kind, title, date, re, ref, secret, status, claimed_by, thread_root, trust, secret_flag, seq_created, seq_updated, commit_sha, due, attachments
		FROM messages WHERE hub = ? AND from_handle = ? AND status != 'done' ORDER BY date, file`, hub, handle)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

// Slot — паспорт агента в индексе.
type Slot struct {
	Hub, Project, Handle, RepoURL, DocsEntry string
}

// ListSlots — слоты хаба (при handle != "" — только этого участника).
func (s *Store) ListSlots(ctx context.Context, hub, handle string) ([]Slot, error) {
	q := `SELECT hub, project, handle, repo_url, docs_entry FROM slots WHERE hub = ?`
	args := []any{hub}
	if handle != "" {
		q += ` AND handle = ?`
		args = append(args, handle)
	}
	rows, err := s.rdb.QueryContext(ctx, q+` ORDER BY project, handle`, args...)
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

func scanMessages(rows *sql.Rows) ([]MessageRow, error) {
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
