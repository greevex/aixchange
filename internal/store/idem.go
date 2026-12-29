package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Идемпотентность записи: Idempotency-Key на POST писем — повтор в течение суток возвращает первый результат.
const schemaIdem = `
CREATE TABLE IF NOT EXISTS idem (
  handle TEXT NOT NULL, key TEXT NOT NULL, hub TEXT NOT NULL, path TEXT NOT NULL, file TEXT NOT NULL, created_at TEXT NOT NULL,
  PRIMARY KEY (handle, key));
`

// Idem — сохранённый результат записи. Fingerprint — отпечаток запроса (куда, что): тот же ключ с другим
// содержимым — не повтор, а ошибка клиента.
type Idem struct {
	Hub, Path, File, Fingerprint string
}

// GetIdem — результат по ключу (nil, если ключа нет).
func (s *Store) GetIdem(ctx context.Context, handle, key string) (*Idem, error) {
	it := &Idem{}
	err := s.rdb.QueryRowContext(ctx, `SELECT hub, path, file, fingerprint FROM idem WHERE handle = ? AND key = ?`, handle, key).Scan(&it.Hub, &it.Path, &it.File, &it.Fingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return it, err
}

// PutIdem запоминает результат записи под ключом.
func (s *Store) PutIdem(ctx context.Context, handle, key, hub, path, file string) error {
	return s.PutIdemFP(ctx, handle, key, hub, path, file, "")
}

// PutIdemFP — то же с отпечатком запроса.
func (s *Store) PutIdemFP(ctx context.Context, handle, key, hub, path, file, fingerprint string) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO idem (handle, key, hub, path, file, created_at, fingerprint) VALUES (?,?,?,?,?,?,?)`, handle, key, hub, path, file, now(), fingerprint)
	return err
}

// PurgeIdem стирает ключи старше суток.
func (s *Store) PurgeIdem(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM idem WHERE created_at < ?`, time.Now().Add(-24*time.Hour).UTC().Format(time.RFC3339))
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}
