package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// В WAL чтение идёт своим пулом: открытая транзакция записи не задерживает чтение, незафиксированного не видно, а пул
// чтения сам ничего не пишет.
func TestReadPoolWAL(t *testing.T) {
	t.Setenv("AIXCHANGE_SQLITE_JOURNAL", "wal")
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "aixchange.db"))
	if err != nil {
		t.Skipf("WAL здесь не работает: %v", err) // WSL1, сетевые ФС
	}
	defer s.Close()
	if s.rdb == s.db {
		t.Skip("база не перешла в WAL")
	}
	if err := s.CreateAccount(ctx, "bob", "Боб", ""); err != nil {
		t.Fatal(err)
	}
	inTx, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- s.Batch(ctx, func(tx *Tx) error {
			if _, err := tx.tx.ExecContext(ctx, `UPDATE accounts SET name = 'Боб 2' WHERE handle = 'bob'`); err != nil {
				return err
			}
			close(inTx)
			<-release
			return nil
		})
	}()
	<-inTx
	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	acc, err := s.GetAccount(rctx, "bob")
	close(release)
	if err != nil {
		t.Fatalf("чтение ждало запись: %v", err)
	}
	if acc.Name != "Боб" {
		t.Errorf("чтение увидело незафиксированное: %q", acc.Name)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if acc, _ := s.GetAccount(ctx, "bob"); acc == nil || acc.Name != "Боб 2" {
		t.Errorf("после фиксации чтение не видит запись: %+v", acc)
	}
	if _, err := s.rdb.ExecContext(ctx, `DELETE FROM accounts`); err == nil {
		t.Error("пул чтения выполнил запись")
	}
}

// Без WAL пула нет: чтение и запись идут одним соединением, как раньше.
func TestReadPoolOffWithoutWAL(t *testing.T) {
	t.Setenv("AIXCHANGE_SQLITE_JOURNAL", "")
	s, err := Open(filepath.Join(t.TempDir(), "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.rdb != s.db {
		t.Error("пул чтения открыт в режиме delete")
	}
}
