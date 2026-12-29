package store

import "context"

// KindDirect — хаб личной переписки двух людей (hubs.kind); "" — обычный хаб.
const KindDirect = "dm"

// DirectHub — хаб личной переписки a и b (a < b); "" — ещё нет.
func (s *Store) DirectHub(ctx context.Context, a, b string) string {
	var slug string
	_ = s.rdb.QueryRowContext(ctx, `SELECT hub FROM direct_hubs WHERE a = ? AND b = ?`, a, b).Scan(&slug)
	return slug
}

// CreateDirectHub заводит хаб личной переписки и обоих участников одной транзакцией.
func (s *Store) CreateDirectHub(ctx context.Context, slug, name, a, b string) error {
	return s.Batch(ctx, func(t *Tx) error {
		if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO hubs (slug, name, history, created_at, kind, daily_budget) VALUES (?,?,'immutable',?,?,200)`, slug, name, now(), KindDirect); err != nil {
			return err
		}
		for _, h := range []string{a, b} {
			if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO memberships (hub, handle, role, joined_at) VALUES (?,?,'member',?)`, slug, h, now()); err != nil {
				return err
			}
		}
		_, err := t.tx.ExecContext(t.ctx, `INSERT INTO direct_hubs (a, b, hub) VALUES (?,?,?)`, a, b, slug)
		return err
	})
}

// ShareHub — есть ли у двух людей общий хаб, кроме личной переписки.
func (s *Store) ShareHub(ctx context.Context, a, b string) bool {
	var n int
	_ = s.rdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM memberships x JOIN memberships y ON y.hub = x.hub JOIN hubs h ON h.slug = x.hub
		WHERE x.handle = ? AND y.handle = ? AND x.left_at IS NULL AND y.left_at IS NULL AND h.kind <> ?`, a, b, KindDirect).Scan(&n)
	return n > 0
}

// DirectPeers — личные переписки человека: хаб → собеседник.
func (s *Store) DirectPeers(ctx context.Context, handle string) map[string]string {
	out := map[string]string{}
	rows, err := s.rdb.QueryContext(ctx, `SELECT hub, CASE WHEN a = ? THEN b ELSE a END FROM direct_hubs WHERE a = ? OR b = ?`, handle, handle, handle)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var hub, peer string
		if rows.Scan(&hub, &peer) == nil {
			out[hub] = peer
		}
	}
	return out
}

// CountDirectHubs — сколько личных переписок на сервисе (админке видно число, но не между кем).
func (s *Store) CountDirectHubs(ctx context.Context) int {
	var n int
	_ = s.rdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM direct_hubs`).Scan(&n)
	return n
}
