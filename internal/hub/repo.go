package hub

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

// MainRef — единственная ветка хаба.
const MainRef = plumbing.ReferenceName("refs/heads/main")

// ServiceSignature — автор системных коммитов сервиса.
var ServiceSignature = object.Signature{Name: "aixchange", Email: "commits@aixchange.local"}

// OpenRepo открывает bare-репозиторий хаба.
func OpenRepo(path string) (*git.Repository, error) {
	repo, err := git.PlainOpen(path)
	if err != nil {
		return nil, err
	}
	fs, ok := repo.Storer.(*filesystem.Storage)
	if !ok {
		return repo, nil
	}
	return git.Open(newHubStorage(fs), nil)
}

// CreateRepo создаёт пустой bare-репозиторий с HEAD → main.
func CreateRepo(path string) (*git.Repository, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	repo, err := git.PlainInit(path, true)
	if err != nil {
		return nil, err
	}
	if err := repo.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, MainRef)); err != nil {
		return nil, err
	}
	return repo, nil
}

// Tip возвращает хеш main или ZeroHash, если ветки ещё нет.
func Tip(repo *git.Repository) (plumbing.Hash, error) {
	ref, err := repo.Reference(MainRef, true)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return plumbing.ZeroHash, nil
	}
	if err != nil {
		return plumbing.ZeroHash, err
	}
	return ref.Hash(), nil
}

// TreeOf — дерево коммита; для ZeroHash — nil (пустое).
func TreeOf(repo *git.Repository, h plumbing.Hash) (*object.Tree, error) {
	if h.IsZero() {
		return nil, nil
	}
	c, err := repo.CommitObject(h)
	if err != nil {
		return nil, err
	}
	return c.Tree()
}

// FileContent читает файл из дерева; ok=false, если файла нет.
func FileContent(tree *object.Tree, path string) (string, bool, error) {
	if tree == nil {
		return "", false, nil
	}
	f, err := tree.File(path)
	if errors.Is(err, object.ErrFileNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	s, err := f.Contents()
	return s, true, err
}

// DirExists — есть ли каталог в дереве.
func DirExists(tree *object.Tree, dir string) bool {
	if tree == nil {
		return false
	}
	_, err := tree.Tree(dir)
	return err == nil
}

// HasProject — проект заведён: есть карточка projects/<p>/README.md (как xchg projects add).
// Проверять каталог нельзя: его создаёт и само письмо в очередь проекта.
func HasProject(tree *object.Tree, p string) bool {
	_, ok, err := FileContent(tree, "projects/"+p+"/README.md")
	return err == nil && ok
}

// BlobContent читает blob по хешу.
func BlobContent(repo *git.Repository, h plumbing.Hash) (string, error) {
	b, err := repo.BlobObject(h)
	if err != nil {
		return "", err
	}
	r, err := b.Reader()
	if err != nil {
		return "", err
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	return string(data), err
}

// Action — что случилось с файлом в коммите.
type Action int

const (
	Insert Action = iota
	Delete
	Modify
	Rename
)

func (a Action) String() string {
	return [...]string{"insert", "delete", "modify", "rename"}[a]
}

// Change — одно изменение файла между родителем и коммитом.
type Change struct {
	Action        Action
	Path, OldPath string
	Hash, OldHash plumbing.Hash
}

// Changes — чем дерево to отличается от from: добавления, удаления, правки и переносы (тот же blob по другому
// пути), по возрастанию пути. Спускается только в каталоги с разными хешами, поэтому цена зависит от размера
// изменения, а не хаба. Переносу достаётся удалённый файл с тем же именем, а если такого нет — первый по пути.
// Каждый добавленный и удалённый файл попадает в список: на нём стоят правила приёма.
func Changes(ctx context.Context, from, to *object.Tree) ([]Change, error) {
	d := &treeDiff{ctx: ctx}
	if err := d.walk("", from, to); err != nil {
		return nil, err
	}
	type key struct {
		hash plumbing.Hash
		mode filemode.FileMode
	}
	gone := map[key][]int{}
	for i, f := range d.del {
		k := key{f.hash, f.mode}
		gone[k] = append(gone[k], i)
	}
	used := make([]bool, len(d.del))
	pair := make([]int, len(d.ins))
	for _, sameName := range []bool{true, false} { // сначала переносы с тем же именем файла
		for i, f := range d.ins {
			if sameName {
				pair[i] = -1
			}
			if pair[i] >= 0 {
				continue
			}
			for _, k := range gone[key{f.hash, f.mode}] {
				if !used[k] && (!sameName || baseName(d.del[k].path) == baseName(f.path)) {
					pair[i], used[k] = k, true
					break
				}
			}
		}
	}
	out := d.mod
	for i, f := range d.ins {
		if k := pair[i]; k >= 0 {
			out = append(out, Change{Action: Rename, Path: f.path, OldPath: d.del[k].path, Hash: f.hash, OldHash: f.hash})
			continue
		}
		out = append(out, Change{Action: Insert, Path: f.path, Hash: f.hash})
	}
	for k, f := range d.del {
		if !used[k] {
			out = append(out, Change{Action: Delete, Path: f.path, OldPath: f.path, OldHash: f.hash})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func baseName(p string) string { return p[strings.LastIndexByte(p, '/')+1:] }

// treeDiff собирает различия двух деревьев до поиска переносов.
type treeDiff struct {
	ctx      context.Context
	ins, del []diffFile
	mod      []Change
}

type diffFile struct {
	path string
	hash plumbing.Hash
	mode filemode.FileMode
}

// walk сравнивает каталоги a и b (nil — каталога нет). Списки идут в порядке имён git, поэтому результат
// не зависит от порядка обхода.
func (d *treeDiff) walk(prefix string, a, b *object.Tree) error {
	if err := d.ctx.Err(); err != nil {
		return err
	}
	old := map[string]object.TreeEntry{}
	if a != nil {
		for _, e := range a.Entries {
			old[e.Name] = e
		}
	}
	if b != nil {
		for _, e := range b.Entries {
			o, had := old[e.Name]
			delete(old, e.Name)
			if had && o.Hash == e.Hash && o.Mode == e.Mode {
				continue
			}
			oldDir, newDir := had && o.Mode == filemode.Dir, e.Mode == filemode.Dir
			path := prefix + e.Name
			switch {
			case newDir || oldDir: // каталог изменился, появился или стал файлом (и наоборот)
				var ta, tb *object.Tree
				var err error
				if oldDir {
					if ta, err = a.Tree(o.Name); err != nil {
						return fmt.Errorf("%s: %w", path, err)
					}
				} else if had {
					d.del = append(d.del, diffFile{path, o.Hash, o.Mode})
				}
				if newDir {
					if tb, err = b.Tree(e.Name); err != nil {
						return fmt.Errorf("%s: %w", path, err)
					}
				} else {
					d.ins = append(d.ins, diffFile{path, e.Hash, e.Mode})
				}
				if err := d.walk(path+"/", ta, tb); err != nil {
					return err
				}
			case had:
				d.mod = append(d.mod, Change{Action: Modify, Path: path, OldPath: path, Hash: e.Hash, OldHash: o.Hash})
			default:
				d.ins = append(d.ins, diffFile{path, e.Hash, e.Mode})
			}
		}
	}
	if a == nil || len(old) == 0 {
		return nil
	}
	for _, e := range a.Entries {
		if _, left := old[e.Name]; !left {
			continue
		}
		if e.Mode != filemode.Dir {
			d.del = append(d.del, diffFile{prefix + e.Name, e.Hash, e.Mode})
			continue
		}
		t, err := a.Tree(e.Name)
		if err != nil {
			return fmt.Errorf("%s: %w", prefix+e.Name, err)
		}
		if err := d.walk(prefix+e.Name+"/", t, nil); err != nil {
			return err
		}
	}
	return nil
}

// FirstParent — первый родитель коммита или ZeroHash.
func FirstParent(c *object.Commit) plumbing.Hash {
	if len(c.ParentHashes) == 0 {
		return plumbing.ZeroHash
	}
	return c.ParentHashes[0]
}

// CommitsBetween возвращает коммиты, достижимые из new, но не из old,
// в порядке «родители раньше детей». old может быть ZeroHash (вся история).
func CommitsBetween(repo *git.Repository, old, new plumbing.Hash, limit int) ([]*object.Commit, error) {
	head, err := repo.CommitObject(new)
	if err != nil {
		return nil, fmt.Errorf("коммит %s не найден: %w", new, err)
	}
	var ignore []plumbing.Hash
	if !old.IsZero() {
		ignore = []plumbing.Hash{old}
	}
	iter := object.NewCommitPreorderIter(head, nil, ignore)
	var list []*object.Commit
	err = iter.ForEach(func(c *object.Commit) error {
		list = append(list, c)
		if limit > 0 && len(list) > limit {
			return fmt.Errorf("слишком длинная история за один push (> %d коммитов)", limit)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// preorder идёт от детей к родителям — разворачиваем и досортировываем по времени коммита
	// для линейной истории этого достаточно; слияния валидатор отклоняет.
	for i, j := 0, len(list)-1; i < j; i, j = i+1, j-1 {
		list[i], list[j] = list[j], list[i]
	}
	return list, nil
}

// IsAncestor — old достижим из new (fast-forward).
func IsAncestor(repo *git.Repository, old, new plumbing.Hash) (bool, error) {
	if old.IsZero() {
		return true, nil
	}
	if old == new {
		return true, nil
	}
	head, err := repo.CommitObject(new)
	if err != nil {
		return false, err
	}
	found := false
	iter := object.NewCommitPreorderIter(head, nil, nil)
	err = iter.ForEach(func(c *object.Commit) error {
		if c.Hash == old {
			found = true
			return storer.ErrStop
		}
		return nil
	})
	return found, err
}

// --- построение деревьев и коммитов на bare-репозитории -----------------------------------

type treeEntry struct {
	hash plumbing.Hash
	mode filemode.FileMode
}

// Commit создаёт коммит поверх parent с изменениями changes (nil-значение = удалить файл)
// и переставляет main. Возвращает хеш нового коммита.
func Commit(repo *git.Repository, parent plumbing.Hash, changes map[string][]byte, author, committer object.Signature, message string) (plumbing.Hash, error) {
	h, err := BuildCommit(repo, parent, changes, author, committer, message)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	return h, SetMain(repo, parent, h)
}

// SetMain переставляет main с old на new (old = ZeroHash — ветки ещё не было). Ветка уже не на old — ErrMoved.
func SetMain(repo *git.Repository, old, new plumbing.Hash) error {
	return SetRef(repo, MainRef, old, new)
}

// refLock — замок записи ссылок в корне репозитория (не в refs/: go-git читает каждый файл под refs/ как
// ссылку, и upload-pack без блокировки хаба увидел бы недописанный замок). Второй писатель, в том числе другой
// процесс (CLI рядом с сервером), получает отказ, а не перезапись.
const refLock = "aixchange-ref.lock"

// SetRef переставляет ссылку name с old на new (old = ZeroHash — ссылки ещё не было, new = ZeroHash — удалить
// ссылку); ссылка уже не на old — ErrMoved. На диске — как у git: новое значение пишется в файл-замок, fsync,
// rename на место ссылки, fsync каталога: сбой в любой момент оставляет старое или новое значение, а не пустой
// или оборванный файл.
func SetRef(repo *git.Repository, name plumbing.ReferenceName, old, new plumbing.Hash) error {
	st, ok := fsStorage(repo)
	if !ok { // хранилище в памяти (тесты)
		if cur, err := refHash(repo, name); err != nil {
			return err
		} else if cur != old {
			return ErrMoved
		}
		if new.IsZero() {
			return repo.Storer.RemoveReference(name)
		}
		return repo.Storer.SetReference(plumbing.NewHashReference(name, new))
	}
	root := st.Filesystem().Root()
	path := filepath.Join(root, filepath.FromSlash(name.String()))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	lock := filepath.Join(root, refLock)
	f, err := os.OpenFile(lock, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, fs.ErrExist) {
		// замок упавшего процесса: запись ссылки длится доли секунды
		if fi, e := os.Stat(lock); e == nil && time.Since(fi.ModTime()) > time.Minute {
			_ = os.Remove(lock)
			f, err = os.OpenFile(lock, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		}
	}
	if err != nil {
		return fmt.Errorf("ссылки хаба сейчас пишет другой процесс (%s): повтори", lock)
	}
	done := false
	defer func() {
		if !done {
			_ = f.Close()
			_ = os.Remove(lock)
		}
	}()
	cur, err := refHash(repo, name)
	if err != nil {
		return err
	}
	if cur != old {
		return ErrMoved
	}
	if new.IsZero() { // удаление: и loose-файл, и строка в packed-refs, если ссылку туда упаковали
		if err := repo.Storer.RemoveReference(name); err != nil {
			return err
		}
		return syncDir(filepath.Dir(path))
	}
	if _, err := f.WriteString(new.String() + "\n"); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(lock, path); err != nil {
		return err
	}
	done = true
	return syncDir(filepath.Dir(path))
}

// refHash — куда указывает ссылка (ZeroHash — ссылки нет).
func refHash(repo *git.Repository, name plumbing.ReferenceName) (plumbing.Hash, error) {
	ref, err := repo.Storer.Reference(name)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return plumbing.ZeroHash, nil
	}
	if err != nil {
		return plumbing.ZeroHash, err
	}
	return ref.Hash(), nil
}

// syncFile сбрасывает файл на диск.
func syncFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// syncDir сбрасывает на диск каталог (новые и переименованные в нём файлы). Где fsync каталога не
// поддерживается (Windows, часть сетевых ФС), это не ошибка.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, errors.ErrUnsupported) && runtime.GOOS != "windows" {
		return err
	}
	return nil
}

// syncObjects сбрасывает на диск loose-объекты hs и их каталоги (до перестановки ссылки на них).
func syncObjects(repo *git.Repository, hs []plumbing.Hash) error {
	st, ok := fsStorage(repo)
	if !ok || len(hs) == 0 {
		return nil
	}
	objects := filepath.Join(st.Filesystem().Root(), "objects")
	dirs := map[string]bool{}
	for _, h := range hs {
		hex := h.String()
		p := filepath.Join(objects, hex[:2], hex[2:])
		if err := syncFile(p); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		dirs[filepath.Dir(p)] = true
	}
	dirs[objects] = true // новый каталог objects/xx
	for d := range dirs {
		if err := syncDir(d); err != nil {
			return err
		}
	}
	return nil
}

// objWriter пишет объекты и помнит новые: их сбрасывают на диск до перестановки ссылки. Объект, который
// уже есть (в том числе упакованный), второй раз не пишется.
type objWriter struct {
	repo  *git.Repository
	fresh []plumbing.Hash
}

func (w *objWriter) put(obj plumbing.EncodedObject) (plumbing.Hash, error) {
	if h := obj.Hash(); w.repo.Storer.HasEncodedObject(h) == nil {
		return h, nil
	}
	h, err := w.repo.Storer.SetEncodedObject(obj)
	if err == nil {
		w.fresh = append(w.fresh, h)
	}
	return h, err
}

// BuildCommit записывает объекты коммита поверх parent, не трогая ссылки: так серверные
// записи сначала проверяются валидатором, и только потом переставляют main. Новые объекты
// к возврату уже на диске (fsync).
func BuildCommit(repo *git.Repository, parent plumbing.Hash, changes map[string][]byte, author, committer object.Signature, message string) (plumbing.Hash, error) {
	syncPacks(repo)
	ow := &objWriter{repo: repo}
	var base *object.Tree
	if !parent.IsZero() {
		t, err := TreeOf(repo, parent)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		base = t
	}
	files := map[string]*treeEntry{}
	for path, content := range changes {
		if content == nil {
			files[path] = nil
			continue
		}
		h, err := writeBlob(ow, content)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		files[path] = &treeEntry{hash: h, mode: filemode.Regular}
	}
	treeHash, _, err := updateTree(ow, base, files)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	if author.When.IsZero() {
		author.When = time.Now()
	}
	if committer.When.IsZero() {
		committer.When = author.When
	}
	c := &object.Commit{Author: author, Committer: committer, Message: message, TreeHash: treeHash}
	if !parent.IsZero() {
		c.ParentHashes = []plumbing.Hash{parent}
	}
	obj := repo.Storer.NewEncodedObject()
	if err := c.Encode(obj); err != nil {
		return plumbing.ZeroHash, err
	}
	h, err := ow.put(obj)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	return h, syncObjects(repo, ow.fresh)
}

func writeBlob(ow *objWriter, content []byte) (plumbing.Hash, error) {
	obj := ow.repo.Storer.NewEncodedObject()
	obj.SetType(plumbing.BlobObject)
	w, err := obj.Writer()
	if err != nil {
		return plumbing.ZeroHash, err
	}
	if _, err := w.Write(content); err != nil {
		return plumbing.ZeroHash, err
	}
	if err := w.Close(); err != nil {
		return plumbing.ZeroHash, err
	}
	return ow.put(obj)
}

// updateTree записывает дерево base с изменениями files (путь внутри каталога → файл; nil — удалить) и возвращает
// его хеш и число элементов. Читаются и переписываются только каталоги на пути изменений: цена письма не зависит
// от того, сколько писем в хабе уже есть. Опустевший каталог исчезает, как в git.
func updateTree(ow *objWriter, base *object.Tree, files map[string]*treeEntry) (plumbing.Hash, int, error) {
	entries := map[string]object.TreeEntry{}
	if base != nil {
		for _, e := range base.Entries {
			entries[e.Name] = e
		}
	}
	sub := map[string]map[string]*treeEntry{}
	for path, f := range files {
		dir, rest, nested := strings.Cut(path, "/")
		if nested {
			if sub[dir] == nil {
				sub[dir] = map[string]*treeEntry{}
			}
			sub[dir][rest] = f
			continue
		}
		if f == nil {
			delete(entries, path)
			continue
		}
		mode := f.mode
		if old, ok := entries[path]; ok {
			if old.Mode == filemode.Dir {
				return plumbing.ZeroHash, 0, fmt.Errorf("%s — каталог, а не файл", path)
			}
		}
		entries[path] = object.TreeEntry{Name: path, Mode: mode, Hash: f.hash}
	}
	for dir, inner := range sub {
		var t *object.Tree
		if old, ok := entries[dir]; ok {
			if old.Mode != filemode.Dir {
				return plumbing.ZeroHash, 0, fmt.Errorf("%s — файл, а не каталог", dir)
			}
			var err error
			if t, err = object.GetTree(ow.repo.Storer, old.Hash); err != nil {
				return plumbing.ZeroHash, 0, fmt.Errorf("каталог %s: %w", dir, err)
			}
		}
		h, n, err := updateTree(ow, t, inner)
		if err != nil {
			return plumbing.ZeroHash, 0, err
		}
		if n == 0 {
			delete(entries, dir)
			continue
		}
		entries[dir] = object.TreeEntry{Name: dir, Mode: filemode.Dir, Hash: h}
	}
	t := &object.Tree{Entries: make([]object.TreeEntry, 0, len(entries))}
	for _, e := range entries {
		t.Entries = append(t.Entries, e)
	}
	key := func(e object.TreeEntry) string { // порядок git: имена каталогов сравниваются с добавленным "/"
		if e.Mode == filemode.Dir {
			return e.Name + "/"
		}
		return e.Name
	}
	sort.Slice(t.Entries, func(a, b int) bool { return key(t.Entries[a]) < key(t.Entries[b]) })
	obj := ow.repo.Storer.NewEncodedObject()
	if err := t.Encode(obj); err != nil {
		return plumbing.ZeroHash, 0, err
	}
	h, err := ow.put(obj)
	return h, len(t.Entries), err
}
