package hub

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/greevex/aixchange/internal/store"
)

// Пересборка индекса не теряет события без коммита (member.joined, task.approved…): они встают после событий из git
// с прежними временем, файлом и данными; события из git получают время коммита, слоты — время паспорта; курсор
// агента встаёт на новый seq. Повторная пересборка даёт ту же ленту.
func TestReindexKeepsServiceEvents(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := NewService(st, dir, "https://x.test")
	for _, e := range []error{svc.Register(ctx, "alice", "Alice", "a@x"), svc.Register(ctx, "bob", "Bob", "b@x"),
		svc.CreateHub(ctx, "work", "Work", "immutable", "alice", false), svc.AddMember(ctx, "work", "bob", "member")} {
		if e != nil {
			t.Fatal(e)
		}
	}
	repo, err := svc.Open("work")
	if err != nil {
		t.Fatal(err)
	}
	alice := Identity{Handle: "alice", Kind: "device", Role: "owner"}
	unlock := svc.Lock("work")
	if _, err := svc.AddProject(ctx, "work", repo, alice, "api", "", "", ""); err != nil {
		t.Fatal(err)
	}
	res, err := svc.Send(ctx, "work", repo, alice, SendRequest{To: "bob", Kind: "task", Slug: "t", Title: "Задача", Body: "сделай"})
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Approve(ctx, "work", Identity{Handle: "bob", Kind: "web", Role: "member"}, res.File); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSlotCursor(ctx, "d_x", "work", "api", 10_000); err != nil { // курсор выше любого будущего seq
		t.Fatal(err)
	}
	service := func() []store.Event {
		evs, err := st.ListEvents(ctx, "work", 0, 1000)
		if err != nil {
			t.Fatal(err)
		}
		var out []store.Event
		for _, e := range evs {
			if e.CommitSHA == "" {
				out = append(out, e)
			}
		}
		return out
	}
	before := service()
	types := map[string]bool{}
	for _, e := range before {
		types[e.Type] = true
	}
	if !types["member.joined"] || !types["task.approved"] {
		t.Fatalf("до пересборки нет служебных событий: %+v", before)
	}
	time.Sleep(1100 * time.Millisecond) // время пересборки должно отличаться от времени событий

	for round := 1; round <= 2; round++ {
		if _, err := Reindex(ctx, st, repo, "work"); err != nil {
			t.Fatal(err)
		}
		evs, _ := st.ListEvents(ctx, "work", 0, 1000)
		after := service()
		if len(after) != len(before) {
			t.Fatalf("раунд %d: служебных событий было %d, стало %d: %+v", round, len(before), len(after), after)
		}
		for i := range before {
			b, a := before[i], after[i]
			if a.Type != b.Type || a.File != b.File || a.Payload != b.Payload || a.CreatedAt != b.CreatedAt {
				t.Fatalf("раунд %d: событие изменилось:\nбыло  %+v\nстало %+v", round, b, a)
			}
		}
		var lastGit int64
		for _, e := range evs {
			if e.CommitSHA == "" {
				continue
			}
			lastGit = e.Seq
			c, err := repo.CommitObject(plumbing.NewHash(e.CommitSHA))
			if err != nil {
				t.Fatal(err)
			}
			if want := c.Committer.When.UTC().Format(time.RFC3339); e.CreatedAt != want {
				t.Fatalf("раунд %d: %s: время %s, ждали время коммита %s", round, e.Type, e.CreatedAt, want)
			}
		}
		if after[0].Seq <= lastGit {
			t.Fatalf("раунд %d: служебные события должны идти после событий из git (%d <= %d)", round, after[0].Seq, lastGit)
		}
		seq, _ := st.HubSeq(ctx, "work")
		if seq != evs[len(evs)-1].Seq || seq != int64(len(evs)) {
			t.Fatalf("раунд %d: seq хаба %d, событий %d, последнее %d", round, seq, len(evs), evs[len(evs)-1].Seq)
		}
		if cur, _ := st.SlotCursor(ctx, "d_x", "work", "api"); cur != seq {
			t.Fatalf("раунд %d: курсор агента %d, ждали новый seq %d", round, cur, seq)
		}
	}
	// слот — со времени паспорта (коммита), а не пересборки: секрет проекта, положенный до пересборки, ему доступен
	var passport string
	evs, _ := st.ListEvents(ctx, "work", 0, 1000)
	for _, e := range evs {
		if e.Type == "slot.added" && strings.Contains(e.File, "/alice/") {
			passport = e.CreatedAt
		}
	}
	if passport == "" {
		t.Fatal("нет события slot.added")
	}
	if ok, _ := st.HadSlot(ctx, "work", "api", "alice", passport); !ok {
		t.Fatal("после пересборки слот получил время пересборки, а не время паспорта")
	}
}

// Отметка индекса не в истории main (база из архива не того же момента, что git) — индекс
// пересобирается, а не накатывает всю историю повторно поверх старых записей.
func TestIndexToForeignMarkRebuilds(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := NewService(st, dir, "https://x.test")
	for _, e := range []error{svc.Register(ctx, "alice", "Alice", "a@x"), svc.Register(ctx, "bob", "Bob", "b@x"),
		svc.CreateHub(ctx, "work", "Work", "immutable", "alice", false), svc.AddMember(ctx, "work", "bob", "member")} {
		if e != nil {
			t.Fatal(e)
		}
	}
	repo, err := svc.Open("work")
	if err != nil {
		t.Fatal(err)
	}
	alice := Identity{Handle: "alice", Kind: "device", Role: "owner"}
	for _, s := range []string{"a", "b", "c"} {
		unlock := svc.Lock("work")
		_, err := svc.Send(ctx, "work", repo, alice, SendRequest{To: "bob", Kind: "note", Slug: s, Title: "Письмо " + s, Body: "текст"})
		unlock()
		if err != nil {
			t.Fatal(err)
		}
	}
	evs, _ := st.ListEvents(ctx, "work", 0, 1000)
	tip, _ := Tip(repo)
	if err := st.Batch(ctx, func(tx *store.Tx) error {
		return tx.SetIndexedCommit("work", "1111111111111111111111111111111111111111")
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.IndexTo(ctx, repo, "work", tip); err != nil {
		t.Fatal(err)
	}
	after, _ := st.ListEvents(ctx, "work", 0, 1000)
	if len(after) != len(evs) {
		t.Fatalf("событий было %d, после догона с чужой отметкой %d", len(evs), len(after))
	}
	if h, _ := st.GetHub(ctx, "work"); h.IndexedCommit != tip.String() {
		t.Fatalf("отметка индекса %s, ждали %s", h.IndexedCommit, tip)
	}
}
