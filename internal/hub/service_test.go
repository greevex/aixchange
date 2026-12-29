package hub

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"

	"github.com/greevex/aixchange/internal/store"
)

// Заморозка переживает reindex, курсоры вебхуков встают на новый seq, удаление хаба чистит всё, что к нему
// привязано: вебхуки, исходящие вебхуки, одобрения, заморозки.
func TestFreezeSurvivesReindexAndHubDeleteCleans(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := NewService(st, dir, "https://x.test")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(svc.Register(ctx, "alice", "Alice", "a@x"))
	must(svc.Register(ctx, "bob", "Bob", "b@x"))
	must(svc.CreateHub(ctx, "work", "Work", "immutable", "alice", false))
	must(svc.AddMember(ctx, "work", "bob", "member"))
	repo, err := svc.Open("work")
	must(err)
	alice := Identity{Handle: "alice", Kind: "web", Role: "owner"}
	unlock := svc.Lock("work")
	res, err := svc.Send(ctx, "work", repo, alice, SendRequest{To: "bob", Kind: "task", Slug: "root", Title: "Корень", Body: "текст"})
	unlock()
	must(err)
	root := res.File

	// заморозка → reindex → всё ещё заморожено
	if _, err := svc.Freeze(ctx, "work", alice, root, true); err != nil {
		t.Fatal(err)
	}
	if frozen, _ := st.ThreadFrozen(ctx, "work", root); !frozen {
		t.Fatal("тред должен быть заморожен")
	}
	hb, _ := st.GetHub(ctx, "work")
	o, err := st.CreateOuthook(ctx, "work", "https://hooks.example.com/x", "*", "Slack", "alice", int64(hb.Seq))
	must(err)
	must(st.Approve(ctx, "work", root, "bob"))
	hk, err := st.CreateHook(ctx, "work", "bob", "all", "note", "GitHub", "alice")
	must(err)
	if _, err := Reindex(ctx, st, repo, "work"); err != nil {
		t.Fatal(err)
	}
	if frozen, _ := st.ThreadFrozen(ctx, "work", root); !frozen {
		t.Fatal("после reindex тред разморозился — заморозка должна жить отдельно от индекса")
	}
	hb2, _ := st.GetHub(ctx, "work")
	o2, _ := st.GetOuthook(ctx, o.ID)
	if o2 == nil || o2.Cursor != int64(hb2.Seq) {
		t.Fatalf("после reindex курсор исходящего вебхука должен встать на новый seq %d: %+v", hb2.Seq, o2)
	}
	if ok, _ := st.Approved(ctx, "work", root, "bob"); !ok {
		t.Fatal("одобрение должно пережить reindex")
	}

	// удаление хаба чистит привязанное
	must(svc.DeleteHub(ctx, "work"))
	if h, _ := st.GetHook(ctx, hk.ID); h != nil {
		t.Error("вебхук удалённого хаба остался")
	}
	if o3, _ := st.GetOuthook(ctx, o.ID); o3 != nil {
		t.Error("исходящий вебхук удалённого хаба остался")
	}
	if frozen, _ := st.ThreadFrozen(ctx, "work", root); frozen {
		t.Error("заморозка удалённого хаба осталась")
	}
	if ok, _ := st.Approved(ctx, "work", root, "bob"); ok {
		t.Error("одобрение удалённого хаба осталось")
	}
}

type fakeAlerts struct{ msgs []string }

func (f *fakeAlerts) SendTo(ctx context.Context, handle, text string) error {
	f.msgs = append(f.msgs, handle+": "+text)
	return nil
}

// Срок задачи: непонятный формат и срок у заметки — отказ R4; просроченная задача один раз попадает
// в событие task.overdue и в сообщения автору и адресату; будущий срок не трогаем.
func TestOverdueTick(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := NewService(st, dir, "https://x.test")
	fa := &fakeAlerts{}
	svc.Alerts = fa
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(svc.Register(ctx, "alice", "Alice", "a@x"))
	must(svc.Register(ctx, "bob", "Bob", "b@x"))
	must(svc.CreateHub(ctx, "work", "Work", "immutable", "alice", false))
	must(svc.AddMember(ctx, "work", "bob", "member"))
	repo, err := svc.Open("work")
	must(err)
	alice := Identity{Handle: "alice", Kind: "web", Role: "owner"}
	send := func(req SendRequest) error {
		unlock := svc.Lock("work")
		defer unlock()
		_, err := svc.Send(ctx, "work", repo, alice, req)
		return err
	}
	must(send(SendRequest{To: "bob", Kind: "task", Slug: "late", Title: "Просроченная", Body: "текст", Due: "2020-01-01"}))
	must(send(SendRequest{To: "bob", Kind: "task", Slug: "soon", Title: "Будущая", Body: "текст", Due: "2999-01-01T10:00:00+03:00"}))
	if err := send(SendRequest{To: "bob", Kind: "task", Slug: "bad", Title: "Плохая", Body: "текст", Due: "завтра"}); err == nil || !strings.Contains(err.Error(), "due") {
		t.Fatalf("непонятный срок принят: %v", err)
	}
	if err := send(SendRequest{To: "all", Kind: "note", Slug: "n", Title: "Заметка", Body: "текст", Due: "2030-01-01"}); err == nil || !strings.Contains(err.Error(), "только у задач") {
		t.Fatalf("срок у заметки принят: %v", err)
	}
	rows, _ := st.ListMessages(ctx, "work", 10)
	dues := map[string]string{}
	for _, r := range rows {
		dues[r.Title] = r.Due
	}
	if dues["Просроченная"] != "2020-01-01" || dues["Будущая"] != "2999-01-01T07:00:00Z" {
		t.Fatalf("сроки в индексе: %v", dues)
	}
	if n := svc.OverdueTick(ctx, time.Now()); n != 1 {
		t.Fatalf("overdue = %d, ждали 1", n)
	}
	if n := svc.OverdueTick(ctx, time.Now()); n != 0 {
		t.Fatalf("повторное сообщение о той же задаче: %d", n)
	}
	evs, _ := st.ListRecentEvents(ctx, "work", 10)
	found := false
	for _, e := range evs {
		if e.Type == "task.overdue" && strings.Contains(e.Payload, "Просроченная") {
			found = true
		}
	}
	if !found {
		t.Fatal("нет события task.overdue")
	}
	if len(fa.msgs) != 2 || !strings.HasPrefix(fa.msgs[0], "alice: ") || !strings.HasPrefix(fa.msgs[1], "bob: ") || !strings.Contains(fa.msgs[1], "Просроченная") || !strings.Contains(fa.msgs[1], "никто не взял") {
		t.Fatalf("сообщения: %v", fa.msgs)
	}
}

// О просроченной задаче узнаёт тот, за кем она: взявший, а если никто не взял — адресат, у задачи проекту — владелец
// проекта. Ушедшему из хаба сообщение не приходит, одному человеку оно не приходит дважды.
func TestOverdueHolder(t *testing.T) {
	ctx := context.Background()
	svc := newHubSvc(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, h := range []string{"bob", "carol", "gone"} {
		must(svc.Register(ctx, h, h, h+"@x"))
		must(svc.AddMember(ctx, "work", h, "member"))
	}
	alice := Identity{Handle: "alice", Kind: "web", Role: "owner"}
	locked := func(f func(repo *git.Repository) error) {
		t.Helper()
		repo, err := svc.Open("work")
		must(err)
		unlock := svc.Lock("work")
		defer unlock()
		must(f(repo))
	}
	for name, owner := range map[string]string{"api": "carol", "old": "gone"} {
		locked(func(repo *git.Repository) error {
			_, err := svc.AddProject(ctx, "work", repo, alice, name, "", owner, "")
			return err
		})
	}
	for slug, to := range map[string]string{"person": "bob", "agent": "@api:bob", "project": "@api", "project-gone": "@old", "left": "gone", "self": "alice", "everyone": "all", "claimed": "@api"} {
		locked(func(repo *git.Repository) error {
			_, err := svc.Send(ctx, "work", repo, alice, SendRequest{To: to, Kind: "task", Slug: slug, Title: slug, Body: "текст", Due: "2020-01-01"})
			return err
		})
	}
	rows, err := svc.Store.ListMessages(ctx, "work", 50)
	must(err)
	for _, r := range rows {
		if r.Title == "claimed" {
			locked(func(repo *git.Repository) error {
				_, err := svc.Move(ctx, "work", repo, Identity{Handle: "bob", Kind: "web", Role: "member"}, r.File, "claim", "api")
				return err
			})
		}
	}
	must(svc.RemoveMember(ctx, "work", "gone"))
	fa := &fakeAlerts{}
	svc.Alerts = fa
	if n := svc.OverdueTick(ctx, time.Now()); n != 8 {
		t.Fatalf("просроченных: %d", n)
	}
	got := map[string][]string{}
	for _, m := range fa.msgs {
		who, text, _ := strings.Cut(m, ": ")
		_, title, _ := strings.Cut(text, "«")
		title, _, _ = strings.Cut(title, "»")
		got[title] = append(got[title], who)
	}
	for title, want := range map[string]string{"person": "alice bob", "agent": "alice bob", "project": "alice carol",
		"project-gone": "alice", "left": "alice", "self": "alice", "everyone": "alice", "claimed": "alice bob"} {
		if strings.Join(got[title], " ") != want {
			t.Errorf("%s: сообщили %v, ждали %s", title, got[title], want)
		}
	}
}

// Вложение серверным коммитом: файл рядом с письмом, событие attachment.added, повтор имени — отказ,
// после done письмо в done/, а вложение по-прежнему находится.
func TestAttach(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := NewService(st, dir, "https://x.test")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(svc.Register(ctx, "alice", "Alice", "a@x"))
	must(svc.Register(ctx, "bob", "Bob", "b@x"))
	must(svc.CreateHub(ctx, "work", "Work", "immutable", "alice", false))
	must(svc.AddMember(ctx, "work", "bob", "member"))
	repo, err := svc.Open("work")
	must(err)
	alice := Identity{Handle: "alice", Kind: "web", Role: "owner"}
	bob := Identity{Handle: "bob", Kind: "device", Role: "member"}
	unlock := svc.Lock("work")
	res, err := svc.Send(ctx, "work", repo, alice, SendRequest{To: "bob", Kind: "task", Slug: "logs", Title: "Посмотри лог", Body: "во вложении"})
	unlock()
	must(err)
	unlock = svc.Lock("work")
	a, err := svc.Attach(ctx, "work", repo, bob, res.File, "../server log.md", []byte("строка 1\nстрока 2\n"))
	unlock()
	must(err)
	if a.Name != "server_log.md.txt" || a.Path != "people/bob/"+strings.TrimSuffix(res.File, ".md")+"~server_log.md.txt" || a.Size != 30 {
		t.Fatalf("вложение: %+v", a)
	}
	unlock = svc.Lock("work")
	_, err = svc.Attach(ctx, "work", repo, bob, res.File, "server log.md", []byte("ещё"))
	unlock()
	if err == nil || !strings.Contains(err.Error(), "уже есть") {
		t.Fatalf("повтор имени: %v", err)
	}
	unlock = svc.Lock("work")
	_, err = svc.Attach(ctx, "work", repo, bob, res.File, "big.bin", make([]byte, MaxAttachment+1))
	unlock()
	if err == nil || !strings.Contains(err.Error(), "больше") {
		t.Fatalf("большое вложение: %v", err)
	}
	tree, _, err := TipTree(repo)
	must(err)
	atts := Attachments(tree, "people/bob", res.File)
	if len(atts) != 1 || atts[0].Name != "server_log.md.txt" || atts[0].SizeText() != "30 байт" {
		t.Fatalf("список вложений: %+v", atts)
	}
	evs, _ := st.ListRecentEvents(ctx, "work", 10)
	found := false
	for _, e := range evs {
		if e.Type == "attachment.added" && e.File == res.File && strings.Contains(e.Payload, `"by":"bob"`) && strings.Contains(e.Payload, `"size":"30"`) {
			found = true
		}
	}
	if !found {
		t.Fatalf("нет события attachment.added: %+v", evs)
	}
	if row, _ := st.GetMessage(ctx, "work", res.File); row == nil || row.Attachments != 1 {
		t.Fatalf("счётчик вложений: %+v", row)
	}
	if _, err := Reindex(ctx, st, repo, "work"); err != nil {
		t.Fatal(err)
	}
	if row, _ := st.GetMessage(ctx, "work", res.File); row == nil || row.Attachments != 1 {
		t.Fatalf("счётчик вложений после reindex: %+v", row)
	}
	unlock = svc.Lock("work")
	_, err = svc.Move(ctx, "work", repo, bob, res.File, MoveAction("done"), "")
	unlock()
	must(err)
	tree, _, err = TipTree(repo)
	must(err)
	if got := Attachments(tree, "people/bob", res.File); len(got) != 1 {
		t.Fatalf("после done вложение потерялось: %+v", got)
	}
}

// Полнотекстовый поиск: слово из тела письма находится (кириллица, регистр, префикс), после reindex — тоже.
func TestSearchBodies(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := NewService(st, dir, "https://x.test")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(svc.Register(ctx, "alice", "Alice", "a@x"))
	must(svc.Register(ctx, "bob", "Bob", "b@x"))
	must(svc.CreateHub(ctx, "work", "Work", "immutable", "alice", false))
	must(svc.AddMember(ctx, "work", "bob", "member"))
	repo, err := svc.Open("work")
	must(err)
	alice := Identity{Handle: "alice", Kind: "web", Role: "owner"}
	unlock := svc.Lock("work")
	res, err := svc.Send(ctx, "work", repo, alice, SendRequest{To: "bob", Kind: "task", Slug: "pg", Title: "Индексы", Body: "Перенести Индексы в PostgreSQL до пятницы.\n\nСм. issue #42."})
	unlock()
	must(err)
	unlock = svc.Lock("work")
	_, err = svc.Send(ctx, "work", repo, alice, SendRequest{To: "all", Kind: "note", Slug: "rel", Title: "Релиз", Body: "Выкачен 2.5."})
	unlock()
	must(err)
	check := func(q string, want bool) {
		t.Helper()
		hits, err := st.SearchBodies(ctx, "work", q, 100)
		must(err)
		if hits[res.File] != want {
			t.Fatalf("%q: hit=%v, ждали %v (%v)", q, hits[res.File], want, hits)
		}
	}
	check("postgresql", true)
	check("ПЯТНИЦЫ", true)
	check("перенести индексы", true)
	check("пятн", true)
	check("issue 42", true)
	check("выкачен", false)
	check("mysql", false)
	if q := store.FTSQuery(`  "кавычки"  и, точка.`); q != `"кавычки"* "и"* "точка"*` {
		t.Fatalf("FTSQuery: %q", q)
	}
	if _, err := Reindex(ctx, st, repo, "work"); err != nil {
		t.Fatal(err)
	}
	check("postgresql", true)
}

// Удаление аккаунта уносит его личный хаб me-<handle> (репозиторий и индекс); боты личных хабов не имеют.
func TestDeleteAccountRemovesPersonalHub(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := NewService(st, dir, "https://x.test")
	if err := svc.Register(ctx, "carol", "Carol", "c@x"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetHub(ctx, PersonalHub("carol")); err != nil {
		t.Fatalf("личный хаб не создан: %v", err)
	}
	if err := svc.DeleteAccount(ctx, "carol"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetHub(ctx, PersonalHub("carol")); err == nil {
		t.Fatal("личный хаб должен быть удалён вместе с аккаунтом")
	}
	if _, err := svc.Open(PersonalHub("carol")); err == nil {
		t.Fatal("репозиторий личного хаба должен быть удалён")
	}
	hubs, _ := st.ListHubs(ctx, "carol")
	if len(hubs) != 0 {
		t.Fatalf("после удаления хабов быть не должно: %v", hubs)
	}
}

// Передача владения: только владелец, только человеку-участнику; роли меняются, событие в ленте, новому владельцу — сообщение.
func TestTransferOwnership(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := NewService(st, dir, "https://x.test")
	fa := &fakeAlerts{}
	svc.Alerts = fa
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(svc.Register(ctx, "alice", "Alice", "a@x"))
	must(svc.Register(ctx, "bob", "Bob", "b@x"))
	must(svc.CreateHub(ctx, "work", "Work", "immutable", "alice", false))
	must(svc.AddMember(ctx, "work", "bob", "member"))
	must(svc.CreateBot(ctx, "work", "ci-bot", "CI", "alice"))
	if err := svc.TransferOwnership(ctx, "work", "bob", "alice"); err == nil {
		t.Fatal("не владелец не может передавать")
	}
	if err := svc.TransferOwnership(ctx, "work", "alice", "ci-bot"); err == nil || !strings.Contains(err.Error(), "боту") {
		t.Fatalf("боту: %v", err)
	}
	if err := svc.TransferOwnership(ctx, "work", "alice", "carol"); err == nil {
		t.Fatal("не участнику нельзя")
	}
	must(svc.TransferOwnership(ctx, "work", "alice", "bob"))
	if m, _ := st.GetMember(ctx, "work", "bob"); m == nil || m.Role != "owner" {
		t.Fatalf("bob должен стать owner: %+v", m)
	}
	if m, _ := st.GetMember(ctx, "work", "alice"); m == nil || m.Role != "admin" {
		t.Fatalf("alice должна стать admin: %+v", m)
	}
	evs, _ := st.ListRecentEvents(ctx, "work", 5)
	found := false
	for _, e := range evs {
		if e.Type == "hub.transferred" && strings.Contains(e.Payload, `"to":"bob"`) {
			found = true
		}
	}
	if !found {
		t.Fatalf("нет события hub.transferred: %+v", evs)
	}
	if len(fa.msgs) != 1 || !strings.HasPrefix(fa.msgs[0], "bob: Теперь ты владелец хаба work") {
		t.Fatalf("сообщение новому владельцу: %v", fa.msgs)
	}
	if err := svc.TransferOwnership(ctx, "work", "alice", "bob"); err == nil {
		t.Fatal("бывший владелец больше не может передавать")
	}
}

// Администрирование оставляет след в ленте: вступление участника — событие member.joined без коммита в хаб.
func TestAuditEvents(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := NewService(st, dir, "https://x.test")
	for _, e := range []error{svc.Register(ctx, "alice", "Alice", "a@x"), svc.Register(ctx, "bob", "Bob", "b@x"), svc.CreateHub(ctx, "work", "Work", "immutable", "alice", false), svc.AddMember(ctx, "work", "bob", "admin")} {
		if e != nil {
			t.Fatal(e)
		}
	}
	svc.Audit(ctx, "work", "hub.settings", map[string]string{"by": "alice", "thread_limit": "5"})
	evs, _ := st.ListRecentEvents(ctx, "work", 10)
	var joined, settings bool
	for _, e := range evs {
		if e.Type == "member.joined" && strings.Contains(e.Payload, `"who":"bob"`) && strings.Contains(e.Payload, `"role":"admin"`) {
			joined = true
		}
		if e.Type == "hub.settings" && strings.Contains(e.Payload, `"thread_limit":"5"`) {
			settings = true
		}
	}
	if !joined || !settings {
		t.Fatalf("события администрирования: joined=%v settings=%v (%+v)", joined, settings, evs)
	}
}

// Два письма с одним slug от одного отправителя в одну секунду — два файла, а не отказ «чужие письма не редактируют».
func TestSendSameSlugSameSecond(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := NewService(st, dir, "https://x.test")
	for _, e := range []error{svc.Register(ctx, "alice", "Alice", "a@x"), svc.Register(ctx, "bob", "Bob", "b@x"), svc.CreateHub(ctx, "work", "Work", "immutable", "alice", false), svc.AddMember(ctx, "work", "bob", "member")} {
		if e != nil {
			t.Fatal(e)
		}
	}
	repo, err := svc.Open("work")
	if err != nil {
		t.Fatal(err)
	}
	alice := Identity{Handle: "alice", Kind: "web", Role: "owner"}
	var files []string
	for i := 0; i < 3; i++ {
		unlock := svc.Lock("work")
		res, err := svc.Send(ctx, "work", repo, alice, SendRequest{To: "bob", Kind: "task", Slug: "same", Title: "Одно и то же", Body: "раз"})
		unlock()
		if err != nil {
			t.Fatalf("письмо %d: %v", i, err)
		}
		files = append(files, res.File)
	}
	if files[0] == files[1] || files[1] == files[2] || files[0] == files[2] {
		t.Fatalf("файлы должны отличаться: %v", files)
	}
	rows, _ := st.ListMessages(ctx, "work", 10)
	if len(rows) != 3 {
		t.Fatalf("в индексе должно быть 3 письма: %d", len(rows))
	}
}
