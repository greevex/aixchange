package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Состояние входящих на агента: что этому агенту (устройство × проект) уже показывали, какие вложения есть
// у письма, какие логины освободились после удаления аккаунта.
const schemaInbox = `
CREATE TABLE IF NOT EXISTS web_seen (
  handle TEXT NOT NULL, hub TEXT NOT NULL, seq INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (handle, hub));
CREATE TABLE IF NOT EXISTS cursors_slot (
  device TEXT NOT NULL, hub TEXT NOT NULL, project TEXT NOT NULL DEFAULT '', last_seq INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (device, hub, project));
CREATE TABLE IF NOT EXISTS attachments (
  hub TEXT NOT NULL, file TEXT NOT NULL, name TEXT NOT NULL, path TEXT NOT NULL, size INTEGER NOT NULL DEFAULT 0,
  by TEXT NOT NULL DEFAULT '', PRIMARY KEY (hub, file, name));
CREATE TABLE IF NOT EXISTS retired_handles (handle TEXT PRIMARY KEY, at TEXT NOT NULL);
`

// migrateInbox — время приёма письма сервером (лимиты считаются по нему, а не по дате из шапки, которую пишет
// клиент) и индексы под частые запросы.
func (s *Store) migrateInbox() error {
	for _, ddl := range []string{
		`ALTER TABLE messages ADD COLUMN received_at TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE idem ADD COLUMN fingerprint TEXT NOT NULL DEFAULT ''`,
	} {
		if _, err := s.db.Exec(ddl); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			return err
		}
	}
	for _, q := range []string{
		`UPDATE messages SET received_at = date WHERE received_at = ''`,
		`CREATE INDEX IF NOT EXISTS messages_thread ON messages (hub, thread_root)`,
		`CREATE INDEX IF NOT EXISTS messages_from ON messages (from_handle, received_at)`,
		`CREATE INDEX IF NOT EXISTS messages_re ON messages (hub, re)`,
		`CREATE INDEX IF NOT EXISTS messages_file ON messages (file)`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			return err
		}
	}
	return nil
}

// SlotCursor — до какого seq хаба этому агенту на этом устройстве уже показывали письма. Для агента, которого
// ещё не было, берётся прежний курсор устройства (до версии 0.6 он был один на все проекты машины).
func (s *Store) SlotCursor(ctx context.Context, device, hub, project string) (int64, error) {
	var seq int64
	err := s.rdb.QueryRowContext(ctx, `SELECT last_seq FROM cursors_slot WHERE device = ? AND hub = ? AND project = ?`, device, hub, project).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return s.DeviceCursor(ctx, device, hub)
	}
	return seq, err
}

// SetSlotCursor двигает курсор агента вперёд (назад он не ходит).
func (s *Store) SetSlotCursor(ctx context.Context, device, hub, project string, seq int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO cursors_slot (device, hub, project, last_seq) VALUES (?,?,?,?)
		ON CONFLICT(device, hub, project) DO UPDATE SET last_seq = MAX(last_seq, excluded.last_seq)`, device, hub, project, seq)
	return err
}

// MarkSeenOlder помечает прочитанными для агента заметки в каталогах dirs, принятые раньше cutoff:
// новый агент не получает всю историю хаба непрочитанной. Возвращает, сколько пометил.
func (s *Store) MarkSeenOlder(ctx context.Context, hub, handle, project string, dirs []string, cutoff time.Time) (int, error) {
	if len(dirs) == 0 {
		return 0, nil
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(dirs)), ",")
	args := []any{handle, project, hub}
	for _, d := range dirs {
		args = append(args, d)
	}
	args = append(args, cutoff.UTC().Format(time.RFC3339))
	res, err := s.db.ExecContext(ctx, fmt.Sprintf(`INSERT OR IGNORE INTO cursors_seen (hub, handle, project, addr, file)
		SELECT hub, ?, ?, dir, file FROM messages WHERE hub = ? AND kind = 'note' AND dir IN (%s) AND received_at < ?`, ph), args...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// AttachmentRow — вложение письма в индексе: где лежит файл в дереве хаба.
type AttachmentRow struct {
	Hub, File, Name, Path, By string
	Size                      int64
}

// PutAttachment запоминает вложение письма (индексатор).
func (t *Tx) PutAttachment(hub, file, name, path string, size int64, by string) error {
	_, err := t.tx.ExecContext(t.ctx, `INSERT INTO attachments (hub, file, name, path, size, by) VALUES (?,?,?,?,?,?)
		ON CONFLICT(hub, file, name) DO UPDATE SET path = excluded.path, size = excluded.size`, hub, file, name, path, size, by)
	return err
}

// PutAttachment — то же вне транзакции (разовое наполнение по дереву хаба).
func (s *Store) PutAttachment(ctx context.Context, hub, file, name, path string, size int64, by string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO attachments (hub, file, name, path, size, by) VALUES (?,?,?,?,?,?)
		ON CONFLICT(hub, file, name) DO UPDATE SET path = excluded.path, size = excluded.size`, hub, file, name, path, size, by)
	return err
}

// ListAttachments — вложения письма, где бы оно сейчас ни лежало (после claim файлы остаются в прежнем каталоге).
func (s *Store) ListAttachments(ctx context.Context, hub, file string) ([]AttachmentRow, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT hub, file, name, path, size, by FROM attachments WHERE hub = ? AND file = ? ORDER BY name`, hub, file)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AttachmentRow
	for rows.Next() {
		var a AttachmentRow
		if err := rows.Scan(&a.Hub, &a.File, &a.Name, &a.Path, &a.Size, &a.By); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// CountAttachmentRows — сколько вложений хаба в индексе (0 при непустом messages.attachments — индекс пора наполнить).
func (s *Store) CountAttachmentRows(ctx context.Context, hub string) (rows, counted int, err error) {
	if err = s.rdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments WHERE hub = ?`, hub).Scan(&rows); err != nil {
		return
	}
	err = s.rdb.QueryRowContext(ctx, `SELECT COALESCE(SUM(attachments), 0) FROM messages WHERE hub = ?`, hub).Scan(&counted)
	return
}

// SentTask — открытая задача, отправленная агентом, и ответили ли на неё.
type SentTask struct {
	MessageRow
	Replied bool
}

// ListSentTasks — открытые задачи от handle в хабе: project != nil — только от этого агента ("" — от человека).
// Replied — есть ответ (re) от кого-то, кроме самого отправителя.
func (s *Store) ListSentTasks(ctx context.Context, hub, handle string, project *string) ([]SentTask, error) {
	q := `SELECT m.hub, m.file, m.dir, m.from_handle, m.from_project, m.to_label, m.kind, m.title, m.date, m.re, m.ref, m.secret, m.status, m.claimed_by, m.thread_root, m.trust, m.secret_flag, m.seq_created, m.seq_updated, m.commit_sha, m.due, m.attachments,
		EXISTS (SELECT 1 FROM messages r WHERE r.hub = m.hub AND r.re = m.file AND NOT (r.from_handle = m.from_handle AND r.from_project = m.from_project))
		FROM messages m WHERE m.hub = ? AND m.from_handle = ? AND m.kind = 'task' AND m.status != 'done'`
	args := []any{hub, handle}
	if project != nil {
		q += ` AND m.from_project = ?`
		args = append(args, *project)
	}
	rows, err := s.rdb.QueryContext(ctx, q+` ORDER BY m.date, m.file`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SentTask
	for rows.Next() {
		var m SentTask
		var flag, replied int
		if err := rows.Scan(&m.Hub, &m.File, &m.Dir, &m.FromHandle, &m.FromProject, &m.ToLabel, &m.Kind, &m.Title, &m.Date, &m.Re, &m.Ref, &m.Secret, &m.Status, &m.ClaimedBy, &m.ThreadRoot, &m.Trust, &flag, &m.SeqCreated, &m.SeqUpdated, &m.CommitSHA, &m.Due, &m.Attachments, &replied); err != nil {
			return nil, err
		}
		m.SecretFlag, m.Replied = flag == 1, replied == 1
		out = append(out, m)
	}
	return out, rows.Err()
}

// HubsWithFile — хабы участника, в которых есть письмо с таким именем файла.
func (s *Store) HubsWithFile(ctx context.Context, handle, file string) ([]string, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT m.hub FROM messages m JOIN memberships ms ON ms.hub = m.hub AND ms.handle = ? AND ms.left_at IS NULL
		WHERE m.file = ? ORDER BY m.hub`, handle, file)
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

// RetireHandle запоминает логин удалённого аккаунта: его нельзя занять регистрацией или ботом — вместе с логином
// достались бы боты, приглашения и упоминания прежнего владельца.
func (s *Store) RetireHandle(ctx context.Context, handle string) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO retired_handles (handle, at) VALUES (?,?)`, handle, now())
	return err
}

// HandleRetired — логин принадлежал удалённому аккаунту.
func (s *Store) HandleRetired(ctx context.Context, handle string) bool {
	var n int
	_ = s.rdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM retired_handles WHERE handle = ?`, handle).Scan(&n)
	return n > 0
}

// UnretireHandle снимает запрет (администратор заводит аккаунт с прежним логином осознанно).
func (s *Store) UnretireHandle(ctx context.Context, handle string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM retired_handles WHERE handle = ?`, handle)
	return err
}

// TouchSeq помечает письмо изменённым на seq: одобрение и подобные события без коммита должны разбудить
// ожидающих агентов так же, как новое письмо.
func (s *Store) TouchSeq(ctx context.Context, hub, file string, seq int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE messages SET seq_updated = ? WHERE hub = ? AND file = ? AND seq_updated < ?`, seq, hub, file, seq)
	return err
}

// RevokeTokenID отзывает токен по id (повторное подключение того же устройства).
func (s *Store) RevokeTokenID(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE tokens SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`, now(), id)
	return err
}

// Purge — суточная чистка того, что копится без пользы: использованные и просроченные коды подключения,
// просроченные коды Telegram и приглашения, отметки старых уведомлений, давно отозванные токены и их курсоры.
func (s *Store) Purge(ctx context.Context) (map[string]int64, error) {
	day := time.Now().UTC().Add(-24 * time.Hour).Format(time.RFC3339)
	month := time.Now().UTC().Add(-30 * 24 * time.Hour).Format(time.RFC3339)
	quarter := time.Now().UTC().Add(-90 * 24 * time.Hour).Format(time.RFC3339)
	out := map[string]int64{}
	for _, st := range []struct {
		name, q string
		arg     string
	}{
		{"pairing_codes", `DELETE FROM pairing_codes WHERE expires_at < ?`, day},
		{"telegram_codes", `DELETE FROM telegram_codes WHERE expires_at < ?`, day},
		{"invites", `DELETE FROM invites WHERE expires_at < ? AND uses = 0`, month},
		{"login_links", `DELETE FROM login_links WHERE expires_at < ?`, day},
		{"telegram_msgs", `DELETE FROM telegram_msgs WHERE rowid IN (SELECT rowid FROM telegram_msgs ORDER BY rowid DESC LIMIT -1 OFFSET 20000)`, ""},
		{"cursors_device", `DELETE FROM cursors_device WHERE device IN (SELECT id FROM tokens WHERE revoked_at IS NOT NULL AND revoked_at < ?)`, month},
		{"cursors_slot", `DELETE FROM cursors_slot WHERE device IN (SELECT id FROM tokens WHERE revoked_at IS NOT NULL AND revoked_at < ?)`, month},
		{"tokens", `DELETE FROM tokens WHERE revoked_at IS NOT NULL AND revoked_at < ?`, quarter},
	} {
		var res sql.Result
		var err error
		if st.arg == "" {
			res, err = s.db.ExecContext(ctx, st.q)
		} else {
			res, err = s.db.ExecContext(ctx, st.q, st.arg)
		}
		if err != nil {
			if strings.Contains(err.Error(), "no such") { // таблицы или колонки нет в этой сборке — пропускаем
				continue
			}
			return out, fmt.Errorf("%s: %w", st.name, err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			out[st.name] = n
		}
	}
	return out, nil
}

// WebSeen — до какого seq каждого хаба человек видел списки на сайте (прошлый визит); пусто — ещё не заходил.
func (s *Store) WebSeen(ctx context.Context, handle string) (map[string]int64, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT hub, seq FROM web_seen WHERE handle = ?`, handle)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var hub string
		var seq int64
		if err := rows.Scan(&hub, &seq); err != nil {
			return nil, err
		}
		out[hub] = seq
	}
	return out, rows.Err()
}

// SetWebSeen запоминает визит: seq хабов, до которых человек видел списки.
func (s *Store) SetWebSeen(ctx context.Context, handle string, seqs map[string]int64) error {
	for hub, seq := range seqs {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO web_seen (handle, hub, seq) VALUES (?, ?, ?)
			ON CONFLICT(handle, hub) DO UPDATE SET seq = MAX(seq, excluded.seq)`, handle, hub, seq); err != nil {
			return err
		}
	}
	return nil
}
