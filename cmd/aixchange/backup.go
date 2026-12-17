package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/greevex/aixchange/internal/store"
)

// cmdBackup — `aixchange backup <каталог> [--data D] [--keep N]`: tgz каталога данных с консистентным
// снимком базы (VACUUM INTO), старые архивы старше N дней стираются.
func cmdBackup(args []string) error {
	fs := flag.NewFlagSet("backup", flag.ExitOnError)
	data := dataFlag(fs)
	keep := fs.Int("keep", 14, "сколько дней хранить архивы (0 — не удалять)")
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		return fmt.Errorf("backup <каталог для архивов> [--data D] [--keep N]")
	}
	dir := fs.Arg(0)
	_ = fs.Parse(fs.Args()[1:]) // флаги после каталога тоже считаются (cron: backup <dir> --data … --keep …)
	out, err := runBackup(*data, dir, *keep, time.Now())
	if err != nil {
		return err
	}
	st, _ := os.Stat(out)
	fmt.Printf("бэкап: %s (%.1f МБ)\n", out, float64(st.Size())/1048576)
	return nil
}

// runBackup пишет <outDir>/aixchange-<YYYY-MM-DD-HHMM>.tgz: всё из data, но aixchange.db — снимком.
func runBackup(dataDir, outDir string, keepDays int, now time.Time) (string, error) {
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return "", err
	}
	dbPath := filepath.Join(dataDir, "aixchange.db")
	snap := filepath.Join(outDir, ".aixchange-snapshot.db")
	_ = os.Remove(snap)
	if _, err := os.Stat(dbPath); err == nil {
		st, err := store.Open(dbPath)
		if err != nil {
			return "", err
		}
		err = st.Snapshot(context.Background(), snap)
		st.Close()
		if err != nil {
			return "", fmt.Errorf("снимок базы: %w", err)
		}
		defer os.Remove(snap)
	}
	name := "aixchange-" + now.UTC().Format("2006-01-02-1504") + ".tgz"
	out := filepath.Join(outDir, name)
	// в архиве база, ключи vault и cookie: читать его должен только пользователь сервиса
	f, err := os.OpenFile(out+".part", os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	add := func(name, path string, info fs.FileInfo) error {
		h, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		h.Name = name
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		src, err := os.Open(path)
		if err != nil {
			return err
		}
		defer src.Close()
		_, err = io.Copy(tw, src)
		return err
	}
	walkErr := filepath.WalkDir(dataDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dataDir, path)
		if rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		base := filepath.Base(path)
		if strings.HasPrefix(base, "aixchange.db") { // сама база, -journal, -wal — вместо них снимок
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return add("data/"+rel, path, info)
	})
	if walkErr == nil {
		if info, err := os.Stat(snap); err == nil {
			walkErr = add("data/aixchange.db", snap, info)
		}
	}
	if walkErr != nil {
		tw.Close()
		gz.Close()
		f.Close()
		os.Remove(out + ".part")
		return "", walkErr
	}
	if err := tw.Close(); err != nil {
		return "", err
	}
	if err := gz.Close(); err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(out+".part", out); err != nil {
		return "", err
	}
	if keepDays > 0 {
		cut := now.Add(-time.Duration(keepDays) * 24 * time.Hour)
		entries, _ := os.ReadDir(outDir)
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), "aixchange-") || !strings.HasSuffix(e.Name(), ".tgz") {
				continue
			}
			if info, err := e.Info(); err == nil && info.ModTime().Before(cut) {
				_ = os.Remove(filepath.Join(outDir, e.Name()))
			}
		}
	}
	return out, nil
}
