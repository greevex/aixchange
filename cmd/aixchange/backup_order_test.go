package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/store"
)

// Живой сервер: ссылки хаба копируются раньше объектов (объект, на который указывает снятая ссылка, уже на диске),
// карантин push (objects/incoming-*) в архив не попадает.
func TestBackupRefsBeforeObjects(t *testing.T) {
	data := t.TempDir()
	repo := filepath.Join(data, "hubs", "work.git")
	for _, d := range []string{"refs/heads", "objects/pack", "objects/ab", "objects/incoming-123/pack"} {
		if err := os.MkdirAll(filepath.Join(repo, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		"HEAD":                             "ref: refs/heads/main\n",
		"refs/heads/main":                  "abcd\n",
		"objects/ab/cdef":                  "obj",
		"objects/pack/pack-1.pack":         "pack",
		"objects/incoming-123/pack/x.pack": "quarantine",
	}
	for p, b := range files {
		if err := os.WriteFile(filepath.Join(repo, p), []byte(b), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	path, err := runBackup(data, t.TempDir(), 0, time.Now())
	if err != nil {
		t.Fatal(err)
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
	var order []string
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		order = append(order, h.Name)
	}
	pos := func(name string) int {
		for i, n := range order {
			if n == name {
				return i
			}
		}
		t.Fatalf("в архиве нет %s: %v", name, order)
		return -1
	}
	ref, obj, pack := pos("data/hubs/work.git/refs/heads/main"), pos("data/hubs/work.git/objects/ab/cdef"), pos("data/hubs/work.git/objects/pack/pack-1.pack")
	if ref > obj || ref > pack {
		t.Errorf("ссылки должны идти раньше объектов: %v", order)
	}
	for _, n := range order {
		if strings.Contains(n, "incoming-") {
			t.Errorf("карантин push попал в архив: %s", n)
		}
	}
}

// Письмо удалили, пока бэкап шёл: прежние объекты стёрты, и снятый раньше main указывал бы в пустоту. Архив
// пишется заново — история в нём читается целиком, удалённого текста нет ни в git, ни в снимке базы.
func TestBackupDuringErase(t *testing.T) {
	ctx, data := context.Background(), t.TempDir()
	st, err := store.Open(filepath.Join(data, "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := hub.NewService(st, data, "https://x.test")
	for _, e := range []error{svc.Register(ctx, "alice", "Alice", "a@x"), svc.CreateHub(ctx, "work", "Work", "immutable", "alice", false)} {
		if e != nil {
			t.Fatal(e)
		}
	}
	send := func(slug, body string) string {
		t.Helper()
		repo, err := svc.Open("work")
		if err != nil {
			t.Fatal(err)
		}
		defer svc.Lock("work")()
		res, err := svc.Send(ctx, "work", repo, hub.Identity{Handle: "alice", Kind: "device", Role: "owner"},
			hub.SendRequest{To: "alice", Kind: "note", Slug: slug, Title: slug, Body: body})
		if err != nil {
			t.Fatal(err)
		}
		return res.File
	}
	file := send("leak", "тайный-текст")
	send("next", "обычное")
	runs := 0
	defer func(f func()) { backupAfterRefs = f }(backupAfterRefs)
	backupAfterRefs = func() {
		if runs++; runs == 1 {
			if _, err := svc.EraseLetter(ctx, "work", file, "alice", "проверка"); err != nil {
				t.Fatal(err)
			}
		}
	}
	path, err := runBackup(data, t.TempDir(), 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if runs != 2 {
		t.Errorf("архив писался раз: %d, ждали 2", runs)
	}
	out := t.TempDir()
	unpack(t, path, out)
	repo, err := hub.OpenRepo(filepath.Join(out, "data", "hubs", "work.git"))
	if err != nil {
		t.Fatal(err)
	}
	tip, err := hub.Tip(repo)
	if err != nil {
		t.Fatal(err)
	}
	commits, err := hub.CommitsBetween(repo, [20]byte{}, tip, 0)
	if err != nil {
		t.Fatalf("история из архива не читается: %v", err)
	}
	for _, c := range commits {
		files, err := c.Files()
		if err != nil {
			t.Fatal(err)
		}
		if err := files.ForEach(func(f *object.File) error {
			text, err := f.Contents()
			if err == nil && strings.Contains(text, "тайный-текст") {
				t.Errorf("удалённый текст в архиве: %s", f.Name)
			}
			return err
		}); err != nil {
			t.Fatalf("коммит %s из архива: %v", c.Hash, err)
		}
	}
	back, err := store.Open(filepath.Join(out, "data", "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer back.Close()
	if m, _ := back.SearchBodies(ctx, "work", "тайный", 0); len(m) != 0 {
		t.Errorf("удалённый текст находится в снимке базы: %v", m)
	}
	if h, _ := back.GetHub(ctx, "work"); h.IndexedCommit != tip.String() {
		t.Errorf("снимок базы на коммите %s, git в архиве на %s", h.IndexedCommit, tip)
	}
}

func unpack(t *testing.T, tgz, dir string) {
	t.Helper()
	f, err := os.Open(tgz)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, filepath.FromSlash(h.Name))
		if h.Typeflag == tar.TypeDir {
			err = os.MkdirAll(p, 0o700)
		} else if err = os.MkdirAll(filepath.Dir(p), 0o700); err == nil {
			var b []byte
			if b, err = io.ReadAll(tr); err == nil {
				err = os.WriteFile(p, b, 0o600)
			}
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// Упаковка идёт, пока пишется архив: хаб из архива цел, снятый main в нём читается со всей историей.
func TestBackupDuringRepack(t *testing.T) {
	ctx, data := context.Background(), t.TempDir()
	st, err := store.Open(filepath.Join(data, "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := hub.NewService(st, data, "https://x.test")
	for _, e := range []error{svc.Register(ctx, "alice", "Alice", "a@x"), svc.CreateHub(ctx, "work", "Work", "immutable", "alice", false)} {
		if e != nil {
			t.Fatal(e)
		}
	}
	send := func(slug string) error {
		repo, err := svc.Open("work")
		if err != nil {
			return err
		}
		defer svc.Lock("work")()
		_, err = svc.Send(ctx, "work", repo, hub.Identity{Handle: "alice", Kind: "device", Role: "owner"},
			hub.SendRequest{To: "alice", Kind: "note", Slug: slug, Title: slug, Body: "текст"})
		return err
	}
	check := func(path string) {
		t.Helper()
		out := t.TempDir()
		unpack(t, path, out)
		repo, err := hub.OpenRepo(filepath.Join(out, "data", "hubs", "work.git"))
		if err != nil {
			t.Fatal(err)
		}
		tip, err := hub.Tip(repo)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := hub.CheckObjects(repo, [20]byte{}, tip); err != nil {
			t.Fatalf("история из архива не цела: %v", err)
		}
	}
	defer func(f func()) { backupAfterRefs = f }(backupAfterRefs)

	// 1. весь проход — между ссылками и объектами
	for i := range 3 {
		if err := send(fmt.Sprintf("a%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	backupAfterRefs = func() {
		if err := errors.Join(send("during"), svc.RepackHub("work")); err != nil {
			t.Fatal(err)
		}
	}
	path, err := runBackup(data, t.TempDir(), 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	check(path)

	// 2. письма и упаковка всё время, пока архивы пишутся один за другим
	backupAfterRefs = func() {}
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			if err := errors.Join(send(fmt.Sprintf("b%d", i)), svc.RepackHub("work")); err != nil {
				done <- err
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	for range 8 {
		path, err := runBackup(data, t.TempDir(), 0, time.Now())
		if err != nil {
			t.Error(err)
			break
		}
		check(path)
	}
	close(stop)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
