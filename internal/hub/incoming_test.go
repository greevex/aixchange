package hub

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/greevex/aixchange/internal/store"
)

func newHubSvc(t *testing.T) *Service {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	svc := NewService(st, dir, "https://x.test")
	for _, err := range []error{
		svc.Register(ctx, "alice", "Alice", "a@x"),
		svc.CreateHub(ctx, "work", "Work", "immutable", "alice", false),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	return svc
}

func putBlob(t *testing.T, s interface {
	NewEncodedObject() plumbing.EncodedObject
	SetEncodedObject(plumbing.EncodedObject) (plumbing.Hash, error)
}, data string) plumbing.Hash {
	t.Helper()
	obj := s.NewEncodedObject()
	obj.SetType(plumbing.BlobObject)
	w, _ := obj.Writer()
	w.Write([]byte(data))
	w.Close()
	h, err := s.SetEncodedObject(obj)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// Карантин: объекты push видны через overlay, но не в хабе; перенос кладёт в хаб только названное;
// Close уносит остальное вместе с каталогом.
func TestIncomingQuarantine(t *testing.T) {
	svc := newHubSvc(t)
	in, err := svc.NewIncoming("work")
	if err != nil {
		t.Fatal(err)
	}
	keep := putBlob(t, in.repo.Storer, "keep")
	drop := putBlob(t, in.repo.Storer, "drop")
	if !strings.HasPrefix(filepath.Base(in.Dir()), incomingPrefix) || filepath.Dir(in.Dir()) != filepath.Join(svc.RepoPath("work"), "objects") {
		t.Fatalf("карантин не в objects/ хаба: %s", in.Dir())
	}
	main, _ := svc.Open("work")
	for _, h := range []plumbing.Hash{keep, drop} {
		if main.Storer.HasEncodedObject(h) == nil {
			t.Fatalf("объект карантина %s виден в хабе до переноса", h)
		}
		if in.Repo().Storer.HasEncodedObject(h) != nil {
			t.Fatalf("объект %s не виден через overlay", h)
		}
	}
	// объект хаба виден через overlay (основа thin-pack)
	tip, _ := Tip(main)
	if in.Repo().Storer.HasEncodedObject(tip) != nil {
		t.Fatal("объекты хаба не видны через overlay")
	}
	if err := in.refresh(); err != nil {
		t.Fatal(err)
	}
	if err := in.promote([]plumbing.Hash{keep, tip}); err != nil {
		t.Fatal(err)
	}
	if err := in.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(in.Dir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("карантин не удалён: %v", err)
	}
	main, _ = svc.Open("work")
	if main.Storer.HasEncodedObject(keep) != nil {
		t.Error("перенесённого объекта нет в хабе")
	}
	if main.Storer.HasEncodedObject(drop) == nil {
		t.Error("неперенесённый объект попал в хаб")
	}
}

// SetRef: чужое old — ErrMoved без записи; запись — через замок и rename (замка после не остаётся);
// свежий замок другого процесса — отказ, брошенный (старше минуты) — снимается.
func TestSetRef(t *testing.T) {
	svc := newHubSvc(t)
	repo, _ := svc.Open("work")
	tip, _ := Tip(repo)
	other := putBlob(t, repo.Storer, "x") // ссылке всё равно, на что указывать
	if err := SetMain(repo, other, tip); !errors.Is(err, ErrMoved) {
		t.Fatalf("чужое old: ждали ErrMoved, получили %v", err)
	}
	if cur, _ := Tip(repo); cur != tip {
		t.Fatal("ссылка переписана при ErrMoved")
	}
	lock := filepath.Join(svc.RepoPath("work"), refLock)
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SetMain(repo, tip, other); err == nil || !strings.Contains(err.Error(), "другой процесс") {
		t.Fatalf("свежий замок: ждали отказ, получили %v", err)
	}
	old := time.Now().Add(-2 * time.Minute)
	if err := os.Chtimes(lock, old, old); err != nil {
		t.Fatal(err)
	}
	if err := SetMain(repo, tip, other); err != nil {
		t.Fatalf("брошенный замок не снят: %v", err)
	}
	if _, err := os.Stat(lock); !errors.Is(err, os.ErrNotExist) {
		t.Error("замок остался после записи")
	}
	data, err := os.ReadFile(filepath.Join(svc.RepoPath("work"), "refs", "heads", "main"))
	if err != nil || string(data) != other.String()+"\n" {
		t.Fatalf("файл ссылки: %q %v", data, err)
	}
	reopened, _ := svc.Open("work")
	if cur, _ := Tip(reopened); cur != other {
		t.Fatal("ссылка не переставлена")
	}
}

// RepackHub: недостижимый loose-объект старше суток удаляется, свежий остаётся; брошенный карантин старше
// суток удаляется, свежий (идущий push) — нет; достижимое цело.
func TestRepackHubPrunes(t *testing.T) {
	svc := newHubSvc(t)
	repo, _ := svc.Open("work")
	tip, _ := Tip(repo)
	stale := putBlob(t, repo.Storer, "отклонённая запись")
	fresh := putBlob(t, repo.Storer, "запись идёт сейчас")
	objects := filepath.Join(svc.RepoPath("work"), "objects")
	past := time.Now().Add(-48 * time.Hour)
	hex := stale.String()
	if err := os.Chtimes(filepath.Join(objects, hex[:2], hex[2:]), past, past); err != nil {
		t.Fatal(err)
	}
	oldIn, err := svc.NewIncoming("work")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(oldIn.Dir(), past, past); err != nil {
		t.Fatal(err)
	}
	newIn, err := svc.NewIncoming("work")
	if err != nil {
		t.Fatal(err)
	}
	defer newIn.Close()
	if err := svc.RepackHub("work"); err != nil {
		t.Fatal(err)
	}
	repo, _ = svc.Open("work")
	if repo.Storer.HasEncodedObject(stale) == nil {
		t.Error("недостижимый объект старше суток не удалён")
	}
	if repo.Storer.HasEncodedObject(fresh) != nil {
		t.Error("свежий недостижимый объект удалён раньше срока")
	}
	if _, err := CheckObjects(repo, plumbing.ZeroHash, tip); err != nil {
		t.Errorf("после repack история не цела: %v", err)
	}
	if _, err := os.Stat(oldIn.Dir()); !errors.Is(err, os.ErrNotExist) {
		t.Error("брошенный карантин не удалён")
	}
	if _, err := os.Stat(newIn.Dir()); err != nil {
		t.Errorf("карантин идущего push удалён: %v", err)
	}
	if n, err := svc.Repack(context.Background()); err != nil || n != 2 { // work и личный хаб me-alice
		t.Errorf("Repack: %d %v", n, err)
	}
	// сбойный хаб не останавливает остальные: он в ошибке, остальные упакованы
	if err := os.RemoveAll(svc.RepoPath("me-alice")); err != nil {
		t.Fatal(err)
	}
	if n, err := svc.Repack(context.Background()); err == nil || !strings.Contains(err.Error(), "me-alice") || n != 1 {
		t.Errorf("Repack со сбойным хабом: %d %v", n, err)
	}
}
