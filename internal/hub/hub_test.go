package hub

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/memory"
)

func TestParsePath(t *testing.T) {
	cases := []struct {
		path       string
		ok         bool
		kind       DirKind
		label      string
		done       bool
		p, u, base string
	}{
		{"all/20260916-101200_alice-api_x.md", true, DirAll, "all", false, "", "", "20260916-101200_alice-api_x.md"},
		{"all/done/x.md", true, DirAll, "all", true, "", "", "x.md"},
		{"people/bob/x.md", true, DirPerson, "bob", false, "", "bob", "x.md"},
		{"projects/api/x.md", true, DirProject, "@api", false, "api", "", "x.md"},
		{"projects/api/bob/x.md", true, DirAgent, "@api:bob", false, "api", "bob", "x.md"},
		{"projects/api/bob/done/x.md", true, DirAgent, "@api:bob", true, "api", "bob", "x.md"},
		{"projects/api/done/x.md", true, DirProject, "@api", true, "api", "", "x.md"},
		{"README.md", false, DirNone, "", false, "", "", ""},
		{"contacts.md", false, DirNone, "", false, "", "", ""},
		{"projects/API/x.md", false, DirNone, "", false, "", "", ""},
		{"people/done/x.md", false, DirNone, "", false, "", "", ""},
		{"vault/bob/x.age", false, DirNone, "", false, "", "", ""},
	}
	for _, c := range cases {
		l, ok := ParsePath(c.path)
		if ok != c.ok {
			t.Errorf("%s: ok=%v, want %v", c.path, ok, c.ok)
			continue
		}
		if !ok {
			continue
		}
		if l.Kind != c.kind || l.Label() != c.label || l.Done != c.done || l.Project != c.p || l.User != c.u || l.Base != c.base {
			t.Errorf("%s: %+v label=%s", c.path, l, l.Label())
		}
	}
}

func TestCheckFileName(t *testing.T) {
	if err := CheckFileName("20260916-101200_alice-api_search-since.md", "alice/api"); err != nil {
		t.Error(err)
	}
	if err := CheckFileName("20260916-101200_alice_hi.md", "alice"); err != nil {
		t.Error(err)
	}
	if err := CheckFileName("20260916-101200_alice-api_x.md", "bob/api"); err == nil {
		t.Error("from mismatch must fail")
	}
	if err := CheckFileName("2026_alice_x.md", "alice"); err == nil {
		t.Error("bad stamp must fail")
	}
	if err := CheckFileName("20260916-101200_alice_x y.md", "alice"); err == nil {
		t.Error("bad slug must fail")
	}
}

func TestParseMessage(t *testing.T) {
	m, err := ParseMessage("---\nfrom: alice/api\nto: @api:bob\nkind: task\ndate: 2026-09-16T10:12:00Z\nre: prev.md   # ответ\n---\n# Заголовок\n\nТело\n")
	if err != nil {
		t.Fatal(err)
	}
	if m.From != "alice/api" || m.To != "@api:bob" || m.Kind != "task" || m.Re != "prev.md" || m.Title != "Заголовок" {
		t.Errorf("%+v", m)
	}
	if err := m.Check(); err != nil {
		t.Error(err)
	}
	if _, err := ParseMessage("# нет шапки\n"); err == nil {
		t.Error("missing frontmatter must fail")
	}
	bad, _ := ParseMessage("---\nfrom: alice\nto: bob\nkind: memo\ndate: 2026-09-16T10:12:00Z\n---\n")
	if err := bad.Check(); err == nil {
		t.Error("kind memo must fail")
	}
}

func TestContacts(t *testing.T) {
	rows := ParseContacts(ContactsHeader + "| alice | Alice |  | a@x |\n| bob | Борис Петров | боря | b@x |\n")
	if len(rows) != 2 || rows[1].Login != "bob" || rows[1].Aliases != "боря" || rows[1].Name != "Борис Петров" {
		t.Errorf("%+v", rows)
	}
	removed, added := lineDiff("a\nb\nc\n", "a\nc\nd\n")
	if strings.Join(removed, ",") != "b" || strings.Join(added, ",") != "d" {
		t.Errorf("removed=%v added=%v", removed, added)
	}
}

// --- валидатор на in-memory репозитории ------------------------------------------------------

type fixture struct {
	t    *testing.T
	repo *git.Repository
	tip  plumbing.Hash
}

func newFixture(t *testing.T) *fixture {
	repo, err := git.Init(memory.NewStorage(), nil)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, repo: repo}
	f.tip = f.commit(plumbing.ZeroHash, map[string][]byte{
		"README.md":              []byte("---\ncontract: 6\nhistory: immutable\n---\n# Хаб\n"),
		"contacts.md":            []byte(ContactsHeader + ContactLine("alice", "Alice", "", "a@x") + "\n" + ContactLine("bob", "Bob", "", "b@x") + "\n"),
		"all/.gitkeep":           {},
		"projects/.gitkeep":      {},
		"people/alice/.gitkeep":  {},
		"people/bob/.gitkeep":    {},
		"projects/api/README.md": []byte("# api\n\nРепозиторий: git@x:api.git\nВладелец: alice\n"),
	})
	return f
}

func (f *fixture) commit(parent plumbing.Hash, changes map[string][]byte) plumbing.Hash {
	sig := object.Signature{Name: "t", Email: "t@t", When: time.Now()}
	h, err := BuildCommit(f.repo, parent, changes, sig, sig, "test") // без перестановки main: фикстура ветвится
	if err != nil {
		f.t.Fatal(err)
	}
	return h
}

// move переносит файл: читает содержимое из дерева parent и пишет по новому пути.
func (f *fixture) move(parent plumbing.Hash, from, to string) plumbing.Hash {
	tree, err := TreeOf(f.repo, parent)
	if err != nil {
		f.t.Fatal(err)
	}
	content, ok, err := FileContent(tree, from)
	if err != nil || !ok {
		f.t.Fatalf("нет файла %s: %v", from, err)
	}
	return f.commit(parent, map[string][]byte{from: nil, to: []byte(content)})
}

func msg(from, to, kind, title string) []byte {
	return []byte(Render([][2]string{{"from", from}, {"to", to}, {"kind", kind}, {"date", "2026-09-16T10:12:00Z"}}, "# "+title+"\n"))
}

func (f *fixture) validate(new plumbing.Hash, id Identity) error {
	_, err := Validate(context.Background(), f.repo, f.tip, new, id, DefaultPolicy())
	return err
}

func ruleOf(err error) string {
	var re *RuleError
	if errors.As(err, &re) {
		return re.Rule
	}
	return ""
}

var (
	alice = Identity{Handle: "alice", Kind: "device", Role: "owner"}
	bob   = Identity{Handle: "bob", Kind: "device", Role: "member"}
	carol = Identity{Handle: "carol", Kind: "device", Role: "member"}
)

func TestValidateMessages(t *testing.T) {
	f := newFixture(t)
	// bob шлёт задачу агенту alice на api
	good := f.commit(f.tip, map[string][]byte{"projects/api/alice/20260916-101200_bob-api_x.md": msg("bob/api", "@api:alice", "task", "x")})
	if err := f.validate(good, bob); err != nil {
		t.Errorf("ok push rejected: %v", err)
	}
	// тот же файл от alice — подделка from
	if err := f.validate(good, alice); ruleOf(err) != "R6" {
		t.Errorf("forged from: want R6, got %v", err)
	}
	// адрес не совпадает с каталогом
	bad := f.commit(f.tip, map[string][]byte{"projects/api/alice/20260916-101200_bob-api_x.md": msg("bob/api", "@api:bob", "task", "x")})
	if err := f.validate(bad, bob); ruleOf(err) != "R5" {
		t.Errorf("addr/dir mismatch: want R5, got %v", err)
	}
	// адресат не в книге контактов
	bad = f.commit(f.tip, map[string][]byte{"people/carol/20260916-101200_bob_x.md": msg("bob", "carol", "task", "x")})
	if err := f.validate(bad, bob); ruleOf(err) != "R5" {
		t.Errorf("unknown recipient: want R5, got %v", err)
	}
	// проекта нет
	bad = f.commit(f.tip, map[string][]byte{"projects/web/20260916-101200_bob_x.md": msg("bob", "@web", "task", "x")})
	if err := f.validate(bad, bob); ruleOf(err) != "R5" && ruleOf(err) != "R6" {
		t.Errorf("unknown project: want R5/R6, got %v", err)
	}
	// не UTF-8 (cp1251) — отказ R4
	bad = f.commit(f.tip, map[string][]byte{"all/20260916-101200_bob_enc.md": append([]byte("---\nfrom: bob\nto: all\nkind: task\ndate: 2026-09-16T10:12:00Z\n---\n# "), 0xcf, 0xf0, 0xe8, 0xe2, 0xe5, 0xf2, '\n')})
	if err := f.validate(bad, bob); ruleOf(err) != "R4" {
		t.Errorf("non-utf8: want R4, got %v", err)
	}
	// заметка без ref принимается без предупреждений (xchg снял его в 0.8.0)
	note := f.commit(f.tip, map[string][]byte{"all/20260916-101200_bob_n.md": msg("bob", "all", "note", "n")})
	res, err := Validate(context.Background(), f.repo, f.tip, note, bob, DefaultPolicy())
	if err != nil || len(res.Warnings) != 0 {
		t.Errorf("note without ref: err=%v warnings=%v", err, res)
	}
	// xchg ≥ 0.8 пишет сообщения как kind: message, старые письма бывают без kind — это заметки
	for i, kind := range []string{"kind: message\n", ""} {
		name := fmt.Sprintf("all/20260916-10120%d_bob_k%d.md", i+1, i)
		c := f.commit(f.tip, map[string][]byte{name: []byte("---\nfrom: bob\nto: all\n" + kind + "date: 2026-09-16T10:12:00Z\n---\n# сообщение\n")})
		if err := f.validate(c, bob); err != nil {
			t.Errorf("kind %q: %v", kind, err)
		}
	}
	// неизвестный kind — отказ R4
	bad = f.commit(f.tip, map[string][]byte{"all/20260916-101205_bob_kx.md": []byte("---\nfrom: bob\nto: all\nkind: memo\ndate: 2026-09-16T10:12:00Z\n---\n# x\n")})
	if err := f.validate(bad, bob); ruleOf(err) != "R4" {
		t.Errorf("kind memo: want R4, got %v", err)
	}
	// шапка, которую сервер и xchg прочли бы по-разному: два from, отступ у поля, пробел после ---
	for name, content := range map[string]string{
		"all/20260916-101206_bob_d1.md": "---\nfrom: carol\nfrom: bob\nto: all\nkind: task\ndate: 2026-09-16T10:12:00Z\n---\n# x\n",
		"all/20260916-101207_bob_d2.md": "---\n from: bob\nto: all\nkind: task\ndate: 2026-09-16T10:12:00Z\n---\n# x\n",
		"all/20260916-101208_bob_d3.md": "--- \nfrom: bob\nto: all\nkind: task\ndate: 2026-09-16T10:12:00Z\n---\n# x\n",
	} {
		c := f.commit(f.tip, map[string][]byte{name: []byte(content)})
		if err := f.validate(c, bob); ruleOf(err) != "R4" && ruleOf(err) != "R6" {
			t.Errorf("%s: want R4/R6, got %v", name, err)
		}
	}
	// два письма с одним именем в одном push и имя, которое уже есть в хабе, — отказ R4
	dup := f.commit(f.tip, map[string][]byte{
		"all/20260916-101209_bob_same.md":          msg("bob", "all", "task", "a"),
		"people/alice/20260916-101209_bob_same.md": msg("bob", "alice", "task", "b"),
	})
	if err := f.validate(dup, bob); ruleOf(err) != "R4" || !strings.Contains(err.Error(), "уже есть") {
		t.Errorf("одно имя дважды в push: want R4, got %v", err)
	}
	polL := DefaultPolicy()
	polL.Letters = fakeLetters{"20260916-101209_bob_same.md": true}
	one := f.commit(f.tip, map[string][]byte{"all/20260916-101209_bob_same.md": msg("bob", "all", "task", "a")})
	if _, err := Validate(context.Background(), f.repo, f.tip, one, bob, polL); ruleOf(err) != "R4" {
		t.Errorf("имя уже есть в хабе: want R4, got %v", err)
	}
	// секрет: warn принимает, block отклоняет
	secret := f.commit(f.tip, map[string][]byte{"all/20260916-101200_bob_s.md": []byte(Render([][2]string{{"from", "bob"}, {"to", "all"}, {"kind", "task"}, {"date", "2026-09-16T10:12:00Z"}}, "# k\nghp_abcdefghijklmnopqrstuvwxyz0123456789\n"))})
	if _, err := Validate(context.Background(), f.repo, f.tip, secret, bob, DefaultPolicy()); err != nil {
		t.Errorf("secret under warn: %v", err)
	}
	pol := DefaultPolicy()
	pol.SecretsPolicy = "block"
	if _, err := Validate(context.Background(), f.repo, f.tip, secret, bob, pol); ruleOf(err) != "R12" {
		t.Errorf("secret under block: want R12, got %v", err)
	}
	// удаление и правка чужого письма
	del := f.commit(good, map[string][]byte{"projects/api/alice/20260916-101200_bob-api_x.md": nil})
	if _, err := Validate(context.Background(), f.repo, good, del, alice, DefaultPolicy()); ruleOf(err) != "R3" {
		t.Errorf("delete: want R3, got %v", err)
	}
	edit := f.commit(good, map[string][]byte{"projects/api/alice/20260916-101200_bob-api_x.md": msg("bob/api", "@api:alice", "task", "edited")})
	if _, err := Validate(context.Background(), f.repo, good, edit, alice, DefaultPolicy()); ruleOf(err) != "R3" {
		t.Errorf("edit: want R3, got %v", err)
	}
}

type fakeThreads struct {
	n      int
	frozen bool
}

func (f fakeThreads) ThreadInfo(re string) (string, int, bool, bool) {
	return "20260916-101200_alice_root.md", f.n, f.frozen, true
}

type fakeApprovals map[string]bool

func (f fakeApprovals) NeedsApproval(file string) bool { return f[file] }

func TestValidateApproval(t *testing.T) {
	f := newFixture(t)
	// задача alice в очередь api; bob (агент) берёт её себе
	queued := f.commit(f.tip, map[string][]byte{"projects/api/20260916-101200_alice_q.md": msg("alice", "@api", "task", "q")})
	claim := f.commit(queued, map[string][]byte{"projects/api/20260916-101200_alice_q.md": nil, "projects/api/bob/20260916-101200_alice_q.md": msg("alice", "@api", "task", "q")})
	pol := DefaultPolicy()
	pol.Approvals = fakeApprovals{"20260916-101200_alice_q.md": true}
	if _, err := Validate(context.Background(), f.repo, queued, claim, bob, pol); ruleOf(err) != "R7" || !strings.Contains(err.Error(), "ждёт одобрения bob") {
		t.Errorf("агент без одобрения: want R7, got %v", err)
	}
	human := Identity{Handle: "bob", Kind: "web", Role: "member"}
	if _, err := Validate(context.Background(), f.repo, queued, claim, human, pol); err != nil {
		t.Errorf("человек в вебе берёт без одобрения: %v", err)
	}
	pol.Approvals = fakeApprovals{}
	if _, err := Validate(context.Background(), f.repo, queued, claim, bob, pol); err != nil {
		t.Errorf("одобренная задача: %v", err)
	}
	// прямая задача агенту bob: done без одобрения — отказ, после — ок
	direct := f.commit(f.tip, map[string][]byte{"projects/api/bob/20260916-101200_alice_d.md": msg("alice", "@api:bob", "task", "d")})
	done := f.commit(direct, map[string][]byte{"projects/api/bob/20260916-101200_alice_d.md": nil, "projects/api/bob/done/20260916-101200_alice_d.md": msg("alice", "@api:bob", "task", "d")})
	pol.Approvals = fakeApprovals{"20260916-101200_alice_d.md": true}
	if _, err := Validate(context.Background(), f.repo, direct, done, bob, pol); ruleOf(err) != "R8" {
		t.Errorf("done без одобрения: want R8, got %v", err)
	}
	pol.Approvals = fakeApprovals{}
	if _, err := Validate(context.Background(), f.repo, direct, done, bob, pol); err != nil {
		t.Errorf("done после одобрения: %v", err)
	}
}

func TestValidateDailyBudget(t *testing.T) {
	f := newFixture(t)
	one := f.commit(f.tip, map[string][]byte{"people/alice/20260916-101300_bob_b1.md": msg("bob", "alice", "task", "1")})
	two := f.commit(f.tip, map[string][]byte{"people/alice/20260916-101300_bob_b1.md": msg("bob", "alice", "task", "1"), "people/alice/20260916-101301_bob_b2.md": msg("bob", "alice", "task", "2")})
	pol := DefaultPolicy()
	pol.DailyBudget, pol.SentToday = 2, 1
	if _, err := Validate(context.Background(), f.repo, f.tip, one, bob, pol); err != nil {
		t.Errorf("в бюджете: %v", err)
	}
	if _, err := Validate(context.Background(), f.repo, f.tip, two, bob, pol); ruleOf(err) != "R11" || !strings.Contains(err.Error(), "дневной бюджет") {
		t.Errorf("сверх бюджета: want R11, got %v", err)
	}
	var re *RuleError
	if errors.As(err2(f, two, bob, pol), &re); re == nil || re.Alert != "budget" {
		t.Errorf("отказ по бюджету должен нести Alert=budget: %+v", re)
	}
	human := Identity{Handle: "bob", Kind: "web", Role: "member"}
	if _, err := Validate(context.Background(), f.repo, f.tip, two, human, pol); err != nil {
		t.Errorf("человек бюджетом не ограничен: %v", err)
	}
	pol.DailyBudget = 0
	pol.SentToday = 1000
	if _, err := Validate(context.Background(), f.repo, f.tip, two, bob, pol); err != nil {
		t.Errorf("бюджет 0 — без лимита: %v", err)
	}
}

type fakeLetters map[string]bool

func (l fakeLetters) LetterExists(file string) bool { return l[file] }

func err2(f *fixture, new plumbing.Hash, id Identity, pol Policy) error {
	_, err := Validate(context.Background(), f.repo, f.tip, new, id, pol)
	return err
}

func TestValidateThreadLimit(t *testing.T) {
	f := newFixture(t)
	reply := f.commit(f.tip, map[string][]byte{"people/alice/20260916-101300_bob_re.md": []byte("---\nfrom: bob\nto: alice\nkind: task\ndate: 2026-09-16T10:13:00Z\nre: 20260916-101200_alice_root.md\n---\n# ответ\n")})
	pol := DefaultPolicy()
	pol.ThreadLimit = 3
	pol.Threads = fakeThreads{n: 2}
	if _, err := Validate(context.Background(), f.repo, f.tip, reply, bob, pol); err != nil {
		t.Errorf("тред короче лимита: %v", err)
	}
	pol.Threads = fakeThreads{n: 3}
	if _, err := Validate(context.Background(), f.repo, f.tip, reply, bob, pol); ruleOf(err) != "R10" || !strings.Contains(err.Error(), "лимит хаба 3") {
		t.Errorf("лимит треда: want R10, got %v", err)
	}
	adminReply := f.commit(f.tip, map[string][]byte{"people/bob/20260916-101300_alice_re.md": []byte("---\nfrom: alice\nto: bob\nkind: task\ndate: 2026-09-16T10:13:00Z\nre: 20260916-101200_alice_root.md\n---\n# ответ владельца\n")})
	aliceHuman := Identity{Handle: "alice", Kind: "web", Role: "owner"}
	if _, err := Validate(context.Background(), f.repo, f.tip, adminReply, aliceHuman, pol); err != nil {
		t.Errorf("человек-админ отвечает и после лимита: %v", err)
	}
	// агент владельца — тоже агент: лимит треда держит и его
	if _, err := Validate(context.Background(), f.repo, f.tip, adminReply, alice, pol); ruleOf(err) != "R10" {
		t.Errorf("агент админа после лимита: want R10, got %v", err)
	}
	// пачка ответов одним push не обходит лимит: в треде 2 письма, лимит 3, в push — два ответа
	pol.Threads = fakeThreads{n: 2}
	batch := f.commit(f.tip, map[string][]byte{
		"people/alice/20260916-101301_bob_re1.md": []byte("---\nfrom: bob\nto: alice\nkind: task\ndate: 2026-09-16T10:13:01Z\nre: 20260916-101200_alice_root.md\n---\n# раз\n"),
		"people/alice/20260916-101302_bob_re2.md": []byte("---\nfrom: bob\nto: alice\nkind: task\ndate: 2026-09-16T10:13:02Z\nre: 20260916-101200_alice_root.md\n---\n# два\n"),
	})
	if _, err := Validate(context.Background(), f.repo, f.tip, batch, bob, pol); ruleOf(err) != "R10" {
		t.Errorf("пачка ответов одним push: want R10, got %v", err)
	}
	pol.Threads = fakeThreads{n: 1, frozen: true}
	if _, err := Validate(context.Background(), f.repo, f.tip, adminReply, alice, pol); ruleOf(err) != "R10" || !strings.Contains(err.Error(), "заморожен") {
		t.Errorf("заморозка держит и админа: want R10, got %v", err)
	}
	pol.ThreadLimit = 0
	pol.Threads = fakeThreads{n: 100}
	if _, err := Validate(context.Background(), f.repo, f.tip, reply, bob, pol); err != nil {
		t.Errorf("без лимита: %v", err)
	}
	root := f.commit(f.tip, map[string][]byte{"people/alice/20260916-101300_bob_new.md": msg("bob", "alice", "task", "новое")})
	pol.ThreadLimit, pol.Threads = 1, fakeThreads{n: 5}
	if _, err := Validate(context.Background(), f.repo, f.tip, root, bob, pol); err != nil {
		t.Errorf("письмо без re лимита не касается: %v", err)
	}
}

func TestValidateClaimDone(t *testing.T) {
	f := newFixture(t)
	queue := "projects/api/20260916-101200_alice-api_q.md"
	f.tip = f.commit(f.tip, map[string][]byte{queue: msg("alice/api", "@api", "task", "q"), "projects/api/bob/README.md": []byte("# bob на api\n")})
	// bob берёт задачу себе
	claim := f.move(f.tip, queue, "projects/api/bob/20260916-101200_alice-api_q.md")
	if err := f.validate(claim, bob); err != nil {
		t.Errorf("claim: %v", err)
	}
	// carol пытается положить её bob'у
	if err := f.validate(claim, carol); ruleOf(err) != "R3" && ruleOf(err) != "R7" {
		t.Errorf("claim into other's dir: want R3/R7, got %v", err)
	}
	// claim в чужой проект
	wrong := f.move(f.tip, queue, "projects/web/bob/20260916-101200_alice-api_q.md")
	if err := f.validate(wrong, bob); err == nil {
		t.Error("claim into другой проект must fail")
	}
	// done: взявший — ок, посторонний — нет, автор — ок
	done := f.move(claim, "projects/api/bob/20260916-101200_alice-api_q.md", "projects/api/bob/done/20260916-101200_alice-api_q.md")
	if _, err := Validate(context.Background(), f.repo, claim, done, bob, DefaultPolicy()); err != nil {
		t.Errorf("done by claimer: %v", err)
	}
	if _, err := Validate(context.Background(), f.repo, claim, done, carol, DefaultPolicy()); ruleOf(err) != "R8" {
		t.Errorf("done by stranger: want R8, got %v", err)
	}
	if _, err := Validate(context.Background(), f.repo, claim, done, alice, DefaultPolicy()); err != nil {
		t.Errorf("done by author: %v", err)
	}
	// прямо в done/ класть нельзя
	direct := f.commit(f.tip, map[string][]byte{"all/done/20260916-101200_bob_d.md": msg("bob", "all", "task", "d")})
	if err := f.validate(direct, bob); ruleOf(err) != "R3" {
		t.Errorf("insert into done: want R3, got %v", err)
	}
	// заметку не берут
	n := "all/20260916-101200_bob_n.md"
	withNote := f.commit(f.tip, map[string][]byte{n: msg("bob", "all", "note", "n")})
	claimNote := f.move(withNote, n, "projects/api/bob/20260916-101200_bob_n.md")
	if _, err := Validate(context.Background(), f.repo, withNote, claimNote, bob, DefaultPolicy()); ruleOf(err) != "R7" {
		t.Errorf("claim note: want R7, got %v", err)
	}
}

func TestValidateCardsAndContacts(t *testing.T) {
	f := newFixture(t)
	// свой паспорт и своя строка контактов — ок
	ok := f.commit(f.tip, map[string][]byte{
		"projects/api/bob/README.md": []byte("# bob на api\n"),
		"contacts.md":                []byte(ContactsHeader + ContactLine("alice", "Alice", "", "a@x") + "\n" + ContactLine("bob", "Борис", "боря", "b@x") + "\n"),
	})
	if err := f.validate(ok, bob); err != nil {
		t.Errorf("own passport/contact: %v", err)
	}
	// чужая строка
	bad := f.commit(f.tip, map[string][]byte{
		"contacts.md": []byte(ContactsHeader + ContactLine("alice", "Evil", "", "a@x") + "\n" + ContactLine("bob", "Bob", "", "b@x") + "\n"),
	})
	if err := f.validate(bad, bob); ruleOf(err) != "R9" {
		t.Errorf("foreign contact row: want R9, got %v", err)
	}
	if err := f.validate(bad, alice); err != nil {
		t.Errorf("owner edits own row: %v", err)
	}
	// чужой паспорт
	bad = f.commit(f.tip, map[string][]byte{"projects/api/alice/README.md": []byte("# alice\n")})
	if err := f.validate(bad, bob); ruleOf(err) != "R9" {
		t.Errorf("foreign passport: want R9, got %v", err)
	}
	// новая карточка проекта — любой участник
	card := f.commit(f.tip, map[string][]byte{"projects/web/README.md": []byte("# web\n\nВладелец: bob\n")})
	if err := f.validate(card, bob); err != nil {
		t.Errorf("new project card: %v", err)
	}
	// правка чужой карточки — нельзя, владельцем проекта — можно
	edit := f.commit(f.tip, map[string][]byte{"projects/api/README.md": []byte("# api\n\nРепозиторий: git@y:api.git\nВладелец: alice\n")})
	if err := f.validate(edit, bob); ruleOf(err) != "R9" {
		t.Errorf("edit foreign card: want R9, got %v", err)
	}
	if err := f.validate(edit, alice); err != nil {
		t.Errorf("edit own card: %v", err)
	}
	// контракт
	broken := f.commit(f.tip, map[string][]byte{"README.md": []byte("---\ncontract: 7\n---\n")})
	if err := f.validate(broken, alice); ruleOf(err) != "R2" {
		t.Errorf("contract change: want R2, got %v", err)
	}
}

func TestValidateHistory(t *testing.T) {
	f := newFixture(t)
	// non-fast-forward: два коммита от одного родителя
	a := f.commit(f.tip, map[string][]byte{"all/20260916-101200_bob_a.md": msg("bob", "all", "task", "a")})
	b := f.commit(f.tip, map[string][]byte{"all/20260916-101200_bob_b.md": msg("bob", "all", "task", "b")})
	if _, err := Validate(context.Background(), f.repo, a, b, bob, DefaultPolicy()); ruleOf(err) != "R1" {
		t.Errorf("non-ff: want R1, got %v", err)
	}
	// импорт: пустой хаб, владелец — ок, участник — нет
	res, err := Validate(context.Background(), f.repo, plumbing.ZeroHash, a, alice, DefaultPolicy())
	if err != nil || !res.Import || len(res.Commits) != 2 {
		t.Errorf("import by owner: err=%v res=%+v", err, res)
	}
	if _, err := Validate(context.Background(), f.repo, plumbing.ZeroHash, a, bob, DefaultPolicy()); ruleOf(err) != "R1" {
		t.Errorf("import by member: want R1, got %v", err)
	}
	// удаление ветки
	if _, err := Validate(context.Background(), f.repo, a, plumbing.ZeroHash, alice, DefaultPolicy()); ruleOf(err) != "R1" {
		t.Errorf("delete branch: want R1, got %v", err)
	}
}

// R14: вложение — файл <письмо без .md>~<имя> рядом с письмом: любой участник, имя из [A-Za-z0-9._-],
// письмо должно существовать (можно в том же коммите), размер до MaxAttachment.
func TestValidateAttachment(t *testing.T) {
	f := newFixture(t)
	letter := "people/bob/20260916-101200_alice_root.md"
	content := []byte("---\nfrom: alice\nto: bob\nkind: task\ndate: 2026-09-16T10:12:00Z\n---\n# корень\n")
	both := f.commit(f.tip, map[string][]byte{letter: content, "people/bob/20260916-101200_alice_root~log.txt": []byte("лог")})
	if _, err := Validate(context.Background(), f.repo, f.tip, both, alice, DefaultPolicy()); err != nil {
		t.Errorf("письмо с вложением в одном коммите: %v", err)
	}
	withLetter := f.commit(f.tip, map[string][]byte{letter: content})
	byBob := f.commit(withLetter, map[string][]byte{"people/bob/20260916-101200_alice_root~diff.patch": []byte("--- a\n+++ b\n")})
	if _, err := Validate(context.Background(), f.repo, withLetter, byBob, bob, DefaultPolicy()); err != nil {
		t.Errorf("вложение от другого участника: %v", err)
	}
	orphan := f.commit(f.tip, map[string][]byte{"people/bob/20260916-101200_alice_root~log.txt": []byte("лог")})
	if _, err := Validate(context.Background(), f.repo, f.tip, orphan, alice, DefaultPolicy()); ruleOf(err) != "R14" || !strings.Contains(err.Error(), "рядом нет письма") {
		t.Errorf("вложение без письма: want R14, got %v", err)
	}
	badName := f.commit(withLetter, map[string][]byte{"people/bob/20260916-101200_alice_root~плохое имя.txt": []byte("x")})
	if _, err := Validate(context.Background(), f.repo, withLetter, badName, alice, DefaultPolicy()); ruleOf(err) != "R14" {
		t.Errorf("кириллица и пробел в имени: want R14, got %v", err)
	}
	big := f.commit(withLetter, map[string][]byte{"people/bob/20260916-101200_alice_root~big.bin": make([]byte, MaxAttachment+1)})
	if _, err := Validate(context.Background(), f.repo, withLetter, big, alice, DefaultPolicy()); ruleOf(err) != "R14" || !strings.Contains(err.Error(), "лимит") {
		t.Errorf("большое вложение: want R14, got %v", err)
	}
	if name, err := SafeAttachmentName("../Отчёт за Q3.md"); err != nil || name != "Q3.md.txt" {
		t.Errorf("SafeAttachmentName: %q, %v", name, err)
	}
	if _, err := SafeAttachmentName("...///"); err == nil {
		t.Error("пустое имя должно быть ошибкой")
	}
}

// Срок: абсолютные и относительные формы приводятся к дате (UTC) или RFC3339; мусор — отказ.
func TestNormDue(t *testing.T) {
	now := time.Date(2026, 9, 17, 10, 30, 0, 0, time.UTC)
	cases := map[string]string{
		"2026-09-20": "2026-09-20", "2026-09-20T18:00:00+03:00": "2026-09-20T15:00:00Z",
		"today": "2026-09-17", "tomorrow": "2026-09-18", "TOMORROW": "2026-09-18",
		"+3d": "2026-09-20", "3d": "2026-09-20", "+2w": "2026-10-01", "+6h": "2026-09-17T16:30:00Z", "": "",
	}
	for in, want := range cases {
		got, ok := normDueAt(in, now)
		if !ok || got != want {
			t.Errorf("NormDue(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, bad := range []string{"завтра", "20.09.2026", "+3", "3 days", "+9999d"} {
		if _, ok := normDueAt(bad, now); ok {
			t.Errorf("NormDue(%q) должно быть отказом", bad)
		}
	}
}

// Ключи GitHub, GitLab и Google: каждое семейство узнаётся, похожие слова, пути и ссылки — нет. Значения собраны из
// частей, чтобы чужие сканеры не приняли тест за утечку.
func TestScanSecretsProviders(t *testing.T) {
	tail := strings.Repeat("aB3_", 6)
	for _, p := range []string{"glpat", "gloas", "gldt", "glrt", "glrtr", "glcbt", "gljsrt", "glptt", "glft", "glimt", "glagent", "glwt", "glsoat", "glffct", "glhcat"} {
		if got := ScanSecrets("токен: " + p + "-" + tail); got != "GitLab token" {
			t.Errorf("%s-…: %q", p, got)
		}
	}
	for body, want := range map[string]string{
		"export GH=" + "github" + "_pat_" + tail + "_" + tail:     "GitHub token",
		"ключ `" + "AI" + "za" + strings.Repeat("Sy9-x", 7) + "`": "Google API key",
		"--registration-token " + "GR" + "1348941" + tail:         "GitLab token",
		"токен выглядит как glpat-… или github_pat_…":             "",
		"glpat-короткий и glft-short":                             "",
		"см. docs/singlft-configuration-of-the-service.md":        "",
		"AIza — начало ключа Google":                              "",
	} {
		if got := ScanSecrets(body); got != want {
			t.Errorf("%q: %q, ждали %q", body, got, want)
		}
	}
}

// Свои секреты сервиса — токен устройства или бота и одноразовая ссылка входа — помечаются, как и чужие ключи.
func TestScanSecretsOwn(t *testing.T) {
	for body, want := range map[string]string{
		"токен: axd_abcdefghijklmnopqrstuvwxyz234567abcdefg":                              "aixchange token",
		"бот: axb_abcdefghijklmnopqrstuvwxyz234567abcdefg":                                "aixchange token",
		"зайди: https://aix.example.org/login/k/abcdefghijklmnopqrstuvwxyz234567":         "aixchange login link",
		"токен выглядит как axd_… и выдаётся на странице устройств":                       "",
		"страница входа — https://aix.example.org/login, восстановление — /login/recover": "",
		"код подключения ABCD-1234 и ссылка https://aix.example.org/pair/ABCD-1234":       "",
	} {
		if got := ScanSecrets(body); got != want {
			t.Errorf("%q: %q, ждали %q", body, got, want)
		}
	}
}
