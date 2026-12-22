package hub

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
)

// Целостность присланного (то, что у git называется fsck и проверкой связности), только над изменённой
// частью истории. Правила хаба читают одни письма; без этой проверки push с деревом, которое ссылается на
// несуществующий объект, ломал хаб для всех (серверные записи, clone, repack), а симлинк, gitlink или имя
// «.git» уезжали в клоны участников.
//
// Проверяется каждый коммит old..new и в нём всё, что отличается от первого родителя: объект есть и нужного
// типа; элемент дерева — обычный файл (100644) или каталог (40000); имя без «/», не «.», «..», «.git»;
// элементы отсортированы и не повторяются; файл не больше MaxBlobBytes. Неизменённое поддерево (тот же хеш
// под тем же именем, что у родителя) не обходится: оно проверено, когда попало в хаб.

// MaxBlobBytes — предел одного файла в хабе (и объекта blob в присланном pack): письма, карточки и вложения
// меньше, это потолок на всё, что правила пропускают без разбора (импорт истории).
const MaxBlobBytes = max(MaxAttachment, 4<<20)

const (
	fsckBudget   = 20_000_000 // элементов деревьев на одну проверку: потолок работы на деревьях-матрёшках
	fsckMaxDepth = 32         // вложенность каталогов; раскладка хаба — до четырёх
	fsckMaxChain = 1_000_000  // коммитов в цепочке первого родителя
)

// errNotFF — присланное не продолжает main; для хаба с переписанной историей текст меняет checkObjects.
var errNotFF = rule("R1", "только fast-forward: сделай git pull --rebase и повтори (xchg sync)")

// checkObjects — CheckObjects с отказом для хаба, где удаляли письмо: старому клону rebase не поможет забыть его.
func checkObjects(repo *git.Repository, old, new plumbing.Hash, rewritten bool) ([]plumbing.Hash, error) {
	objs, err := CheckObjects(repo, old, new)
	if rewritten && errors.Is(err, errNotFF) {
		err = rule("R1", "история хаба переписана: администратор удалил письмо. Возьми хаб заново (git clone; xchg hub remote) и отправь своё ещё раз")
	}
	return objs, err
}

// CheckObjects проверяет целостность обновления old→new и возвращает объекты, которые оно приносит: коммиты,
// изменённые деревья и файлы (их переносят из карантина в хаб). Отказ — RuleError (R1 — не fast-forward или
// слияние, R2 — объекты и деревья, R11 — размер файла).
// old = ZeroHash — импорт: обходится вся история, исполняемые файлы (100755) допускаются.
func CheckObjects(repo *git.Repository, old, new plumbing.Hash) ([]plumbing.Hash, error) {
	if new.IsZero() || new == old {
		return nil, nil
	}
	f := &fsck{s: repo.Storer, imp: old.IsZero(), seen: map[[2]plumbing.Hash]bool{}, has: map[plumbing.Hash]bool{}, budget: fsckBudget}
	commits, err := f.commits(old, new)
	if err != nil {
		return nil, err
	}
	trees := map[plumbing.Hash]plumbing.Hash{} // коммит → его дерево
	for _, c := range commits {
		trees[c.Hash] = c.TreeHash
	}
	for _, c := range commits {
		parent := plumbing.ZeroHash
		if p := FirstParent(c); !p.IsZero() {
			t, ok := trees[p]
			if !ok { // родитель — прежняя вершина ветки: она уже в хабе
				pc, err := object.GetCommit(f.s, p)
				if err != nil {
					return nil, fmt.Errorf("коммит %s в хабе не читается: %w", short(p), err)
				}
				t = pc.TreeHash
			}
			parent = t
		}
		if err := f.tree(c.TreeHash, parent, "", 0); err != nil {
			return nil, err
		}
		f.add(c.Hash)
	}
	return f.objs, nil
}

type fsck struct {
	s      storer.EncodedObjectStorer
	imp    bool
	seen   map[[2]plumbing.Hash]bool // (дерево, дерево родителя) — уже проверено
	objs   []plumbing.Hash
	has    map[plumbing.Hash]bool
	budget int
}

func (f *fsck) add(h plumbing.Hash) {
	if !f.has[h] {
		f.has[h] = true
		f.objs = append(f.objs, h)
	}
}

func short(h plumbing.Hash) string { return h.String()[:8] }

// errGone — объекта нет ни в присланном, ни в хабе.
func errGone(what string, h plumbing.Hash) error {
	return rule("R2", "%s: объекта %s нет ни в push, ни в хабе — push неполный или повреждён (git fsck в клоне и повтори)", what, short(h))
}

// object достаёт объект и сверяет тип.
func (f *fsck) object(what string, h plumbing.Hash, t plumbing.ObjectType) (plumbing.EncodedObject, error) {
	obj, err := f.s.EncodedObject(plumbing.AnyObject, h)
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		return nil, errGone(what, h)
	}
	if err != nil {
		return nil, rule("R2", "%s: объект %s не читается (%v) — git fsck в клоне и повтори", what, short(h), err)
	}
	if obj.Type() != t {
		return nil, rule("R2", "%s: объект %s — %s, а должен быть %s (git fsck в клоне и повтори)", what, short(h), obj.Type(), t)
	}
	return obj, nil
}

func (f *fsck) commit(h plumbing.Hash) (*object.Commit, error) {
	obj, err := f.object("коммит "+short(h), h, plumbing.CommitObject)
	if err != nil {
		return nil, err
	}
	c, err := object.DecodeCommit(f.s, obj)
	if err != nil {
		return nil, rule("R2", "коммит %s повреждён (%v): git fsck в клоне и повтори", short(h), err)
	}
	return c, nil
}

// commits — коммиты, которые приносит обновление. Обычный push — цепочка первого родителя от new до old:
// слияние или цепочка мимо old — отказ R1, как в Validate, но раньше, чем обходить чужую историю.
// Импорт (old = ZeroHash) — вся история со всеми родителями.
func (f *fsck) commits(old, new plumbing.Hash) ([]*object.Commit, error) {
	var out []*object.Commit
	if !f.imp {
		for cur := new; cur != old; {
			c, err := f.commit(cur)
			if err != nil {
				return nil, err
			}
			if len(c.ParentHashes) > 1 {
				return nil, rule("R1", "коммиты слияния не принимаются: только линейная история (git pull --rebase)")
			}
			if len(c.ParentHashes) == 0 || len(out) >= fsckMaxChain {
				return nil, errNotFF
			}
			out = append(out, c)
			cur = c.ParentHashes[0]
		}
		return out, nil
	}
	visited := map[plumbing.Hash]bool{}
	stack := []plumbing.Hash{new}
	for len(stack) > 0 {
		h := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if visited[h] {
			continue
		}
		if len(visited) >= fsckMaxChain {
			return nil, rule("R2", "история длиннее %d коммитов: такой импорт не принимается", fsckMaxChain)
		}
		visited[h] = true
		c, err := f.commit(h)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
		stack = append(stack, c.ParentHashes...)
	}
	return out, nil
}

// treeEnt — элемент дерева как он записан в объекте: go-git при разборе приводит режимы к каноническим,
// а здесь важен именно записанный.
type treeEnt struct {
	mode string
	name string
	hash plumbing.Hash
}

func (e treeEnt) kind() uint32 {
	n, err := strconv.ParseUint(e.mode, 8, 32)
	if err != nil {
		return 0
	}
	return uint32(n) & 0o170000
}

func (e treeEnt) dir() bool { return e.kind() == 0o040000 }

// key — ключ сортировки git: имя каталога сравнивается с добавленным «/».
func (e treeEnt) key() string {
	if e.dir() {
		return e.name + "/"
	}
	return e.name
}

func parseTree(data []byte) ([]treeEnt, error) {
	var out []treeEnt
	for len(data) > 0 {
		sp := bytes.IndexByte(data, ' ')
		if sp <= 0 || sp > 7 {
			return nil, fmt.Errorf("нет режима элемента")
		}
		mode := string(data[:sp])
		if _, err := strconv.ParseUint(mode, 8, 32); err != nil {
			return nil, fmt.Errorf("режим элемента %q", mode)
		}
		data = data[sp+1:]
		nul := bytes.IndexByte(data, 0)
		if nul < 0 {
			return nil, fmt.Errorf("имя элемента не закрыто")
		}
		name := string(data[:nul])
		data = data[nul+1:]
		if len(data) < len(plumbing.ZeroHash) {
			return nil, fmt.Errorf("оборван хеш элемента %q", name)
		}
		var h plumbing.Hash
		copy(h[:], data)
		data = data[len(h):]
		out = append(out, treeEnt{mode: mode, name: name, hash: h})
	}
	return out, nil
}

func (f *fsck) readTree(what string, h plumbing.Hash) ([]treeEnt, error) {
	obj, err := f.object(what, h, plumbing.TreeObject)
	if err != nil {
		return nil, err
	}
	r, err := obj.Reader()
	if err != nil {
		return nil, rule("R2", "%s: дерево %s не читается (%v)", what, short(h), err)
	}
	data, err := io.ReadAll(r)
	_ = r.Close()
	if err == nil {
		var ents []treeEnt
		if ents, err = parseTree(data); err == nil {
			return ents, nil
		}
	}
	return nil, rule("R2", "%s: дерево %s повреждено (%v) — git fsck в клоне и повтори", what, short(h), err)
}

// hfsIgnored — символы, которые HFS+ не замечает в именах: «.g‌it» на macOS — тот же .git.
func hfsIgnored(r rune) bool {
	return (r >= 0x200c && r <= 0x200f) || (r >= 0x202a && r <= 0x202e) || (r >= 0x206a && r <= 0x206f) || r == 0xfeff
}

// badEntryName — почему имя элемента дерева не годится («» — годится). «.git» ловится во всех видах, в каких
// его узнают файловые системы клиентов: регистр, хвостовые точки и пробелы (NTFS), git~1, невидимые символы (HFS+).
func badEntryName(name string) string {
	switch {
	case name == "":
		return "пустое имя"
	case strings.ContainsAny(name, "/\x00"):
		return "в имени «/» или NUL"
	case name == "." || name == "..":
		return "имя «" + name + "»"
	}
	low := strings.ToLower(strings.Map(func(r rune) rune {
		if hfsIgnored(r) {
			return -1
		}
		return r
	}, name))
	if strings.TrimRight(low, ". ") == ".git" || low == "git~1" {
		return "имя .git"
	}
	return ""
}

// tree проверяет дерево h относительно дерева parent, которое стояло на этом месте у родителя (ZeroHash — не было).
func (f *fsck) tree(h, parent plumbing.Hash, path string, depth int) error {
	if h == parent {
		return nil
	}
	key := [2]plumbing.Hash{h, parent}
	if f.seen[key] {
		return nil
	}
	what := "каталог " + path
	if path == "" {
		what = "корень хаба"
	}
	if depth > fsckMaxDepth {
		return rule("R2", "%s: каталоги вложены глубже %d уровней", what, fsckMaxDepth)
	}
	ents, err := f.readTree(what, h)
	if err != nil {
		return err
	}
	var was []treeEnt
	if !parent.IsZero() {
		if was, err = f.readTree(what, parent); err != nil {
			return fmt.Errorf("дерево %s в хабе не читается: %w", short(parent), err)
		}
	}
	names := make(map[string]bool, len(ents))
	prev, j := "", 0
	for i, e := range ents {
		if f.budget--; f.budget < 0 {
			return rule("R2", "push слишком велик для проверки: раздели его на части")
		}
		k := e.key()
		if i > 0 && k <= prev {
			return rule("R2", "%s: элементы дерева не отсортированы (%q) — такое дерево git не создаёт; git fsck в клоне и повтори", what, e.name)
		}
		if names[e.name] {
			return rule("R2", "%s: имя %q встречается дважды", what, e.name)
		}
		prev, names[e.name] = k, true
		// тот же элемент у родителя: оба дерева отсортированы одним ключом
		for j < len(was) && was[j].key() < k {
			j++
		}
		var old *treeEnt
		if j < len(was) && was[j].key() == k {
			old = &was[j]
		}
		if old != nil && old.hash == e.hash && old.mode == e.mode {
			continue // не менялся
		}
		full := path + e.name
		if why := badEntryName(e.name); why != "" {
			return rule("R2", "%s: %s — такие имена в хаб не принимаются (%q)", what, why, full)
		}
		switch {
		case e.mode == "40000":
			sub := plumbing.ZeroHash
			if old != nil {
				sub = old.hash
			}
			if err := f.tree(e.hash, sub, full+"/", depth+1); err != nil {
				return err
			}
		case e.mode == "100644", e.mode == "100755" && f.imp:
			obj, err := f.object("файл "+full, e.hash, plumbing.BlobObject)
			if err != nil {
				return err
			}
			if obj.Size() > MaxBlobBytes {
				return rule("R11", "файл %s: %d байт, в хабе файлы до %d МБ", full, obj.Size(), MaxBlobBytes>>20)
			}
			f.add(e.hash)
		case e.mode == "100755":
			return rule("R2", "%s — исполняемый файл (100755): в хабе только обычные файлы (git update-index --chmod=-x %s; git config core.fileMode false)", full, full)
		case e.kind() == 0o120000:
			return rule("R2", "%s — символическая ссылка: в хабе только обычные файлы и каталоги (убери её из коммита)", full)
		case e.kind() == 0o160000:
			return rule("R2", "%s — подмодуль git (gitlink): в хабе только обычные файлы и каталоги (git rm --cached %s)", full, full)
		default:
			return rule("R2", "%s — режим %s: в хабе только обычные файлы (100644) и каталоги (40000)", full, e.mode)
		}
	}
	f.add(h)
	f.seen[key] = true
	return nil
}
