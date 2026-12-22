package hub

import (
	"os"
	"path/filepath"
	"testing"
)

// Запись писем берёт размер хаба, посчитанный не раньше минуты назад; push и вложения (RepoSize) — точный,
// repack сбрасывает посчитанное.
func TestLetterRepoSizeCached(t *testing.T) {
	s := newHubSvc(t)
	grow := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(s.RepoPath("work"), name), make([]byte, 1<<20), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	before := s.letterRepoSize("work", nil)
	if before <= 0 {
		t.Fatalf("размер пустого хаба: %d", before)
	}
	grow("big1")
	if got := s.letterRepoSize("work", nil); got != before {
		t.Fatalf("размер пересчитан раньше срока: %d, был %d", got, before)
	}
	if got := s.RepoSize("work"); got < before+1<<20 {
		t.Fatalf("точный размер не видит новый файл: %d", got)
	}
	if got := s.letterRepoSize("work", nil); got < before+1<<20 {
		t.Fatalf("точный подсчёт не обновил запомненный: %d", got)
	}
	grow("big2")
	if err := s.RepackHub("work"); err != nil {
		t.Fatal(err)
	}
	if got := s.letterRepoSize("work", nil); got < before+2<<20 {
		t.Fatalf("после repack размер не пересчитан: %d", got)
	}
}
