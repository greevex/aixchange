package hub

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greevex/aixchange/internal/store"
)

func newOwnerSvc(t *testing.T) *Service {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "hubs"), 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dir, "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s, ctx := NewService(st, dir, "http://test.local"), context.Background()
	for _, h := range []string{"alice", "bob", "carol"} {
		if err := s.Register(ctx, h, h, h+"@example.test"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.CreateHub(ctx, "work", "Работа", "immutable", "alice", false); err != nil {
		t.Fatal(err)
	}
	if err := s.AddMember(ctx, "work", "bob", "member"); err != nil {
		t.Fatal(err)
	}
	return s
}

// Бот работает, пока жив и не отключён его владелец; после передачи — снова.
func TestBotFollowsOwner(t *testing.T) {
	s, ctx := newOwnerSvc(t), context.Background()
	if err := s.Store.CreateBot(ctx, "ci-bot", "CI", "alice"); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.CreateBot(ctx, "ops-bot", "Ops", "cli"); err != nil {
		t.Fatal(err)
	}
	tok, _ := s.Store.CreateToken(ctx, "ci-bot", "ci", "bot", "")
	ops, _ := s.Store.CreateToken(ctx, "ops-bot", "ops", "bot", "")
	live := func(tok string) bool { _, err := s.Store.LookupToken(ctx, tok); return err == nil }
	if !live(tok) || !live(ops) {
		t.Fatal("боты живых владельцев должны работать")
	}
	if err := s.Store.SetAccount(ctx, "alice", "free", -1, false, true); err != nil {
		t.Fatal(err)
	}
	if live(tok) || !s.Store.AccountDisabled(ctx, "ci-bot") {
		t.Fatal("бот отключённого владельца работает")
	}
	if _, ok := s.Store.TokenOwner(ctx, tok); ok {
		t.Fatal("лимит узнаёт токен бота отключённого владельца")
	}
	if !live(ops) {
		t.Fatal("бот из CLI ни от кого не зависит")
	}
	hubs, bots, err := s.Handover(ctx, "alice", "bob", "root")
	if err != nil || fmt.Sprint(hubs, bots) != "[work] [ci-bot]" {
		t.Fatalf("передача дел: %v %v %v", hubs, bots, err)
	}
	if !live(tok) {
		t.Fatal("переданный бот не работает")
	}
	if o, _ := s.Store.HubOwner(ctx, "work"); o != "bob" {
		t.Fatalf("владелец work: %s", o)
	}
	if m, _ := s.Store.GetMember(ctx, "work", "alice"); m == nil || m.Role != "admin" {
		t.Fatalf("прежний владелец: %+v", m)
	}
	if o, _ := s.Store.HubOwner(ctx, PersonalHub("alice")); o != "alice" {
		t.Fatalf("личный хаб передан: %s", o)
	}
}

// Аккаунт владельца общих хабов не удаляется; бесхозному хабу владельца назначает администратор — и в обход
// лимита участников, который без владельца считается по базовому набору.
func TestHubNeverLosesOwner(t *testing.T) {
	s, ctx := newOwnerSvc(t), context.Background()
	if err := s.DeleteAccount(ctx, "alice"); err == nil || !strings.Contains(err.Error(), "владеет хабами: work") {
		t.Fatalf("удаление владельца: %v", err)
	}
	if _, err := s.Store.GetHub(ctx, PersonalHub("alice")); err != nil {
		t.Fatal("отказ не должен трогать личный хаб")
	}
	if err := s.Store.DeleteAccount(ctx, "alice"); err != nil { // как делал сервис до 0.7
		t.Fatal(err)
	}
	if o, _ := s.Store.HubOwner(ctx, "work"); o != "" {
		t.Fatalf("ждали хаб без владельца: %s", o)
	}
	for i := 0; i < 5; i++ {
		h := fmt.Sprintf("m%d", i)
		if err := s.Store.CreateAccount(ctx, h, h, ""); err != nil {
			t.Fatal(err)
		}
		if err := s.Store.AddMember(ctx, "work", h, "member"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AssignOwner(ctx, "work", "carol", "root"); err != nil {
		t.Fatal(err)
	}
	if o, _ := s.Store.HubOwner(ctx, "work"); o != "carol" {
		t.Fatalf("владелец: %s", o)
	}
	if err := s.AssignOwner(ctx, PersonalHub("bob"), "carol", "root"); err == nil || !strings.Contains(err.Error(), "личный хаб") {
		t.Errorf("личный хаб передан: %v", err)
	}
	if err := s.Store.CreateBot(ctx, "x-bot", "", "bob"); err != nil {
		t.Fatal(err)
	}
	for to, want := range map[string]string{"x-bot": "бот", "nobody": "нет", "carol": "уже владелец"} {
		if err := s.AssignOwner(ctx, "work", to, "root"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("AssignOwner(%s): %v", to, err)
		}
	}
}
