package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// Сбой между ALTER и UPDATE умолчаний не оставляет наборы лимитов без значений: колонка откатывается вместе с UPDATE,
// следующий старт добавляет её заново и проставляет умолчания. Лимит, снятый администратором (0), старт не трогает.
func TestMigratePlanDefaultsAtomic(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "aixchange.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// база «до колонок vault»: наборы лимитов уже есть, колонок secrets/secret_days нет; UPDATE наборов падает
	for _, q := range []string{
		`ALTER TABLE plans DROP COLUMN secrets`,
		`ALTER TABLE plans DROP COLUMN secret_days`,
		`CREATE TRIGGER plans_fail BEFORE UPDATE ON plans BEGIN SELECT RAISE(ABORT, 'сбой посреди миграции'); END`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	s.Close()
	if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "сбой посреди миграции") {
		t.Fatalf("миграция должна упасть на UPDATE: %v", err)
	}
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('plans') WHERE name IN ('secrets', 'secret_days')`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("после сбоя колонки остались (%d, %v): следующий старт пропустил бы умолчания", n, err)
	}
	if _, err := raw.Exec(`DROP TRIGGER plans_fail`); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.GetPlan(ctx, "free")
	if err != nil || p.Secrets != 20 || p.SecretDays != 7 {
		t.Fatalf("умолчания vault у free: %+v %v", p, err)
	}
	if _, err := s.db.Exec(`UPDATE plans SET secrets = 0 WHERE name = 'free'`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if p, _ := s.GetPlan(ctx, "free"); p.Secrets != 0 {
		t.Fatalf("перезапуск вернул снятый администратором лимит: %d", p.Secrets)
	}
}
