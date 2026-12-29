package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Vault v1: секреты хранятся шифртекстом (ключ у сервиса), с адресатом, сроком и счётчиком чтений.
const schemaVault = `
CREATE TABLE IF NOT EXISTS secrets (
  id TEXT PRIMARY KEY, hub TEXT NOT NULL, to_label TEXT NOT NULL, to_kind INTEGER NOT NULL DEFAULT 0,
  to_project TEXT NOT NULL DEFAULT '', to_user TEXT NOT NULL DEFAULT '', label TEXT NOT NULL DEFAULT '',
  from_handle TEXT NOT NULL, from_project TEXT NOT NULL DEFAULT '', ciphertext BLOB NOT NULL,
  once INTEGER NOT NULL DEFAULT 1, reads INTEGER NOT NULL DEFAULT 0,
  created_at TEXT NOT NULL, expires_at TEXT NOT NULL, revoked_at TEXT);
CREATE INDEX IF NOT EXISTS secrets_hub ON secrets(hub, expires_at);
CREATE TABLE IF NOT EXISTS secret_reads (
  id INTEGER PRIMARY KEY AUTOINCREMENT, secret_id TEXT NOT NULL, handle TEXT NOT NULL, device TEXT NOT NULL, at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS vault_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
`

// VaultMeta — служебное значение vault (отпечаток ключа); "" — не записано.
func (s *Store) VaultMeta(ctx context.Context, key string) (string, error) {
	var v string
	err := s.rdb.QueryRowContext(ctx, `SELECT value FROM vault_meta WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// InitVaultMeta записывает значение, только если его ещё нет, и возвращает то, что в базе в итоге.
func (s *Store) InitVaultMeta(ctx context.Context, key, value string) (string, error) {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO vault_meta (key, value) VALUES (?,?) ON CONFLICT(key) DO NOTHING`, key, value); err != nil {
		return "", err
	}
	return s.VaultMeta(ctx, key)
}

// LiveCiphertext — шифртекст самого свежего живого секрета (не отозван, не стёрт, не истёк, одноразовый не прочитан);
// nil — живых нет. По нему проверяется ключ vault, пока отпечатка ещё нет.
func (s *Store) LiveCiphertext(ctx context.Context) ([]byte, error) {
	var c []byte
	err := s.rdb.QueryRowContext(ctx, `SELECT ciphertext FROM secrets WHERE revoked_at IS NULL AND length(ciphertext) > 0 AND expires_at > ? AND (once = 0 OR reads = 0)
		ORDER BY created_at DESC LIMIT 1`, now()).Scan(&c)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

// HadSlot — был ли у участника слот (паспорт) на проекте уже в момент at (RFC3339, UTC). Слот любой участник
// заводит себе сам, поэтому секрет проекта читают те, кто был на проекте, когда секрет положили.
func (s *Store) HadSlot(ctx context.Context, hub, project, handle, at string) (bool, error) {
	var n int
	err := s.rdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM slots WHERE hub = ? AND project = ? AND handle = ? AND created_at <= ?`, hub, project, handle, at).Scan(&n)
	return n > 0, err
}

// Secret — запись vault. Ciphertext заполняется только в GetSecret.
type Secret struct {
	ID, Hub, ToLabel, ToProject, ToUser, Label, FromHandle, FromProject string
	ToKind                                                              int
	Ciphertext                                                          []byte
	Once                                                                bool
	Reads                                                               int
	CreatedAt, ExpiresAt                                                string
	Revoked                                                             bool
}

// From — отправитель как в письме: handle или handle/project.
func (s Secret) From() string {
	if s.FromProject != "" {
		return s.FromHandle + "/" + s.FromProject
	}
	return s.FromHandle
}

// Expired — истёк ли срок.
func (s Secret) Expired() bool {
	t, err := time.Parse(time.RFC3339, s.ExpiresAt)
	return err == nil && time.Now().After(t)
}

// SecretRead — запись журнала чтений.
type SecretRead struct{ Handle, Device, At string }

const secretCols = `id, hub, to_label, to_kind, to_project, to_user, label, from_handle, from_project, once, reads, created_at, expires_at, revoked_at`

func scanSecret(sc interface{ Scan(...any) error }, withCipher bool) (*Secret, error) {
	s := &Secret{}
	var once int
	var revoked sql.NullString
	dst := []any{&s.ID, &s.Hub, &s.ToLabel, &s.ToKind, &s.ToProject, &s.ToUser, &s.Label, &s.FromHandle, &s.FromProject, &once, &s.Reads, &s.CreatedAt, &s.ExpiresAt, &revoked}
	if withCipher {
		dst = append(dst, &s.Ciphertext)
	}
	if err := sc.Scan(dst...); err != nil {
		return nil, err
	}
	s.Once = once == 1
	s.Revoked = revoked.Valid
	return s, nil
}

// PutSecret сохраняет секрет и присваивает id.
func (s *Store) PutSecret(ctx context.Context, sec *Secret) error {
	sec.ID = randomID("v_", 8)
	sec.CreatedAt = now()
	once := 0
	if sec.Once {
		once = 1
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO secrets (id, hub, to_label, to_kind, to_project, to_user, label, from_handle, from_project, ciphertext, once, reads, created_at, expires_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,0,?,?)`, sec.ID, sec.Hub, sec.ToLabel, sec.ToKind, sec.ToProject, sec.ToUser, sec.Label, sec.FromHandle, sec.FromProject, sec.Ciphertext, once, sec.CreatedAt, sec.ExpiresAt)
	return err
}

// GetSecret — секрет с шифртекстом (включая истёкшие и отозванные — решает вызывающий).
func (s *Store) GetSecret(ctx context.Context, id string) (*Secret, error) {
	return scanSecret(s.rdb.QueryRowContext(ctx, `SELECT `+secretCols+`, ciphertext FROM secrets WHERE id = ?`, id), true)
}

// ClaimSecretRead засчитывает чтение одним UPDATE с условием «не отозван, не истёк, одноразовый ещё не прочитан»:
// из параллельных чтений одноразового проходит ровно одно, и тот же UPDATE стирает его шифртекст. false — чтение
// не засчитано (секрет уже недоступен). Запись в журнал чтений — в той же транзакции.
func (s *Store) ClaimSecretRead(ctx context.Context, id, handle, device string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	ts := now()
	res, err := tx.ExecContext(ctx, `UPDATE secrets SET reads = reads + 1, ciphertext = CASE WHEN once = 1 THEN X'' ELSE ciphertext END
		WHERE id = ? AND revoked_at IS NULL AND expires_at > ? AND (once = 0 OR reads = 0)`, id, ts)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO secret_reads (secret_id, handle, device, at) VALUES (?,?,?,?)`, id, handle, device, ts); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// ListSecrets — живые секреты хаба (без шифртекста): не отозванные, не истёкшие, одноразовые — ещё не прочитанные.
func (s *Store) ListSecrets(ctx context.Context, hub string) ([]Secret, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT `+secretCols+` FROM secrets WHERE hub = ? AND revoked_at IS NULL AND expires_at > ? AND (once = 0 OR reads = 0) ORDER BY created_at DESC`, hub, now())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Secret
	for rows.Next() {
		sec, err := scanSecret(rows, false)
		if err != nil {
			return nil, err
		}
		out = append(out, *sec)
	}
	return out, rows.Err()
}

// SecretReads — журнал чтений секрета.
func (s *Store) SecretReads(ctx context.Context, id string) ([]SecretRead, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT handle, device, at FROM secret_reads WHERE secret_id = ? ORDER BY id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SecretRead
	for rows.Next() {
		var r SecretRead
		if err := rows.Scan(&r.Handle, &r.Device, &r.At); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RevokeSecret помечает секрет отозванным и стирает шифртекст.
func (s *Store) RevokeSecret(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE secrets SET revoked_at = ?, ciphertext = X'' WHERE id = ? AND revoked_at IS NULL`, now(), id)
	return err
}

// CountActiveSecrets — живых секретов от аккаунта (для лимита активных секретов).
func (s *Store) CountActiveSecrets(ctx context.Context, handle string) (int, error) {
	var n int
	err := s.rdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM secrets WHERE from_handle = ? AND revoked_at IS NULL AND expires_at > ? AND (once = 0 OR reads = 0)`, handle, now()).Scan(&n)
	return n, err
}

// PurgeSecrets стирает шифртекст истёкших и прочитанных одноразовых секретов и удаляет записи старше 30 дней.
func (s *Store) PurgeSecrets(ctx context.Context) (int, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE secrets SET ciphertext = X'' WHERE length(ciphertext) > 0 AND (expires_at <= ? OR (once = 1 AND reads > 0))`, now())
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	old := time.Now().UTC().Add(-30 * 24 * time.Hour).Format(time.RFC3339)
	_, _ = s.db.ExecContext(ctx, `DELETE FROM secret_reads WHERE secret_id IN (SELECT id FROM secrets WHERE expires_at <= ?)`, old)
	_, _ = s.db.ExecContext(ctx, `DELETE FROM secrets WHERE expires_at <= ?`, old)
	return int(n), nil
}
