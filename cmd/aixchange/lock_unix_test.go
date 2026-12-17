//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Замок каталога данных: второй serve не стартует; reindex, repack, hub delete и account delete при работающем
// сервере отказывают одной строкой с подсказкой, ничего не открывая; без сервера идут; команда CLI держит замок —
// serve ждёт её окончания.
func TestDataLock(t *testing.T) {
	dir := t.TempDir()
	srv, err := lockServe(dir)
	if err != nil {
		t.Fatal(err)
	}
	pid := fmt.Sprintf("pid %d", os.Getpid())
	if _, err := lockServe(dir); err == nil || !strings.Contains(err.Error(), "сервер уже запущен на этих данных") || !strings.Contains(err.Error(), pid) {
		t.Fatalf("второй serve: %v", err)
	}
	for name, run := range map[string]func() error{
		"reindex":        func() error { return cmdReindex([]string{"work", "--data", dir}) },
		"repack":         func() error { return cmdRepack([]string{"--data", dir}) },
		"hub delete":     func() error { return cmdHub([]string{"delete", "work", "--yes", "--data", dir}) },
		"account delete": func() error { return cmdAccount([]string{"delete", "bob", "--yes", "--data", dir}) },
	} {
		err := run()
		if err == nil || !strings.HasPrefix(err.Error(), "сервер работает на этих данных ("+pid+"): останови его (sudo systemctl stop aixchange)") || strings.Contains(err.Error(), "\n") {
			t.Errorf("%s при работающем сервере: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "aixchange.db")); !os.IsNotExist(err) {
		t.Fatalf("команда открыла базу, хотя замок занят: %v", err)
	}
	if err := cmdHub([]string{"delete", "work", "--data", dir}); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("без --yes сначала просьба о подтверждении: %v", err)
	}

	srv.Release()
	if err := cmdRepack([]string{"--data", dir}); err != nil {
		t.Fatalf("repack без сервера: %v", err)
	}
	cli, err := lockCLI(dir, "reindex", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockServe(dir); err == nil || !strings.Contains(err.Error(), "идёт aixchange reindex") {
		t.Fatalf("serve при идущем reindex: %v", err)
	}
	if _, err := lockCLI(dir, "repack", ""); err == nil || !strings.Contains(err.Error(), "уже идёт aixchange reindex") {
		t.Fatalf("две команды разом: %v", err)
	}
	cli.Release()
	l, err := lockServe(dir)
	if err != nil {
		t.Fatalf("после окончания команды serve стартует: %v", err)
	}
	l.Release()
}
