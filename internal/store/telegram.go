package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// Telegram: привязка чата к аккаунту, одноразовые коды (привязка, вход), соответствие
// отправленных ботом сообщений письмам (для ответа реплаем), курсоры уведомлений по хабам,
// состояние самого бота (telegram_state: offset getUpdates).
//
// Отключённый или приостановленный аккаунт (liveAccount) для бота не существует: его чат, код и дайджест
// не находятся, пока аккаунт не включат снова; сама привязка при этом сохраняется.
const schemaTelegram = `
CREATE TABLE IF NOT EXISTS telegram_chats (
  handle TEXT PRIMARY KEY, chat_id INTEGER NOT NULL UNIQUE, username TEXT NOT NULL DEFAULT '', linked_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS telegram_codes (
  code TEXT PRIMARY KEY, handle TEXT NOT NULL, kind TEXT NOT NULL, expires_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS telegram_msgs (
  chat_id INTEGER NOT NULL, message_id INTEGER NOT NULL, hub TEXT NOT NULL, file TEXT NOT NULL, at TEXT NOT NULL,
  PRIMARY KEY (chat_id, message_id));
CREATE TABLE IF NOT EXISTS notify_cursors (hub TEXT PRIMARY KEY, seq INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS telegram_state (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '');
`

// TelegramChat — привязанный чат аккаунта.
type TelegramChat struct {
	Handle             string
	ChatID             int64
	Username, LinkedAt string
	Digest             bool   // присылать дайджест раз в сутки
	Notes              bool   // присылать и заметки, а не только задачи
	DigestSent         string // день последнего дайджеста, YYYY-MM-DD
}

// NewTelegramCode выдаёт одноразовый код (kind: link | login); прежние коды того же вида у аккаунта отменяются.
func (s *Store) NewTelegramCode(ctx context.Context, handle, kind string, ttl time.Duration) (string, error) {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM telegram_codes WHERE handle = ? AND kind = ?`, handle, kind); err != nil {
		return "", err
	}
	code := randomID("", 10)
	_, err := s.db.ExecContext(ctx, `INSERT INTO telegram_codes (code, handle, kind, expires_at) VALUES (?,?,?,?)`,
		code, handle, kind, time.Now().UTC().Add(ttl).Format(time.RFC3339))
	return code, err
}

// UseTelegramCode гасит код и возвращает аккаунт; код отключённого аккаунта не подходит.
func (s *Store) UseTelegramCode(ctx context.Context, code, kind string) (string, error) {
	var handle string
	err := s.rdb.QueryRowContext(ctx, `SELECT c.handle FROM telegram_codes c JOIN accounts a ON a.handle = c.handle
		WHERE c.code = ? AND c.kind = ? AND c.expires_at > ? AND `+liveAccount+``, code, kind, now()).Scan(&handle)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("код не найден или истёк")
	}
	if err != nil {
		return "", err
	}
	_, _ = s.db.ExecContext(ctx, `DELETE FROM telegram_codes WHERE code = ?`, code)
	return handle, nil
}

// LinkTelegram привязывает чат к аккаунту (чат может быть привязан только к одному аккаунту).
func (s *Store) LinkTelegram(ctx context.Context, handle string, chatID int64, username string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM telegram_chats WHERE chat_id = ? OR handle = ?`, chatID, handle); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO telegram_chats (handle, chat_id, username, linked_at) VALUES (?,?,?,?)`, handle, chatID, username, now())
	return err
}

// UnlinkTelegram отвязывает чат аккаунта.
func (s *Store) UnlinkTelegram(ctx context.Context, handle string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM telegram_chats WHERE handle = ?`, handle)
	return err
}

// UnlinkTelegramChat отвязывает чат по его id (бот заблокирован, чат удалён) и возвращает аккаунт,
// которому он принадлежал ("" — чат не был привязан).
func (s *Store) UnlinkTelegramChat(ctx context.Context, chatID int64) (string, error) {
	var handle string
	err := s.rdb.QueryRowContext(ctx, `SELECT handle FROM telegram_chats WHERE chat_id = ?`, chatID).Scan(&handle)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM telegram_chats WHERE chat_id = ?`, chatID)
	return handle, err
}

// TelegramChat — чат аккаунта (nil, если не привязан или аккаунт отключён).
func (s *Store) TelegramChat(ctx context.Context, handle string) (*TelegramChat, error) {
	c := &TelegramChat{}
	var dg, notes int
	err := s.rdb.QueryRowContext(ctx, `SELECT t.handle, t.chat_id, t.username, t.linked_at, t.digest, t.digest_sent, t.notes FROM telegram_chats t JOIN accounts a ON a.handle = t.handle
		WHERE t.handle = ? AND `+liveAccount+``, handle).Scan(&c.Handle, &c.ChatID, &c.Username, &c.LinkedAt, &dg, &c.DigestSent, &notes)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	c.Digest, c.Notes = dg == 1, notes == 1
	return c, err
}

// SetTelegramDigest включает или выключает ежедневный дайджест для чата.
func (s *Store) SetTelegramDigest(ctx context.Context, handle string, on bool) error {
	v := 0
	if on {
		v = 1
	}
	_, err := s.db.ExecContext(ctx, `UPDATE telegram_chats SET digest = ? WHERE handle = ?`, v, handle)
	return err
}

// SetTelegramNotes — присылать в чат и заметки (или только задачи).
func (s *Store) SetTelegramNotes(ctx context.Context, handle string, on bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE telegram_chats SET notes = ? WHERE handle = ?`, b2i(on), handle)
	return err
}

// ListDigestChats — чаты, которые ждут дайджест (без отключённых аккаунтов).
func (s *Store) ListDigestChats(ctx context.Context) ([]TelegramChat, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT t.handle, t.chat_id, t.username, t.linked_at, t.digest_sent FROM telegram_chats t JOIN accounts a ON a.handle = t.handle
		WHERE t.digest = 1 AND `+liveAccount+` ORDER BY t.handle`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TelegramChat
	for rows.Next() {
		c := TelegramChat{Digest: true}
		if err := rows.Scan(&c.Handle, &c.ChatID, &c.Username, &c.LinkedAt, &c.DigestSent); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// MarkDigestSent запоминает день отправленного дайджеста.
func (s *Store) MarkDigestSent(ctx context.Context, handle, day string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE telegram_chats SET digest_sent = ? WHERE handle = ?`, day, handle)
	return err
}

// TelegramHandle — аккаунт по чату ("" — чат не привязан или аккаунт отключён).
func (s *Store) TelegramHandle(ctx context.Context, chatID int64) (string, error) {
	var h string
	err := s.rdb.QueryRowContext(ctx, `SELECT t.handle FROM telegram_chats t JOIN accounts a ON a.handle = t.handle
		WHERE t.chat_id = ? AND `+liveAccount+``, chatID).Scan(&h)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return h, err
}

// ListTelegramAdmins — привязанные чаты администраторов сервиса (без отключённых).
func (s *Store) ListTelegramAdmins(ctx context.Context) ([]TelegramChat, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT t.handle, t.chat_id, t.username, t.linked_at FROM telegram_chats t JOIN accounts a ON a.handle = t.handle
		WHERE a.is_admin = 1 AND `+liveAccount+` ORDER BY t.handle`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TelegramChat
	for rows.Next() {
		var c TelegramChat
		if err := rows.Scan(&c.Handle, &c.ChatID, &c.Username, &c.LinkedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// RememberTelegramMsg запоминает, какому письму соответствует сообщение бота.
func (s *Store) RememberTelegramMsg(ctx context.Context, chatID, msgID int64, hub, file string) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO telegram_msgs (chat_id, message_id, hub, file, at) VALUES (?,?,?,?,?)`, chatID, msgID, hub, file, now())
	return err
}

// TelegramMsg — письмо, которому соответствует сообщение бота.
func (s *Store) TelegramMsg(ctx context.Context, chatID, msgID int64) (hub, file string, err error) {
	err = s.rdb.QueryRowContext(ctx, `SELECT hub, file FROM telegram_msgs WHERE chat_id = ? AND message_id = ?`, chatID, msgID).Scan(&hub, &file)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return hub, file, err
}

// NotifyCursor — до какого seq хаба уведомления уже разосланы (-1 — курсора ещё нет).
func (s *Store) NotifyCursor(ctx context.Context, hub string) (int64, error) {
	var seq int64
	err := s.rdb.QueryRowContext(ctx, `SELECT seq FROM notify_cursors WHERE hub = ?`, hub).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return -1, nil
	}
	return seq, err
}

// SetNotifyCursor запоминает seq хаба, до которого уведомления разосланы.
func (s *Store) SetNotifyCursor(ctx context.Context, hub string, seq int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO notify_cursors (hub, seq) VALUES (?,?) ON CONFLICT(hub) DO UPDATE SET seq = excluded.seq`, hub, seq)
	return err
}

// TelegramOffset — с какого update_id бот продолжит getUpdates (0 — с начала очереди). Ключ — id бота:
// у другого бота своя нумерация апдейтов, чужой offset заставил бы его молча пропускать сообщения.
func (s *Store) TelegramOffset(ctx context.Context, bot int64) (int64, error) {
	var v string
	err := s.rdb.QueryRowContext(ctx, `SELECT value FROM telegram_state WHERE key = ?`, "offset:"+strconv.FormatInt(bot, 10)).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	off, _ := strconv.ParseInt(v, 10, 64)
	return off, nil
}

// SetTelegramOffset запоминает offset getUpdates бота.
func (s *Store) SetTelegramOffset(ctx context.Context, bot, offset int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO telegram_state (key, value) VALUES (?,?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		"offset:"+strconv.FormatInt(bot, 10), strconv.FormatInt(offset, 10))
	return err
}

// HubSeqs — текущий seq каждого хаба.
func (s *Store) HubSeqs(ctx context.Context) (map[string]int64, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT slug, seq FROM hubs`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var slug string
		var seq int64
		if err := rows.Scan(&slug, &seq); err != nil {
			return nil, err
		}
		out[slug] = seq
	}
	return out, rows.Err()
}

// ListMessagesSince — письма хаба, созданные в (since, upto], по порядку появления.
func (s *Store) ListMessagesSince(ctx context.Context, hub string, since, upto int64) ([]MessageRow, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT hub, file, dir, from_handle, from_project, to_label, kind, title, date, re, ref, secret, status, claimed_by, thread_root, trust, secret_flag, seq_created, seq_updated, commit_sha
		FROM messages WHERE hub = ? AND seq_created > ? AND seq_created <= ? ORDER BY seq_created`, hub, since, upto)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MessageRow
	for rows.Next() {
		var m MessageRow
		var flag int
		if err := rows.Scan(&m.Hub, &m.File, &m.Dir, &m.FromHandle, &m.FromProject, &m.ToLabel, &m.Kind, &m.Title, &m.Date, &m.Re, &m.Ref, &m.Secret, &m.Status, &m.ClaimedBy, &m.ThreadRoot, &m.Trust, &flag, &m.SeqCreated, &m.SeqUpdated, &m.CommitSHA); err != nil {
			return nil, err
		}
		m.SecretFlag = flag == 1
		out = append(out, m)
	}
	return out, rows.Err()
}

// FindTokenID — id живого токена аккаунта по имени ("" — нет).
func (s *Store) FindTokenID(ctx context.Context, handle, name string) (string, error) {
	var id string
	err := s.rdb.QueryRowContext(ctx, `SELECT id FROM tokens WHERE handle = ? AND name = ? AND revoked_at IS NULL ORDER BY created_at DESC LIMIT 1`, handle, name).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// MuteHub — не присылать участнику письма и события хаба в Telegram (дайджест остаётся).
func (s *Store) MuteHub(ctx context.Context, handle, hub string) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO telegram_mutes (handle, hub, at) VALUES (?, ?, ?)`, handle, hub, now())
	return err
}

// UnmuteHub снимает заглушку.
func (s *Store) UnmuteHub(ctx context.Context, handle, hub string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM telegram_mutes WHERE handle = ? AND hub = ?`, handle, hub)
	return err
}

// MutedHubs — заглушённые хабы участника.
func (s *Store) MutedHubs(ctx context.Context, handle string) (map[string]bool, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT hub FROM telegram_mutes WHERE handle = ? ORDER BY hub`, handle)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out[h] = true
	}
	return out, rows.Err()
}

// HubMuted — заглушён ли хаб у участника.
func (s *Store) HubMuted(ctx context.Context, handle, hub string) bool {
	var n int
	_ = s.rdb.QueryRowContext(ctx, `SELECT count(*) FROM telegram_mutes WHERE handle = ? AND hub = ?`, handle, hub).Scan(&n)
	return n > 0
}
