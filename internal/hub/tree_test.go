package hub

import (
	"context"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/memory"
)

// files — содержимое дерева: путь → хеш.
func treeFiles(t *testing.T, tr *object.Tree) map[string]plumbing.Hash {
	t.Helper()
	out := map[string]plumbing.Hash{}
	if err := tr.Files().ForEach(func(f *object.File) error { out[f.Name] = f.Hash; return nil }); err != nil {
		t.Fatal(err)
	}
	return out
}

// Случайные правки хаба: дерево updateTree совпадает с собранным с нуля, а Changes переводит старое дерево в
// новое без потерь и находит те же изменения, что go-git, когда содержимое файлов не повторяется.
func TestTreeUpdateAndChanges(t *testing.T) {
	repo, err := git.Init(memory.NewStorage(), nil)
	if err != nil {
		t.Fatal(err)
	}
	rnd, ow := rand.New(rand.NewSource(1)), &objWriter{repo: repo}
	ctx := context.Background()
	state, n := map[string]string{}, 0
	var prev *object.Tree
	path := func() string {
		d := []string{"all", "people/bob", "people/bob/done", "projects/api", "projects/api/bob", "projects/api/bob/done", "projects/api.x", "projects/api-x"}
		return fmt.Sprintf("%s/f%d.md", d[rnd.Intn(len(d))], rnd.Intn(12))
	}
	for step := 0; step < 400; step++ {
		dup := step%2 == 1 // нечётные шаги: содержимое повторяется, переносы неоднозначны
		ch := map[string]*treeEntry{}
		put := func(p, c string) {
			h, err := writeBlob(ow, []byte(c))
			if err != nil {
				t.Fatal(err)
			}
			state[p], ch[p] = c, &treeEntry{hash: h, mode: filemode.Regular}
		}
		for i := 0; i <= rnd.Intn(5); i++ {
			p := path()
			switch r := rnd.Intn(4); {
			case r == 0 && state[p] != "" && ch[p] == nil: // удалить
				delete(state, p)
				ch[p] = nil
			case r == 1 && state[p] != "" && ch[p] == nil: // перенести
				q := path()
				if _, busy := ch[q]; busy || state[q] != "" {
					continue
				}
				c := state[p]
				delete(state, p)
				ch[p] = nil
				put(q, c)
			default:
				n++
				c := fmt.Sprint("текст ", n)
				if dup {
					c = fmt.Sprint("один из ", rnd.Intn(3))
				}
				put(p, c)
			}
		}
		h, _, err := updateTree(ow, prev, ch)
		if err != nil {
			t.Fatal(err)
		}
		full := map[string]*treeEntry{}
		for p, c := range state {
			b, _ := writeBlob(ow, []byte(c))
			full[p] = &treeEntry{hash: b, mode: filemode.Regular}
		}
		if want, _, _ := updateTree(ow, nil, full); want != h {
			t.Fatalf("шаг %d: дерево с изменениями %s, с нуля %s", step, h, want)
		}
		cur, err := object.GetTree(repo.Storer, h)
		if err != nil {
			t.Fatal(err)
		}
		got, err := Changes(ctx, prev, cur)
		if err != nil {
			t.Fatal(err)
		}
		have := map[string]plumbing.Hash{}
		if prev != nil {
			have = treeFiles(t, prev)
		}
		for _, c := range got { // сначала освобождаем старые пути, потом занимаем новые
			if c.Action == Delete || c.Action == Rename {
				if have[c.OldPath] != c.OldHash {
					t.Fatalf("шаг %d: %+v убирает то, чего нет", step, c)
				}
				delete(have, c.OldPath)
			}
		}
		for _, c := range got {
			if c.Action != Delete {
				have[c.Path] = c.Hash
			}
		}
		if want := treeFiles(t, cur); fmt.Sprint(want) != fmt.Sprint(have) {
			t.Fatalf("шаг %d: изменения не дают новое дерево\n%v\n%v", step, want, have)
		}
		if !dup && prev != nil && unique(state) && unique2(treeFiles(t, prev)) {
			if a, b := changeSet(got), goGitChanges(t, ctx, prev, cur); a != b {
				t.Fatalf("шаг %d: отличается от go-git\nмоё:\n%s\ngo-git:\n%s", step, a, b)
			}
		}
		prev = cur
	}
	// файл на месте каталога не создаётся молча
	b, _ := writeBlob(ow, []byte("x"))
	if _, _, err := updateTree(ow, prev, map[string]*treeEntry{"projects": {hash: b, mode: filemode.Regular}}); err == nil {
		t.Fatal("файл вместо каталога projects принят")
	}
}

// Содержимое повторяется (одинаковые письма, пустые .gitkeep): каждый файл попадает в список ровно один раз.
func TestChangesKeepsAmbiguousInsert(t *testing.T) {
	repo, _ := git.Init(memory.NewStorage(), nil)
	ow := &objWriter{repo: repo}
	b, _ := writeBlob(ow, []byte("одно и то же"))
	e := &treeEntry{hash: b, mode: filemode.Regular}
	h1, _, _ := updateTree(ow, nil, map[string]*treeEntry{"a/1": e, "b/2": e, "keep": e})
	h2, _, _ := updateTree(ow, nil, map[string]*treeEntry{"q/zz": e, "keep": e})
	t1, _ := object.GetTree(repo.Storer, h1)
	t2, _ := object.GetTree(repo.Storer, h2)
	got, err := Changes(context.Background(), t1, t2)
	if err != nil {
		t.Fatal(err)
	}
	if s := changeSet(got); !strings.Contains(s, "q/zz") || len(got) != 2 {
		t.Fatalf("изменения:\n%s", s)
	}
}

func unique(m map[string]string) bool {
	seen := map[string]bool{}
	for _, v := range m {
		if seen[v] {
			return false
		}
		seen[v] = true
	}
	return true
}

func unique2(m map[string]plumbing.Hash) bool {
	s := map[string]string{}
	for k, v := range m {
		s[k] = v.String()
	}
	return unique(s)
}

func changeSet(cs []Change) string {
	var out []string
	for _, c := range cs {
		out = append(out, fmt.Sprintf("%v %s <- %s %s %s", c.Action, c.Path, c.OldPath, c.Hash, c.OldHash))
	}
	sort.Strings(out)
	return strings.Join(out, "\n")
}

func goGitChanges(t *testing.T, ctx context.Context, from, to *object.Tree) string {
	t.Helper()
	chs, err := object.DiffTreeWithOptions(ctx, from, to, &object.DiffTreeOptions{DetectRenames: true, RenameScore: 100, OnlyExactRenames: true})
	if err != nil {
		t.Fatal(err)
	}
	var out []Change
	for _, c := range chs {
		f, g := c.From, c.To
		switch {
		case f.Name == "":
			out = append(out, Change{Action: Insert, Path: g.Name, Hash: g.TreeEntry.Hash})
		case g.Name == "":
			out = append(out, Change{Action: Delete, Path: f.Name, OldPath: f.Name, OldHash: f.TreeEntry.Hash})
		case f.Name != g.Name:
			out = append(out, Change{Action: Rename, Path: g.Name, OldPath: f.Name, Hash: g.TreeEntry.Hash, OldHash: f.TreeEntry.Hash})
		default:
			out = append(out, Change{Action: Modify, Path: g.Name, OldPath: f.Name, Hash: g.TreeEntry.Hash, OldHash: f.TreeEntry.Hash})
		}
	}
	return changeSet(out)
}
