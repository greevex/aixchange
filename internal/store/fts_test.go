package store

import (
	"context"
	"path/filepath"
	"testing"
)

// Строка FTS по письму находится через fts_rows: повторная запись заменяет её, хабы не мешают друг другу,
// очистка индекса хаба убирает и соответствие. База, где fts_rows ещё нет или где писал прежний
// бинарник, сверяется при старте.
func TestPutBodyByRowid(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "aixchange.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	put := func(hub, file, body string) {
		t.Helper()
		if err := s.Batch(ctx, func(tx *Tx) error { return tx.PutBody(hub, file, "заголовок", body) }); err != nil {
			t.Fatal(err)
		}
	}
	hits := func(hub, q string) int {
		t.Helper()
		m, err := s.SearchBodies(ctx, hub, q, 0)
		if err != nil {
			t.Fatal(err)
		}
		return len(m)
	}
	put("a", "x.md", "альфа")
	put("b", "x.md", "альфа")
	put("a", "x.md", "бета")
	if hits("a", "альфа") != 0 || hits("a", "бета") != 1 || hits("b", "альфа") != 1 {
		t.Fatalf("замена тела: a/альфа=%d a/бета=%d b/альфа=%d", hits("a", "альфа"), hits("a", "бета"), hits("b", "альфа"))
	}
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM messages_fts`).Scan(&n)
	if n != 2 {
		t.Fatalf("строк FTS %d, want 2", n)
	}
	if err := s.Batch(ctx, func(tx *Tx) error { return tx.ClearIndex("a") }); err != nil {
		t.Fatal(err)
	}
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM fts_rows WHERE hub = 'a'`).Scan(&n)
	if n != 0 || hits("b", "альфа") != 1 {
		t.Fatalf("очистка хаба a: fts_rows a=%d, b/альфа=%d", n, hits("b", "альфа"))
	}
	// база до fts_rows: соответствие переносится из FTS при старте, повторная запись не плодит строку
	if _, err := s.db.Exec(`DROP TABLE fts_rows`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	put("b", "x.md", "гамма")
	if hits("b", "альфа") != 0 || hits("b", "гамма") != 1 {
		t.Fatalf("после переноса: b/альфа=%d b/гамма=%d", hits("b", "альфа"), hits("b", "гамма"))
	}
	// откат: прежний бинарник заменил письмо и добавил новое, не зная о fts_rows; номера новых строк совпадают
	// с занятыми в fts_rows
	for _, q := range []string{
		`DELETE FROM messages_fts WHERE hub = 'b' AND file = 'x.md'`,
		`INSERT INTO messages_fts (hub, file, title, body) VALUES ('b', 'y.md', 'заголовок', 'дельта')`,
		`INSERT INTO messages_fts (hub, file, title, body) VALUES ('b', 'x.md', 'заголовок', 'эпсилон')`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	put("b", "x.md", "дзета")
	put("b", "z.md", "эта")
	for q, want := range map[string]int{"гамма": 0, "эпсилон": 0, "дельта": 1, "дзета": 1, "эта": 1} {
		if got := hits("b", q); got != want {
			t.Errorf("после отката и обновления: b/%s=%d, ждали %d", q, got, want)
		}
	}
}
