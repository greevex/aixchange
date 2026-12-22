package store

import (
	"context"
	"encoding/json"
	"strings"
)

// ErasedLetter — письмо, содержимое которого удалил администратор, и что стало с историей хаба.
type ErasedLetter struct {
	Hub, File, Dir, Status string
	Title, Body            string            // пометка вместо письма
	Prefix                 string            // начало имён файлов-вложений
	Closed                 bool              // открытая задача закрыта последним коммитом Tip
	Tip                    string            // новый конец истории
	Commits                map[string]string // переписанные коммиты: старый хеш → новый
}

// EraseLetter переводит индекс хаба на переписанную историю: пометка вместо заголовка и текста, без вложений и
// ссылок, новые хеши коммитов; старый текст уходит и из событий. Номер epoch растёт — git-клоны устарели.
func (s *Store) EraseLetter(ctx context.Context, e ErasedLetter) error {
	return s.Batch(ctx, func(t *Tx) error {
		exec := func(q string, args ...any) error { _, err := t.tx.ExecContext(t.ctx, q, args...); return err }
		seq, err := t.NextSeq(e.Hub)
		if err != nil {
			return err
		}
		if err := exec(`UPDATE messages SET title = ?, dir = ?, status = ?, ref = '', due = '', secret = '', secret_flag = 0, attachments = 0, seq_updated = ? WHERE hub = ? AND file = ?`,
			e.Title, e.Dir, e.Status, seq, e.Hub, e.File); err != nil {
			return err
		}
		if err := t.PutBody(e.Hub, e.File, e.Title, e.Body); err != nil {
			return err
		}
		if err := exec(`DELETE FROM attachments WHERE hub = ? AND file = ?`, e.Hub, e.File); err != nil {
			return err
		}
		if err := t.eraseEvents(e); err != nil {
			return err
		}
		if err := exec(`CREATE TEMP TABLE IF NOT EXISTS moved_commits (old TEXT PRIMARY KEY, new TEXT NOT NULL)`); err != nil {
			return err
		}
		if err := exec(`DELETE FROM moved_commits`); err != nil {
			return err
		}
		for old, sha := range e.Commits {
			if err := exec(`INSERT INTO moved_commits (old, new) VALUES (?, ?)`, old, sha); err != nil {
				return err
			}
		}
		for _, tbl := range []string{"events", "messages"} {
			if err := exec(`UPDATE `+tbl+` SET commit_sha = (SELECT new FROM moved_commits WHERE old = commit_sha) WHERE hub = ? AND commit_sha IN (SELECT old FROM moved_commits)`, e.Hub); err != nil {
				return err
			}
		}
		if err := exec(`DROP TABLE moved_commits`); err != nil {
			return err
		}
		if e.Closed {
			if err := exec(`UPDATE messages SET claimed_by = '', commit_sha = ? WHERE hub = ? AND file = ?`, e.Tip, e.Hub, e.File); err != nil {
				return err
			}
		}
		return exec(`UPDATE hubs SET indexed_commit = ?, epoch = epoch + 1 WHERE slug = ?`, e.Tip, e.Hub)
	})
}

// eraseEvents вычищает заголовок письма и имена вложений из событий о нём.
func (t *Tx) eraseEvents(e ErasedLetter) error {
	rows, err := t.tx.QueryContext(t.ctx, `SELECT seq, payload FROM events WHERE hub = ? AND (file = ? OR substr(file, 1, ?) = ?)`, e.Hub, e.File, len([]rune(e.Prefix)), e.Prefix)
	if err != nil {
		return err
	}
	fixed := map[int64]string{}
	for rows.Next() {
		var seq int64
		var raw string
		if err := rows.Scan(&seq, &raw); err != nil {
			rows.Close()
			return err
		}
		var p map[string]any
		if json.Unmarshal([]byte(raw), &p) != nil {
			fixed[seq] = "{}"
			continue
		}
		for k, v := range p {
			str, _ := v.(string)
			switch {
			case k == "title":
				p[k] = e.Title
			case k == "name" || strings.Contains(str, e.Prefix):
				p[k] = "вложение удалено"
			}
		}
		b, _ := json.Marshal(p)
		fixed[seq] = string(b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for seq, p := range fixed {
		if _, err := t.tx.ExecContext(t.ctx, `UPDATE events SET payload = ? WHERE hub = ? AND seq = ?`, p, e.Hub, seq); err != nil {
			return err
		}
	}
	return nil
}
