package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/greevex/aixchange/internal/store"
)

func TestBackup(t *testing.T) {
	data := t.TempDir()
	st, err := store.Open(filepath.Join(data, "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateAccount(context.Background(), "alice", "Alice", "a@x"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(data, "hubs", "work.git", "refs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "hubs", "work.git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "vault.key"), []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	old := filepath.Join(out, "aixchange-2020-01-01-0000.tgz")
	_ = os.WriteFile(old, []byte("x"), 0o644)
	_ = os.Chtimes(old, time.Now().Add(-40*24*time.Hour), time.Now().Add(-40*24*time.Hour))
	path, err := runBackup(data, out, 14, time.Now()) // база открыта другим соединением — снимок всё равно консистентный
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Error("старый архив должен быть удалён по --keep")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]int64{}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names[h.Name] = h.Size
	}
	for _, want := range []string{"data/aixchange.db", "data/hubs/work.git/HEAD", "data/vault.key"} {
		if _, ok := names[want]; !ok {
			t.Errorf("в архиве нет %s: %v", want, names)
		}
	}
	if names["data/aixchange.db"] == 0 {
		t.Error("снимок базы пустой")
	}
	// снимок открывается как база и содержит данные
	tmp := t.TempDir()
	snapPath := filepath.Join(tmp, "snap.db")
	f2, _ := os.Open(path)
	gz2, _ := gzip.NewReader(f2)
	tr2 := tar.NewReader(gz2)
	for {
		h, err := tr2.Next()
		if err != nil {
			break
		}
		if h.Name == "data/aixchange.db" {
			b, _ := io.ReadAll(tr2)
			_ = os.WriteFile(snapPath, b, 0o644)
		}
	}
	f2.Close()
	st2, err := store.Open(snapPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if _, err := st2.GetAccount(context.Background(), "alice"); err != nil {
		t.Errorf("в снимке нет аккаунта: %v", err)
	}
}
