package hub

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/memory"
)

// raw — элемент дерева как он ляжет в объект: режим строкой, чтобы собрать и то, чего go-git сам не пишет.
type raw struct {
	mode, name string
	hash       plumbing.Hash
}

type objs struct {
	t    *testing.T
	repo *git.Repository
}

func newObjs(t *testing.T) *objs {
	repo, err := git.Init(memory.NewStorage(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return &objs{t: t, repo: repo}
}

func (o *objs) put(typ plumbing.ObjectType, data []byte) plumbing.Hash {
	obj := o.repo.Storer.NewEncodedObject()
	obj.SetType(typ)
	w, err := obj.Writer()
	if err != nil {
		o.t.Fatal(err)
	}
	_, _ = w.Write(data)
	_ = w.Close()
	h, err := o.repo.Storer.SetEncodedObject(obj)
	if err != nil {
		o.t.Fatal(err)
	}
	return h
}

func (o *objs) blob(s string) plumbing.Hash { return o.put(plumbing.BlobObject, []byte(s)) }

func (o *objs) tree(ents ...raw) plumbing.Hash {
	var b bytes.Buffer
	for _, e := range ents {
		fmt.Fprintf(&b, "%s %s\x00", e.mode, e.name)
		b.Write(e.hash[:])
	}
	return o.put(plumbing.TreeObject, b.Bytes())
}

func (o *objs) commit(tree plumbing.Hash, parents ...plumbing.Hash) plumbing.Hash {
	sig := object.Signature{Name: "t", Email: "t@t", When: time.Unix(1700000000, 0)}
	c := &object.Commit{Author: sig, Committer: sig, Message: "t", TreeHash: tree, ParentHashes: parents}
	obj := o.repo.Storer.NewEncodedObject()
	if err := c.Encode(obj); err != nil {
		o.t.Fatal(err)
	}
	h, err := o.repo.Storer.SetEncodedObject(obj)
	if err != nil {
		o.t.Fatal(err)
	}
	return h
}

func fileEnt(name string, h plumbing.Hash) raw { return raw{"100644", name, h} }
func dirEnt(name string, h plumbing.Hash) raw  { return raw{"40000", name, h} }

// никогда не записанный объект
var ghost = plumbing.NewHash("dead00000000000000000000000000000000beef")

// G1/G2: висячие объекты, симлинк, gitlink, исполняемый файл, плохие имена, порядок и повторы элементов,
// подмена типа, размер, слияние — всё отказ; неизменённое не обходится, список объектов — только новое.
func TestCheckObjects(t *testing.T) {
	o := newObjs(t)
	readme := o.blob("---\ncontract: 6\n---\n")
	keep := o.blob("")
	exe := o.blob("#!/bin/sh\n")
	all0 := o.tree(fileEnt(".gitkeep", keep))
	tools := o.tree(raw{"100755", "run.sh", exe})
	root0 := o.tree(fileEnt("README.md", readme), dirEnt("all", all0), dirEnt("tools", tools))
	base := o.commit(root0) // как после импорта: исполняемый файл уже в хабе

	// push: каталог all/ с одним изменённым элементом
	push := func(allEnts ...raw) plumbing.Hash {
		return o.commit(o.tree(fileEnt("README.md", readme), dirEnt("all", o.tree(allEnts...)), dirEnt("tools", tools)), base)
	}
	letter := o.blob("письмо")
	good := push(fileEnt(".gitkeep", keep), fileEnt("x.md", letter))
	got, err := CheckObjects(o.repo, base, good)
	if err != nil {
		t.Fatalf("корректный push: %v", err)
	}
	set := map[plumbing.Hash]bool{}
	for _, h := range got {
		set[h] = true
	}
	if !set[good] || !set[letter] || len(got) != 4 { // коммит, корень, all/, письмо
		t.Errorf("объекты push: %v", got)
	}
	if set[readme] || set[keep] || set[exe] || set[tools] {
		t.Errorf("неизменённое попало в список: %v", got)
	}

	cases := []struct {
		name, rule, text string
		new              plumbing.Hash
	}{
		{"висячий blob", "R2", "нет ни в push", push(fileEnt(".gitkeep", keep), fileEnt("x.md", ghost))},
		{"висячий tree", "R2", "нет ни в push", o.commit(o.tree(fileEnt("README.md", readme), dirEnt("all", ghost), dirEnt("tools", tools)), base)},
		{"висячий корень", "R2", "нет ни в push", o.commit(ghost, base)},
		{"висячий родитель", "R2", "нет ни в push", o.commit(root0, ghost)},
		{"blob вместо tree", "R2", "должен быть tree", o.commit(o.tree(fileEnt("README.md", readme), dirEnt("all", letter), dirEnt("tools", tools)), base)},
		{"tree вместо blob", "R2", "должен быть blob", push(fileEnt(".gitkeep", keep), fileEnt("x.md", all0))},
		{"симлинк", "R2", "символическая ссылка", push(fileEnt(".gitkeep", keep), raw{"120000", "link", letter})},
		{"gitlink", "R2", "gitlink", push(fileEnt(".gitkeep", keep), raw{"160000", "sub", ghost})},
		{"исполняемый", "R2", "исполняемый", push(fileEnt(".gitkeep", keep), raw{"100755", "x.sh", letter})},
		{"режим 100664", "R2", "режим 100664", push(fileEnt(".gitkeep", keep), raw{"100664", "x.md", letter})},
		{"слеш в имени", "R2", "«/»", push(fileEnt(".gitkeep", keep), fileEnt("a/b.md", letter))},
		{".git", "R2", "имя .git", push(fileEnt(".GIT", letter), fileEnt(".gitkeep", keep))},
		{".git. (NTFS)", "R2", "имя .git", push(fileEnt(".git. ", letter), fileEnt(".gitkeep", keep))},
		{"git~1", "R2", "имя .git", push(fileEnt(".gitkeep", keep), fileEnt("GIT~1", letter))},
		{"..", "R2", "«..»", push(fileEnt("..", letter), fileEnt(".gitkeep", keep))},
		{"не отсортировано", "R2", "не отсортированы", push(fileEnt("x.md", letter), fileEnt(".gitkeep", keep))},
		{"повтор", "R2", "дважды", push(fileEnt(".gitkeep", keep), fileEnt("x.md", letter), dirEnt("x.md", all0))},
		{"слияние", "R1", "слияния", o.commit(root0, base, good)},
		{"не fast-forward", "R1", "fast-forward", o.commit(o.tree(fileEnt("README.md", readme)))},
	}
	for _, c := range cases {
		_, err := CheckObjects(o.repo, base, c.new)
		if ruleOf(err) != c.rule || !strings.Contains(err.Error(), c.text) {
			t.Errorf("%s: want %s «%s», got %v", c.name, c.rule, c.text, err)
		}
	}

	// в хабе удаляли письмо: старому клону — «возьми заново», а не «pull --rebase»; остальные отказы прежние
	alien := o.commit(o.tree(fileEnt("README.md", readme)))
	for text, c := range map[string]struct {
		new       plumbing.Hash
		rewritten bool
	}{"история хаба переписана": {alien, true}, "fast-forward": {alien, false}, "слияния": {o.commit(root0, base, good), true}} {
		_, err := Validate(context.Background(), o.repo, base, c.new, Identity{Handle: "alice", Role: "owner"}, Policy{Rewritten: c.rewritten})
		if ruleOf(err) != "R1" || !strings.Contains(err.Error(), text) {
			t.Errorf("переписана=%v: want R1 «%s», got %v", c.rewritten, text, err)
		}
	}

	// файл больше MaxBlobBytes
	big := o.put(plumbing.BlobObject, make([]byte, MaxBlobBytes+1))
	if _, err := CheckObjects(o.repo, base, push(fileEnt(".gitkeep", keep), fileEnt("x.md", big))); ruleOf(err) != "R11" {
		t.Errorf("большой файл: want R11, got %v", err)
	}
	// импорт: исполняемый файл допустим, висячий объект — нет
	if _, err := CheckObjects(o.repo, plumbing.ZeroHash, base); err != nil {
		t.Errorf("импорт с исполняемым файлом: %v", err)
	}
	if _, err := CheckObjects(o.repo, plumbing.ZeroHash, o.commit(o.tree(dirEnt("all", ghost)))); ruleOf(err) != "R2" {
		t.Errorf("импорт с висячим деревом: want R2, got %v", err)
	}
	// цепочка: второй коммит опирается на дерево первого (тоже нового) — проверяется относительно него
	next := o.commit(o.tree(fileEnt("README.md", readme), dirEnt("all", o.tree(fileEnt(".gitkeep", keep), fileEnt("x.md", letter), fileEnt("y.md", o.blob("второе")))), dirEnt("tools", tools)), good)
	if got, err := CheckObjects(o.repo, base, next); err != nil || len(got) != 8 {
		t.Errorf("два коммита: %v, %v", got, err)
	}
}

// Сценарий из аудита: people/<me>/keys указывает на несуществующий blob — раньше push проходил, и дальше
// любая серверная запись падала. Теперь его отклоняет сам Validate (тот же код для git и для сервера).
func TestValidateDanglingBlob(t *testing.T) {
	f := newFixture(t)
	tree, err := TreeOf(f.repo, f.tip)
	if err != nil {
		t.Fatal(err)
	}
	o := &objs{t: t, repo: f.repo}
	var ents []raw
	for _, e := range tree.Entries {
		if e.Name != "people" {
			ents = append(ents, raw{e.Mode.String(), e.Name, e.Hash})
			continue
		}
		people, err := tree.Tree("people")
		if err != nil {
			t.Fatal(err)
		}
		var pe []raw
		for _, p := range people.Entries {
			if p.Name == "bob" {
				p.Hash = o.tree(fileEnt(".gitkeep", plumbing.NewHash("e69de29bb2d1d6434b8b29ae775ad8c2e48c5391")), fileEnt("keys", ghost))
			}
			pe = append(pe, raw{"40000", p.Name, p.Hash})
		}
		ents = append(ents, dirEnt("people", o.tree(pe...)))
	}
	for i := range ents {
		ents[i].mode = strings.TrimLeft(ents[i].mode, "0")
	}
	bad := o.commit(o.tree(ents...), f.tip)
	_, err = Validate(context.Background(), f.repo, f.tip, bad, bob, DefaultPolicy())
	if ruleOf(err) != "R2" || !strings.Contains(err.Error(), "people/bob/keys") {
		t.Errorf("висячий keys: want R2, got %v", err)
	}
}
