package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// Полнотекстовый поиск по письмам: FTS5-таблица messages_fts (заголовок и тело) наполняется при индексации,
// чистится вместе с индексом хаба (reindex, удаление хаба). Токенизатор unicode61 — кириллица и регистр в порядке.

// PutBody кладёт заголовок и тело письма в полнотекстовый индекс (повторно — заменяет). Строка FTS5 находится по
// номеру из fts_rows: условие по колонкам hub и file FTS5 выполняет полным просмотром (всех хабов), и запись
// каждого письма дорожала бы с числом писем сервиса.
func (t *Tx) PutBody(hub, file, title, body string) error {
	var id int64
	err := t.tx.QueryRowContext(t.ctx, `SELECT id FROM fts_rows WHERE hub = ? AND file = ?`, hub, file).Scan(&id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		res, err := t.tx.ExecContext(t.ctx, `INSERT INTO fts_rows (hub, file) VALUES (?, ?)`, hub, file)
		if err != nil {
			return err
		}
		if id, err = res.LastInsertId(); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		if _, err := t.tx.ExecContext(t.ctx, `DELETE FROM messages_fts WHERE rowid = ?`, id); err != nil {
			return err
		}
	}
	_, err = t.tx.ExecContext(t.ctx, `INSERT INTO messages_fts (rowid, hub, file, title, body) VALUES (?, ?, ?, ?, ?)`, id, hub, file, title, body)
	return err
}

// FTSQuery превращает запрос человека в выражение MATCH: каждое слово — фраза в кавычках с префиксом (*),
// слова соединены неявным AND. Пусто — если слов нет.
func FTSQuery(q string) string {
	var parts []string
	for _, w := range strings.Fields(q) {
		w = strings.Trim(w, `"'«»()[]{}:;,.!?`)
		if w == "" {
			continue
		}
		parts = append(parts, `"`+strings.ReplaceAll(w, `"`, `""`)+`"*`)
	}
	return strings.Join(parts, " ")
}

// SearchBodies — файлы писем хаба, в заголовке или тексте которых есть все слова запроса (по префиксу).
func (s *Store) SearchBodies(ctx context.Context, hub, q string, limit int) (map[string]bool, error) {
	expr := FTSQuery(q)
	out := map[string]bool{}
	if expr == "" {
		return out, nil
	}
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.rdb.QueryContext(ctx, `SELECT file FROM messages_fts WHERE messages_fts MATCH ? AND hub = ? LIMIT ?`, expr, hub, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			return nil, err
		}
		out[f] = true
	}
	return out, rows.Err()
}

// BumpAttachments прибавляет единицу к счётчику вложений письма (индексатор, событие attachment.added).
func (t *Tx) BumpAttachments(hub, file string) error {
	_, err := t.tx.ExecContext(t.ctx, `UPDATE messages SET attachments = attachments + 1 WHERE hub = ? AND file = ?`, hub, file)
	return err
}
