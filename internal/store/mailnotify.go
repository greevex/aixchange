package store

import (
	"context"
	"time"
)

// Уведомления почтой: кому и как часто, докуда рассказано по каждому хабу. Выключены, пока человек не включит сам,
// и уходят только на адрес, который он подтвердил (accounts.email_ok — подтверждённый адрес; сменилась почта —
// подтверждение не действует).
const schemaMailNotify = `
CREATE TABLE IF NOT EXISTS mail_cursors (handle TEXT NOT NULL, hub TEXT NOT NULL, seq INTEGER NOT NULL, PRIMARY KEY (handle, hub));
`

// Как часто слать.
const (
	MailOff   = ""
	MailSoon  = "soon"  // пачкой, не чаще раза в четверть часа
	MailDaily = "daily" // раз в день утром
)

// MailPref — настройка человека.
type MailPref struct {
	Handle, Email string
	Mode          string
	Confirmed     bool      // адрес подтверждён
	Last          time.Time // когда ушло последнее письмо
	Fails         int       // неудач подряд
}

const mailPrefCols = `handle, email, mail_mode, email <> '' AND email_ok = email, mail_last, mail_fails`

func scanMailPref(scan func(...any) error) (MailPref, error) {
	var p MailPref
	var last string
	err := scan(&p.Handle, &p.Email, &p.Mode, &p.Confirmed, &last, &p.Fails)
	p.Last, _ = time.Parse(time.RFC3339, last)
	return p, err
}

// MailPref — настройка одного человека.
func (s *Store) MailPref(ctx context.Context, handle string) MailPref {
	p, _ := scanMailPref(s.rdb.QueryRowContext(ctx, `SELECT `+mailPrefCols+` FROM accounts WHERE handle = ?`, handle).Scan)
	return p
}

// MailSubscribers — кому сейчас можно слать: включил, адрес подтверждён, аккаунт действует.
func (s *Store) MailSubscribers(ctx context.Context) ([]MailPref, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT `+mailPrefCols+` FROM accounts a WHERE mail_mode <> '' AND email <> '' AND email_ok = email AND `+liveAccount+` ORDER BY handle`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MailPref
	for rows.Next() {
		p, err := scanMailPref(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SetMailMode меняет частоту. Курсоры сбрасываются: рассказываем о том, что придёт после включения.
func (s *Store) SetMailMode(ctx context.Context, handle, mode string) error {
	return s.Batch(ctx, func(t *Tx) error {
		if _, err := t.tx.ExecContext(t.ctx, `DELETE FROM mail_cursors WHERE handle = ?`, handle); err != nil {
			return err
		}
		if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO mail_cursors (handle, hub, seq) SELECT m.handle, m.hub, h.seq FROM memberships m JOIN hubs h ON h.slug = m.hub
			WHERE m.handle = ? AND m.left_at IS NULL AND ? <> ''`, handle, mode); err != nil {
			return err
		}
		_, err := t.tx.ExecContext(t.ctx, `UPDATE accounts SET mail_mode = ?, mail_fails = 0 WHERE handle = ?`, mode, handle)
		return err
	})
}

// ConfirmEmail отмечает, что адрес принадлежит человеку.
func (s *Store) ConfirmEmail(ctx context.Context, handle, email string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE accounts SET email_ok = ? WHERE handle = ?`, email, handle)
	return err
}

// MailCursors — докуда человеку рассказано: хаб → seq.
func (s *Store) MailCursors(ctx context.Context, handle string) (map[string]int64, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT hub, seq FROM mail_cursors WHERE handle = ?`, handle)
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

// SaveMailCursors запоминает, докуда рассказано; sent — письмо ушло (или рассказывать было нечего — false).
func (s *Store) SaveMailCursors(ctx context.Context, handle string, cur map[string]int64, sent bool, at time.Time) error {
	return s.Batch(ctx, func(t *Tx) error {
		for hub, seq := range cur {
			if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO mail_cursors (handle, hub, seq) VALUES (?,?,?) ON CONFLICT(handle, hub) DO UPDATE SET seq = excluded.seq`, handle, hub, seq); err != nil {
				return err
			}
		}
		if !sent {
			return nil
		}
		_, err := t.tx.ExecContext(t.ctx, `UPDATE accounts SET mail_last = ?, mail_fails = 0 WHERE handle = ?`, at.UTC().Format(time.RFC3339), handle)
		return err
	})
}

// MailFailed считает неудачи подряд и возвращает, сколько их стало.
func (s *Store) MailFailed(ctx context.Context, handle string) int {
	var n int
	_ = s.db.QueryRowContext(ctx, `UPDATE accounts SET mail_fails = mail_fails + 1 WHERE handle = ? RETURNING mail_fails`, handle).Scan(&n)
	return n
}
