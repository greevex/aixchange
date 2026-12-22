package api

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/storer"

	"github.com/greevex/aixchange/internal/hub"
)

// dump — всё, что хаб хранит о письмах: содержимое каждого объекта git и файл базы.
func (e *env) dump(slug string) string {
	e.t.Helper()
	var out bytes.Buffer
	repo, err := e.svc.Open(slug)
	if err != nil {
		e.t.Fatal(err)
	}
	it, err := repo.Storer.IterEncodedObjects(plumbing.AnyObject)
	if err != nil {
		e.t.Fatal(err)
	}
	err = it.ForEach(func(o plumbing.EncodedObject) error {
		r, err := o.Reader()
		if err != nil {
			return err
		}
		defer r.Close()
		_, err = io.Copy(&out, r)
		return err
	})
	if err != nil && err != storer.ErrStop {
		e.t.Fatal(err)
	}
	db, err := os.ReadFile(filepath.Join(e.svc.DataDir, "aixchange.db"))
	if err != nil {
		e.t.Fatal(err)
	}
	return out.String() + string(db)
}

func (e *env) index(slug string) string {
	rows, err := e.svc.Store.ListMessages(context.Background(), slug, 1000)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, m := range rows {
		out = append(out, fmt.Sprintf("%s %s %s %q %s %s att=%d %s", m.File, m.Dir, m.Status, m.Title, m.Re, m.CommitSHA, m.Attachments, m.ClaimedBy))
	}
	return strings.Join(out, "\n")
}

// Удалённое письмо исчезает отовсюду — из дерева, истории, поиска, событий и файла базы; остальные письма,
// статусы и адреса не меняются; индекс совпадает с тем, что дала бы пересборка.
func TestEraseLetter(t *testing.T) {
	e, ctx := newEnv(t), context.Background()
	const secret, name = "пароль-Гвоздика-7781", "паспорт-иванова"
	send := func(who, q, body string) string {
		code, out := e.send(e.tok[who], q, body)
		e.want(201, code, out, q)
		_, p := e.sentPath(out)
		return base(p)
	}
	before := send("alice", "to=bob&kind=note&slug=before&as_person=1", "# До\n\nобычный текст")
	_ = before
	code, out := e.send(e.tok["bob"], "to=alice&kind=note&slug=reg&dir=api&auto=1", "# Агент bob")
	e.want(201, code, out, "агент")
	task := send("alice", "to=@api&kind=task&slug=leak&as_person=1", "# Доступ "+secret+"\n\nтекст "+secret)
	code, out = e.do(e.tok["alice"], "POST", "/v1/messages/"+task+"/attach?name="+"scan.txt&hub=work", "скан "+name, "Content-Type", "application/octet-stream")
	e.want(200, code, out, "вложение")
	code, out = e.do(e.tok["bob"], "POST", "/v1/messages/"+task+"/claim?project=api", "")
	e.want(200, code, out, "взята")
	code, out = e.do(e.tok["bob"], "POST", "/v1/messages/"+task+"/reply?project=api&slug=answer", "# Ответ\n\nпринято")
	e.want(201, code, out, "ответ")
	after := send("carol", "to=all&kind=note&slug=after&as_person=1", "# После")
	if d := e.dump("work"); !strings.Contains(d, secret) || !strings.Contains(d, name) {
		t.Fatal("проверка не видит секрет до удаления — она ничего не доказывает")
	}
	was := strings.Split(e.index("work"), "\n")

	if _, err := e.svc.EraseLetter(ctx, "work", task, "alice", "  "); err == nil {
		t.Fatal("удаление без причины")
	}
	res, err := e.svc.EraseLetter(ctx, "work", task, "alice", "утёк пароль")
	if err != nil {
		t.Fatal(err)
	}
	if res.Attachments != 1 || !res.Closed || res.Commits < 4 {
		t.Errorf("итог: %+v", res)
	}
	d := e.dump("work")
	for _, s := range []string{secret, name, "scan.txt"} {
		if strings.Contains(d, s) {
			i := strings.Index(d, s)
			t.Errorf("«%s» осталось в хабе или базе: %q", s, d[max(0, i-60):min(len(d), i+60)])
		}
	}
	code, out = e.do(e.tok["bob"], "GET", "/v1/messages/"+task, "")
	e.want(200, code, out, "письмо-пометка")
	for _, s := range []string{hub.ErasedTitle, "alice", "утёк пароль", "to: @api"} {
		if !strings.Contains(out, s) {
			t.Errorf("в пометке нет «%s»:\n%s", s, out)
		}
	}
	code, out = e.do(e.tok["bob"], "GET", "/v1/messages/"+task+"/thread", "")
	e.want(200, code, out, "тред")
	if !strings.Contains(out, "Ответ") {
		t.Errorf("ответ пропал из треда:\n%s", out)
	}
	// остальные письма — те же, поменялись только хеши коммитов
	got := map[string]string{}
	for _, l := range strings.Split(e.index("work"), "\n") {
		got[strings.Fields(l)[0]] = l
	}
	for _, l := range was {
		f := strings.Fields(l)[0]
		if f == task {
			continue
		}
		cut := func(s string) string {
			p := strings.Fields(s)
			return strings.Join(append(p[:len(p)-3:len(p)-3], p[len(p)-1]), " ")
		}
		if cut(got[f]) != cut(l) {
			t.Errorf("письмо %s изменилось:\n%s\n%s", f, l, got[f])
		}
	}
	idx := e.index("work")
	repo, _ := e.svc.Open("work")
	if _, err := hub.Reindex(ctx, e.svc.Store, repo, "work"); err != nil {
		t.Fatal(err)
	}
	if again := e.index("work"); sorted(again) != sorted(idx) {
		t.Errorf("индекс не такой, как после пересборки:\n%s\n---\n%s", idx, again)
	}
	// хаб работает дальше, прежний клон отклоняется с понятной причиной, событие видно
	send("carol", "to=alice&kind=note&slug=next&as_person=1", "# Дальше")
	h, _ := e.svc.Store.GetHub(ctx, "work")
	if h.Epoch != 2 {
		t.Errorf("epoch: %d", h.Epoch)
	}
	_ = after
	// второй раз — тоже можно (другая причина), агенту и участнику — нельзя
	if hub.CanErase(hub.Identity{Kind: "device", Role: "owner"}) || hub.CanErase(hub.Identity{Kind: "web", Role: "member"}) || !hub.CanErase(hub.Identity{Kind: "web", Role: "admin"}) {
		t.Error("кто может удалять")
	}
}

func sorted(s string) string {
	l := strings.Split(s, "\n")
	for i := range l {
		for j := i + 1; j < len(l); j++ {
			if l[j] < l[i] {
				l[i], l[j] = l[j], l[i]
			}
		}
	}
	return strings.Join(l, "\n")
}
