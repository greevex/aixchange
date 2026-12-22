package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/greevex/aixchange/internal/hub"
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
	snapshot := func() error {
		_ = os.Remove(snap)
		if _, err := os.Stat(dbPath); err != nil {
			return nil
		}
		st, err := store.Open(dbPath)
		if err != nil {
			return err
		}
		defer st.Close()
		if err := st.Snapshot(context.Background(), snap); err != nil {
			return fmt.Errorf("снимок базы: %w", err)
		}
		return nil
	}
	defer os.Remove(snap)
	name := "aixchange-" + now.UTC().Format("2006-01-02-1504") + ".tgz"
	out := filepath.Join(outDir, name)
	// repack на живом сервере может убрать пак, а удаление письма — переписать историю хаба, пока его копируем:
	// тогда архив пишется заново, с новым снимком базы (до трёх раз)
	var err error
	for try := 1; try <= 3; try++ {
		if err = snapshot(); err != nil {
			break
		}
		var again bool
		again, err = writeArchive(dataDir, snap, out+".part")
		if err != nil || !again {
			break
		}
		if try == 3 {
			err = fmt.Errorf("хабы трижды менялись во время копирования (repack или удаление письма) — повтори бэкап позже")
		}
	}
	if err != nil {
		os.Remove(out + ".part")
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

// writeArchive пишет tgz каталога данных в part. Порядок важен для живого сервера: сначала всё, кроме объектов
// хабов (ссылки refs, packed-refs, HEAD), потом objects/ — объекты git только добавляются, поэтому всё, на что
// указывают снятые ссылки, к моменту копирования объектов уже лежит на диске. Карантин push (objects/incoming-*)
// не копируется. Файл, исчезнувший между листингом и чтением (push убрал карантин, repack — loose-объект),
// пропускается; исчезнувший пак — again: его объекты могли уйти в новый пак, которого листинг не видел.
// Единственное, что стирает достижимые объекты, — удаление письма: оно сначала переставляет main на переписанную
// историю. Поэтому в конце снятый main каждого хаба должен быть предком нынешнего, иначе — again.
func writeArchive(dataDir, snap, part string) (again bool, err error) {
	f, err := os.OpenFile(part, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return false, err
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	mains := map[string]string{} // хаб → main, попавший в архив
	add := func(name, path string, d fs.DirEntry) error {
		var src *os.File
		var info fs.FileInfo
		if d == nil || d.Type().IsRegular() {
			src, err = os.Open(path)
			if err != nil {
				return err
			}
			defer src.Close()
			if info, err = src.Stat(); err != nil {
				return err
			}
		} else if info, err = d.Info(); err != nil {
			return err
		}
		h, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		h.Name = name
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if src == nil || !info.Mode().IsRegular() {
			return nil
		}
		if repo, ok := strings.CutSuffix(filepath.ToSlash(path), "/refs/heads/main"); ok {
			var b strings.Builder
			_, err = io.CopyN(io.MultiWriter(tw, &b), src, info.Size())
			mains[repo] = strings.TrimSpace(b.String())
			return err
		}
		_, err = io.CopyN(tw, src, info.Size())
		return err
	}
	objects := func(rel string) bool { // hubs/<слаг>.git/objects[/…]
		p := strings.Split(rel, "/")
		return len(p) >= 3 && p[0] == "hubs" && strings.HasSuffix(p[1], ".git") && p[2] == "objects"
	}
	inPack := func(rel string) bool { return objects(rel) && strings.Contains(rel, "/objects/pack/") }
	walk := func(wantObjects bool) error {
		return filepath.WalkDir(dataDir, func(path string, d fs.DirEntry, err error) error {
			rel, _ := filepath.Rel(dataDir, path)
			rel = filepath.ToSlash(rel)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					again = again || inPack(rel)
					return nil
				}
				return err
			}
			if rel == "." {
				return nil
			}
			base := filepath.Base(path)
			if strings.HasPrefix(base, "aixchange.db") { // сама база, -journal, -wal — вместо них снимок
				return nil
			}
			if d.IsDir() && strings.HasPrefix(base, "incoming-") && objects(rel) {
				return fs.SkipDir
			}
			if objects(rel) != wantObjects {
				if d.IsDir() && objects(rel) {
					return fs.SkipDir // первый проход: объекты потом
				}
				return nil // второй проход: каталоги выше objects уже в архиве
			}
			if err := add("data/"+rel, path, d); err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					again = again || inPack(rel)
					return nil
				}
				return err
			}
			return nil
		})
	}
	if err := walk(false); err != nil {
		return false, err
	}
	backupAfterRefs()
	if err := walk(true); err != nil {
		return false, err
	}
	for repo, tip := range mains {
		again = again || rewritten(repo, plumbing.NewHash(tip))
	}
	if _, err := os.Stat(snap); err == nil {
		if err := add("data/aixchange.db", snap, nil); err != nil {
			return false, err
		}
	}
	if err := tw.Close(); err != nil {
		return false, err
	}
	if err := gz.Close(); err != nil {
		return false, err
	}
	return again, f.Close()
}

// backupAfterRefs — между ссылками и объектами; тесты подставляют сюда работу живого сервера.
var backupAfterRefs = func() {}

// rewritten — история хаба переписана после того, как в архив попал его main tip. Хаб, который не открывается
// (удалён во время копирования, повреждён), бэкап остальных не задерживает.
func rewritten(path string, tip plumbing.Hash) bool {
	repo, err := hub.OpenRepo(path)
	if err != nil {
		return false
	}
	cur, err := hub.Tip(repo)
	if err != nil || cur.IsZero() {
		return false
	}
	ok, err := hub.IsAncestor(repo, tip, cur)
	return err == nil && !ok
}
