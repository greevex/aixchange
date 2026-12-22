package hub

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// quotaHub — хаб work, владельцу которого тариф разрешает mb МБ на хаб.
func quotaHub(t *testing.T, mb int) (*Service, Identity) {
	t.Helper()
	s := newHubSvc(t)
	plan, _, err := s.HubPlan(context.Background(), "work")
	if err != nil || plan == nil {
		t.Fatal(plan, err)
	}
	p := *plan
	p.RepoMB = mb
	if err := s.Store.UpsertPlan(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	return s, Identity{Handle: "alice", Kind: "device", Role: "owner"}
}

func sendNote(t *testing.T, s *Service, id Identity, slug string) (string, error) {
	t.Helper()
	repo, err := s.Open("work")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Lock("work")()
	res, err := s.Send(context.Background(), "work", repo, id, SendRequest{To: "alice", Kind: "note", Slug: slug, Title: slug, Body: "текст"})
	if err != nil {
		return "", err
	}
	return res.File, nil
}

// Большой push отклонён по квоте, его карантин стёрт: письма хаба принимаются сразу, а не через минуту.
func TestRefusedPushKeepsLettersFlowing(t *testing.T) {
	s, id := quotaHub(t, 4)
	in, err := s.NewIncoming("work")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(in.dir, "objects", "pack", "big.pack"), make([]byte, 6<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := s.RepoSize("work"); got < 6<<20 {
		t.Fatalf("push обязан видеть свой pack: %d", got)
	}
	if err := in.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := sendNote(t, s, id, "after-push"); err != nil {
		t.Fatalf("письмо после отклонённого push: %v", err)
	}
}

// Вложения через API и сайт (Attach) идут тем же путём, что письма, но бывают большими: квота для них точная.
func TestAttachChecksExactQuota(t *testing.T) {
	s, id := quotaHub(t, 4)
	file, err := sendNote(t, s, id, "with-files")
	if err != nil {
		t.Fatal(err)
	}
	taken := 0
	for i := 0; i < 8; i++ {
		data := make([]byte, 1<<20) // случайные байты: zlib их не сожмёт
		_, _ = rand.Read(data)
		repo, err := s.Open("work")
		if err != nil {
			t.Fatal(err)
		}
		unlock := s.Lock("work")
		_, err = s.Attach(context.Background(), "work", repo, id, file, fmt.Sprintf("f%d.bin", i), bytes.Clone(data))
		unlock()
		if err != nil {
			if ruleOf(err) != "R11" {
				t.Fatal(err)
			}
			break
		}
		taken++
	}
	if taken > 5 {
		t.Errorf("при квоте 4 МБ принято вложений по 1 МБ: %d", taken)
	}
}
