package hub

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/greevex/aixchange/internal/store"
)

const leaked = "пароль-Гвоздика-7781"

// leakyHub — хаб с письмом, которое удалят: часть истории упакована, само письмо и следующее — loose.
func leakyHub(t *testing.T) (s *Service, file string) {
	t.Helper()
	s = newHubSvc(t)
	mustNote(t, s, "before")
	if err := s.RepackHub("work"); err != nil {
		t.Fatal(err)
	}
	file = sendBody(t, s, leaked)
	mustNote(t, s, "after")
	return s, file
}

func sendBody(t *testing.T, s *Service, body string) string {
	t.Helper()
	repo, err := s.Open("work")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Lock("work")()
	res, err := s.Send(context.Background(), "work", repo, Identity{Handle: "alice", Kind: "device", Role: "owner"},
		SendRequest{To: "alice", Kind: "note", Slug: "leak", Title: "x", Body: body})
	if err != nil {
		t.Fatal(err)
	}
	return res.File
}

func erase(t *testing.T, s *Service, file, reason string) {
	t.Helper()
	if _, err := s.EraseLetter(context.Background(), "work", file, "alice", reason); err != nil {
		t.Fatal(err)
	}
}

// repackTemps — временные каталоги нового pack.
func repackTemps(s *Service) []string {
	dirs, _ := filepath.Glob(filepath.Join(s.RepoPath("work"), "objects", repackPrefix+"*"))
	return dirs
}

// erasedAgain: после сорванной чистки история цела, хаб принимает письма, а повторное удаление стирает всё.
func erasedAgain(t *testing.T, s *Service, file string) {
	t.Helper()
	wholeHistory(t, s)
	mustNote(t, s, "next")
	erase(t, s, file, "ещё раз")
	noTrace(t, s, leaked)
	wholeHistory(t, s)
	if packs, loose := packsAndLoose(t, s); packs != 1 || loose != 0 {
		t.Errorf("после повтора pack %d, loose %d", packs, loose)
	}
}

// Новый pack при удалении письма не записался (кончилось место): прежние объекты на месте, история цела, повтор
// стирает письмо.
func TestErasePackFailure(t *testing.T) {
	s, file := leakyHub(t)
	onRepack(t, "writing", func() {
		for _, d := range repackTemps(s) {
			if err := os.RemoveAll(d); err != nil {
				t.Fatal(err)
			}
		}
	})
	_, was := packsAndLoose(t, s)
	erase(t, s, file, "проверка")
	if packs, loose := packsAndLoose(t, s); packs != 1 || loose < was {
		t.Errorf("pack не записан, а прежние объекты удалены: pack %d, loose %d (было %d)", packs, loose, was)
	}
	if left := repackTemps(s); len(left) > 0 {
		t.Errorf("остались каталоги упаковки: %v", left)
	}
	erasedAgain(t, s, file)
}

// То же посреди ночной упаковки, пока она дочищает loose-копии: копии остались, и размер для квоты их не считает.
func TestErasePackFailureDuringRepack(t *testing.T) {
	s, file := leakyHub(t)
	big := bigFiles(t, s, 10)
	before := s.RepoSize("work")
	erasing, failed := false, false
	defer func() { repackHook = func(string) {} }()
	repackHook = func(point string) {
		switch {
		case point == "writing" && erasing:
			for _, d := range repackTemps(s) {
				failed = os.RemoveAll(d) == nil
			}
		case point == "installed":
			erasing = true
			erase(t, s, file, "проверка")
			if erasing = false; !failed {
				t.Error("запись pack не сорвана")
			}
			if got, least := s.RepoSize("work"), int64(len(big)*64<<10); got < least || got > before+before/10 {
				t.Errorf("размер хаба после сорванной чистки: %d, до упаковки был %d, одних файлов в нём %d", got, before, least)
			}
		}
	}
	if err := s.RepackHub("work"); err != nil {
		t.Fatal(err)
	}
	erasedAgain(t, s, file)
}

// Процесс убит, пока удаление письма писало новый pack: на диске осталась вся история и недописанный каталог, повтор
// стирает и письмо, и каталог.
func TestEraseKilled(t *testing.T) {
	const env = "AIXCHANGE_TEST_ERASE_KILLED"
	if v := os.Getenv(env); v != "" { // дочерний процесс
		dir, file, _ := strings.Cut(v, "|")
		st, err := store.Open(filepath.Join(dir, "aixchange.db"))
		if err != nil {
			t.Fatal(err)
		}
		repackHook = func(string) {
			p, _ := os.FindProcess(os.Getpid())
			_ = p.Kill()
			select {}
		}
		erase(t, NewService(st, dir, ""), file, "проверка")
		return
	}
	s, file := leakyHub(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestEraseKilled$")
	cmd.Env = append(os.Environ(), env+"="+s.DataDir+"|"+file)
	if out, err := cmd.CombinedOutput(); err == nil || cmd.ProcessState.Exited() && len(out) > 0 {
		t.Fatalf("процесс не убит посреди записи pack: %v\n%s", err, out)
	}
	if left := repackTemps(s); len(left) != 1 {
		t.Fatalf("убит не во время записи pack, временные каталоги: %v", left)
	}
	erasedAgain(t, s, file)
}

// Ночная упаковка началась, пока удаление письма пишет свой pack: его каталог — не остаток убитого процесса.
func TestEraseWhileRepackStarts(t *testing.T) {
	s, file := leakyHub(t)
	done := make(chan error, 1)
	onRepack(t, "writing", func() {
		go func() { done <- s.RepackHub("work") }()
		time.Sleep(100 * time.Millisecond) // упаковка дошла до замка хаба, который держит удаление
	})
	erase(t, s, file, "проверка")
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("упаковка не закончилась")
	}
	noTrace(t, s, leaked)
	wholeHistory(t, s)
}

// Удаление большого письма освобождает место сразу: и точный размер, и запомненный для писем.
func TestEraseFreesQuota(t *testing.T) {
	s := newHubSvc(t)
	random := make([]byte, 100<<10)
	_, _ = rand.Read(random)
	file := sendBody(t, s, hex.EncodeToString(random))
	tmp := filepath.Join(s.RepoPath("work"), "objects", "pack", "tmp_obj_1") // не дописал убитый процесс
	if err := os.WriteFile(tmp, make([]byte, 64<<10), 0o444); err != nil {
		t.Fatal(err)
	}
	before := s.RepoSize("work")
	erase(t, s, file, "проверка")
	letters := s.letterRepoSize("work", nil)
	if got := s.RepoSize("work"); got != letters || got > before-150<<10 {
		t.Errorf("размер после удаления письма: %d, для писем %d, до удаления %d", got, letters, before)
	}
}
