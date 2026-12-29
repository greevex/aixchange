package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Pairing-коды, инвайты, устройства и секрет для cookie веба.
const schemaWeb = `
CREATE TABLE IF NOT EXISTS pairing_codes (
  code TEXT PRIMARY KEY, handle TEXT NOT NULL, expires_at TEXT NOT NULL, used_at TEXT, device TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS invites (
  code TEXT PRIMARY KEY, hub TEXT NOT NULL, role TEXT NOT NULL DEFAULT 'member', expires_at TEXT NOT NULL,
  max_uses INTEGER NOT NULL DEFAULT 1, uses INTEGER NOT NULL DEFAULT 0, created_by TEXT NOT NULL, created_at TEXT NOT NULL,
  handle TEXT NOT NULL DEFAULT '');
`

// migrateWeb — добавочные колонки для баз, созданных раньше.
func (s *Store) migrateWeb() error {
	for _, ddl := range []string{
		`ALTER TABLE invites ADD COLUMN handle TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE pairing_codes ADD COLUMN hub TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE pairing_codes ADD COLUMN project TEXT NOT NULL DEFAULT ''`,
	} {
		if _, err := s.db.Exec(ddl); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			return err
		}
	}
	return nil
}

// PairingTTL — срок жизни кода подключения.
const PairingTTL = 10 * time.Minute

// Pairing — живой код подключения: чей, для какого хаба и проекта (могут быть пустыми).
type Pairing struct {
	Code, Handle, Hub, Project string
	Agent                      string // код выписан для именованного агента: токен будет привязан к нему
	Days                       int    // срок токена, дней; 0 — бессрочный
	ExpiresAt                  time.Time
}

// NewPairingCode выдаёт код вида ABCD-1234 для аккаунта; hub и project — подсказка агенту, куда подключаться.
func (s *Store) NewPairingCode(ctx context.Context, handle, hub, project string) (string, time.Time, error) {
	return s.NewAgentPairingCode(ctx, handle, hub, project, "", 0)
}

// NewAgentPairingCode — код подключения именованного агента: токен по нему привязывается к агенту и живёт days
// дней (0 — бессрочный).
func (s *Store) NewAgentPairingCode(ctx context.Context, handle, hub, project, agent string, days int) (string, time.Time, error) {
	const letters = "ABCDEFGHJKLMNPQRSTUVWXYZ"
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", time.Time{}, err
	}
	code := fmt.Sprintf("%c%c%c%c-%d%d%d%d", letters[int(b[0])%len(letters)], letters[int(b[1])%len(letters)], letters[int(b[2])%len(letters)], letters[int(b[3])%len(letters)],
		int(b[4])%10, int(b[5])%10, int(b[6])%10, int(b[7])%10)
	exp := time.Now().UTC().Add(PairingTTL)
	_, err := s.db.ExecContext(ctx, `INSERT INTO pairing_codes (code, handle, expires_at, created_at, hub, project, agent, days) VALUES (?,?,?,?,?,?,?,?)`, code, handle, exp.Format(time.RFC3339), now(), hub, project, agent, days)
	return code, exp, err
}

// PeekPairingCode — живой код (для страницы /pair/<code>); nil, если нет, истёк или использован.
func (s *Store) PeekPairingCode(ctx context.Context, code string) *Pairing {
	p := &Pairing{Code: strings.ToUpper(strings.TrimSpace(code))}
	var exp string
	var used sql.NullString
	err := s.rdb.QueryRowContext(ctx, `SELECT handle, hub, project, agent, days, expires_at, used_at FROM pairing_codes WHERE code = ?`, p.Code).Scan(&p.Handle, &p.Hub, &p.Project, &p.Agent, &p.Days, &exp, &used)
	if err != nil || used.Valid {
		return nil
	}
	t, err := time.Parse(time.RFC3339, exp)
	if err != nil || time.Now().After(t) {
		return nil
	}
	p.ExpiresAt = t
	return p
}

// RedeemPairingCode обменивает код на токен устройства (одноразово); возвращает токен и запись кода.
func (s *Store) RedeemPairingCode(ctx context.Context, code, deviceName string) (string, *Pairing, error) {
	return s.RedeemPairingCodeAs(ctx, code, deviceName, "")
}

// RedeemPairingCodeAs — то же, но клиент может сам назвать агента (agent), если код выписан без привязки.
func (s *Store) RedeemPairingCodeAs(ctx context.Context, code, deviceName, agent string) (string, *Pairing, error) {
	p := s.PeekPairingCode(ctx, code)
	if p == nil {
		return "", nil, errors.New("код не найден, истёк или уже использован")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE pairing_codes SET used_at = ?, device = ? WHERE code = ? AND used_at IS NULL`, now(), deviceName, p.Code)
	if err != nil {
		return "", nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return "", nil, errors.New("код уже использован")
	}
	if deviceName == "" {
		deviceName = "agent"
	}
	if p.Agent == "" {
		p.Agent = agent
	}
	if p.Agent != "" {
		if err := s.PutAgent(ctx, p.Handle, p.Agent, ""); err != nil {
			return "", nil, err
		}
	}
	tok, err := s.IssueToken(ctx, TokenSpec{Handle: p.Handle, Name: deviceName, Kind: "device", Agent: p.Agent, Days: p.Days})
	return tok, p, err
}

// Device — токен как устройство (для страницы /me и присутствия).
type Device struct {
	ID, Name, Kind, Hub, CreatedAt, LastUsedAt string
	Agent                                      string // токен привязан к агенту
	ExpiresAt                                  string // "" — бессрочный
	Scope                                      string // ScopeMCP — ссылка MCP
}

// ListDevices — живые токены аккаунта.
func (s *Store) ListDevices(ctx context.Context, handle string) ([]Device, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT id, name, kind, hub, created_at, COALESCE(last_used_at, ''), agent, expires_at, scope FROM tokens t WHERE handle = ? AND `+liveToken+` ORDER BY created_at`, handle)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Device
	for rows.Next() {
		var d Device
		if err := rows.Scan(&d.ID, &d.Name, &d.Kind, &d.Hub, &d.CreatedAt, &d.LastUsedAt, &d.Agent, &d.ExpiresAt, &d.Scope); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ListHubDevices — устройства всех участников хаба (присутствие).
func (s *Store) ListHubDevices(ctx context.Context, hub string) (map[string][]Device, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT t.handle, t.id, t.name, t.kind, t.hub, t.created_at, COALESCE(t.last_used_at, ''), t.agent
		FROM tokens t JOIN memberships m ON m.handle = t.handle AND m.hub = ? AND m.left_at IS NULL
		WHERE t.revoked_at IS NULL AND (t.hub = '' OR t.hub = ?) ORDER BY t.handle, t.created_at`, hub, hub)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]Device{}
	for rows.Next() {
		var h string
		var d Device
		if err := rows.Scan(&h, &d.ID, &d.Name, &d.Kind, &d.Hub, &d.CreatedAt, &d.LastUsedAt, &d.Agent); err != nil {
			return nil, err
		}
		out[h] = append(out[h], d)
	}
	return out, rows.Err()
}

// GetTokenByID — живой токен по id (для cookie-сессии веба).
func (s *Store) GetTokenByID(ctx context.Context, id string) (*Token, error) {
	t := &Token{}
	err := s.rdb.QueryRowContext(ctx, `SELECT t.id, t.handle, t.name, t.kind, t.hub, t.agent, t.scope, t.expires_at FROM tokens t JOIN accounts a ON a.handle = t.handle
		WHERE t.id = ? AND `+liveToken+` AND `+liveAccount, id).Scan(&t.ID, &t.Handle, &t.Name, &t.Kind, &t.Hub, &t.Agent, &t.Scope, &t.ExpiresAt)
	if err != nil {
		return nil, err
	}
	return t, nil
}

// RevokeToken отзывает токен аккаунта.
func (s *Store) RevokeToken(ctx context.Context, handle, id string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE tokens SET revoked_at = ? WHERE id = ? AND handle = ? AND revoked_at IS NULL`, now(), id, handle)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("токен не найден")
	}
	return nil
}

// Invite — приглашение в хаб. Handle — если задан, приглашение только для этого логина.
type Invite struct {
	Code, Hub, Role, ExpiresAt, CreatedBy, Handle string
	MaxUses, Uses                                 int
}

// NewInvite создаёт приглашение; handle фиксирует логин приглашённого (пусто — любой).
func (s *Store) NewInvite(ctx context.Context, hub, role, createdBy string, ttl time.Duration, maxUses int, handle string) (*Invite, error) {
	b := make([]byte, 10)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	inv := &Invite{Code: hex.EncodeToString(b), Hub: hub, Role: role, ExpiresAt: time.Now().UTC().Add(ttl).Format(time.RFC3339), CreatedBy: createdBy, MaxUses: maxUses, Handle: handle}
	_, err := s.db.ExecContext(ctx, `INSERT INTO invites (code, hub, role, expires_at, max_uses, created_by, created_at, handle) VALUES (?,?,?,?,?,?,?,?)`,
		inv.Code, hub, role, inv.ExpiresAt, maxUses, createdBy, now(), handle)
	return inv, err
}

// GetInvite — живое приглашение или ошибка.
func (s *Store) GetInvite(ctx context.Context, code string) (*Invite, error) {
	inv := &Invite{}
	err := s.rdb.QueryRowContext(ctx, `SELECT code, hub, role, expires_at, created_by, max_uses, uses, handle FROM invites WHERE code = ?`, code).
		Scan(&inv.Code, &inv.Hub, &inv.Role, &inv.ExpiresAt, &inv.CreatedBy, &inv.MaxUses, &inv.Uses, &inv.Handle)
	if err != nil {
		return nil, errors.New("приглашение не найдено")
	}
	if t, err := time.Parse(time.RFC3339, inv.ExpiresAt); err != nil || time.Now().After(t) {
		return nil, errors.New("приглашение истекло")
	}
	if inv.MaxUses > 0 && inv.Uses >= inv.MaxUses {
		return nil, errors.New("приглашение уже использовано")
	}
	return inv, nil
}

// UseInvite засчитывает использование.
func (s *Store) UseInvite(ctx context.Context, code string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE invites SET uses = uses + 1 WHERE code = ?`, code)
	return err
}

// ListInvites — живые приглашения хаба.
func (s *Store) ListInvites(ctx context.Context, hub string) ([]Invite, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT code, hub, role, expires_at, created_by, max_uses, uses, handle FROM invites WHERE hub = ? AND expires_at > ? ORDER BY created_at DESC`, hub, now())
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

// AccountExists — есть ли такой handle.
func (s *Store) AccountExists(ctx context.Context, handle string) bool {
	_, err := s.GetAccount(ctx, handle)
	return err == nil
}

// --- веб-сессии -------------------------------------------------------------------------------------
//
// Сессия браузера — своя строка tokens с kind='web'. Значения токена у неё нет: в hash лежит «web:<id>», а не
// хеш какого-либо значения, поэтому как Bearer в API и пароль в git такая строка не пройдёт никогда.
// Подлинность cookie держится на подписи сервера, а не на тайне id.

const (
	// WebSessionTTL — сколько сессия живёт без использования.
	WebSessionTTL = 30 * 24 * time.Hour
	// WebSessionTouch — как часто отмечается использование сессии (чаще — лишняя запись на диск на каждый запрос).
	WebSessionTouch = 10 * time.Minute
)

// WebSession — строка токена под cookie веба: сама сессия (kind='web') или, у cookie старого образца,
// токен устройства, на котором сессия держалась раньше.
type WebSession struct {
	Token
	CreatedAt, LastUsedAt time.Time // LastUsedAt нулевой — использование ещё не отмечалось
	Bot                   bool      // аккаунт — бот
}

// NewWebSession заводит веб-сессию аккаунта и возвращает её id. name — как человек вошёл и с чего (для списка сессий).
func (s *Store) NewWebSession(ctx context.Context, handle, name string) (string, error) {
	if _, err := s.GetAccount(ctx, handle); err != nil {
		return "", fmt.Errorf("аккаунта %s нет", handle)
	}
	id := randomID("s_", 12)
	ts := now()
	_, err := s.db.ExecContext(ctx, `INSERT INTO tokens (id, handle, name, hash, kind, hub, created_at, last_used_at, agent) VALUES (?,?,?,?,'web','',?,?,'')`,
		id, handle, name, "web:"+id, ts, ts)
	return id, err
}

// GetWebSession — живая строка токена по id из cookie (аккаунт не отключён), любого вида: вид проверяет веб.
func (s *Store) GetWebSession(ctx context.Context, id string) (*WebSession, error) {
	ws := &WebSession{}
	var created, used, botOwner string
	err := s.rdb.QueryRowContext(ctx, `SELECT t.id, t.handle, t.name, t.kind, t.hub, t.agent, t.created_at, COALESCE(t.last_used_at, ''), a.bot_owner
		FROM tokens t JOIN accounts a ON a.handle = t.handle
		WHERE t.id = ? AND t.scope = '' AND `+liveToken+` AND a.disabled_at IS NULL AND NOT `+ssoPaused("a"), id).
		Scan(&ws.ID, &ws.Handle, &ws.Name, &ws.Kind, &ws.Hub, &ws.Agent, &created, &used, &botOwner)
	if err != nil {
		return nil, err
	}
	ws.CreatedAt, _ = time.Parse(time.RFC3339, created)
	ws.LastUsedAt, _ = time.Parse(time.RFC3339, used)
	ws.Bot = botOwner != ""
	return ws, nil
}

// TouchWebSession отмечает использование сессии в момент at — не чаще раза в WebSessionTouch.
func (s *Store) TouchWebSession(ctx context.Context, id string, at time.Time) error {
	at = at.UTC()
	_, err := s.db.ExecContext(ctx, `UPDATE tokens SET last_used_at = ? WHERE id = ? AND kind = 'web' AND revoked_at IS NULL AND (last_used_at IS NULL OR last_used_at < ?)`,
		at.Format(time.RFC3339), id, at.Add(-WebSessionTouch).Format(time.RFC3339))
	return err
}

// ListWebSessions — живые веб-сессии аккаунта, свежие сверху.
func (s *Store) ListWebSessions(ctx context.Context, handle string) ([]Device, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT id, name, kind, hub, created_at, COALESCE(last_used_at, ''), agent FROM tokens
		WHERE handle = ? AND kind = 'web' AND revoked_at IS NULL ORDER BY COALESCE(last_used_at, created_at) DESC, created_at DESC`, handle)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Device
	for rows.Next() {
		var d Device
		if err := rows.Scan(&d.ID, &d.Name, &d.Kind, &d.Hub, &d.CreatedAt, &d.LastUsedAt, &d.Agent); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// RevokeWebSessions отзывает веб-сессии аккаунта, кроме except («выйти везде»; except пустой — все).
// Токены устройств и ботов не трогает. Возвращает, сколько сессий отозвано.
func (s *Store) RevokeWebSessions(ctx context.Context, handle, except string) (int, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE tokens SET revoked_at = ? WHERE handle = ? AND kind = 'web' AND id <> ? AND revoked_at IS NULL`, now(), handle, except)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// ExpireWebSessions отзывает веб-сессии аккаунта, которыми не пользовались с момента before (handle пустой — у всех).
func (s *Store) ExpireWebSessions(ctx context.Context, handle string, before time.Time) (int, error) {
	q, args := `UPDATE tokens SET revoked_at = ? WHERE kind = 'web' AND revoked_at IS NULL AND COALESCE(last_used_at, created_at) < ?`, []any{now(), before.UTC().Format(time.RFC3339)}
	if handle != "" {
		q, args = q+` AND handle = ?`, append(args, handle)
	}
	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// --- приглашения: списание и занятые логины --------------------------------------------------------------

// ClaimInvite засчитывает использование приглашения одним условным запросом: из двух одновременных
// попыток на последнее место проходит одна. false — приглашения нет, оно истекло или исчерпано.
func (s *Store) ClaimInvite(ctx context.Context, code string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE invites SET uses = uses + 1 WHERE code = ? AND expires_at > ? AND (max_uses = 0 OR uses < max_uses)`, code, now())
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// UnclaimInvite возвращает использование, засчитанное ClaimInvite (регистрация или вступление не состоялись).
func (s *Store) UnclaimInvite(ctx context.Context, code string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE invites SET uses = uses - 1 WHERE code = ? AND uses > 0`, code)
	return err
}

// InviteReserves — есть ли живое именное приглашение на этот логин (без учёта регистра): такой логин
// ждёт своего человека, заводить на него бота нельзя.
func (s *Store) InviteReserves(ctx context.Context, handle string) bool {
	var n int
	_ = s.rdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM invites WHERE handle <> '' AND lower(handle) = lower(?) AND expires_at > ? AND (max_uses = 0 OR uses < max_uses)`, handle, now()).Scan(&n)
	return n > 0
}

// AccountLike — логин существующего аккаунта, совпадающий с handle без учёта регистра ("" — такого нет):
// «Bob» и «bob» — разные строки в базе, но один человек для всех, кто читает адрес глазами.
func (s *Store) AccountLike(ctx context.Context, handle string) string {
	var h string
	_ = s.rdb.QueryRowContext(ctx, `SELECT handle FROM accounts WHERE lower(handle) = lower(?) ORDER BY created_at LIMIT 1`, handle).Scan(&h)
	return h
}

// PeekTelegramCode — аккаунт живого кода Telegram; код не гасится (страница подтверждения входа).
func (s *Store) PeekTelegramCode(ctx context.Context, code, kind string) (string, error) {
	var handle string
	err := s.rdb.QueryRowContext(ctx, `SELECT handle FROM telegram_codes WHERE code = ? AND kind = ? AND expires_at > ?`, code, kind, now()).Scan(&handle)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errors.New("код не найден или истёк")
	}
	return handle, err
}

// schemaWebCutoff — «выйти везде»: cookie старого образца (сессия на токене устройства), выданные раньше
// этого момента, на новую сессию не пересаживаются. Веб-сессии нового образца гасятся отзывом строк.
const schemaWebCutoff = `
CREATE TABLE IF NOT EXISTS web_cutoff (handle TEXT PRIMARY KEY, at TEXT NOT NULL);
`

// SetWebCutoff запоминает момент «выйти везде» для аккаунта.
func (s *Store) SetWebCutoff(ctx context.Context, handle string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO web_cutoff (handle, at) VALUES (?,?) ON CONFLICT(handle) DO UPDATE SET at = excluded.at`,
		handle, at.UTC().Format(time.RFC3339))
	return err
}

// WebCutoff — момент последнего «выйти везде» (нулевой — не было).
func (s *Store) WebCutoff(ctx context.Context, handle string) time.Time {
	var at string
	_ = s.rdb.QueryRowContext(ctx, `SELECT at FROM web_cutoff WHERE handle = ?`, handle).Scan(&at)
	t, _ := time.Parse(time.RFC3339, at)
	return t
}

// DiscardAccount стирает только что созданный аккаунт, чья регистрация не состоялась: строку аккаунта,
// токены и членства. В отличие от DeleteAccount логин не выводится из оборота — человек повторит регистрацию.
func (s *Store) DiscardAccount(ctx context.Context, handle string) error {
	for _, q := range []string{`DELETE FROM tokens WHERE handle = ?`, `DELETE FROM memberships WHERE handle = ?`, `DELETE FROM accounts WHERE handle = ?`} {
		if _, err := s.db.ExecContext(ctx, q, handle); err != nil {
			return err
		}
	}
	return nil
}

// LoadSecret читает (или создаёт) секрет для подписи cookie в каталоге данных.
func LoadSecret(dataDir string) ([]byte, error) {
	p := filepath.Join(dataDir, "secret.key")
	if b, err := os.ReadFile(p); err == nil && len(b) >= 32 {
		return b, nil
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		return nil, err
	}
	return b, nil
}
