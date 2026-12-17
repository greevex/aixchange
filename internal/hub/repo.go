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
	return git.PlainOpen(path)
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

// Changes — изменения между двумя деревьями с точным (по хешу) распознаванием переименований.
func Changes(ctx context.Context, from, to *object.Tree) ([]Change, error) {
	chs, err := object.DiffTreeWithOptions(ctx, from, to, &object.DiffTreeOptions{DetectRenames: true, RenameScore: 100})
	if err != nil {
		return nil, err
	}
	var out []Change
	for _, c := range chs {
		fromEmpty, toEmpty := c.From.Name == "", c.To.Name == ""
		switch {
		case fromEmpty && !toEmpty:
			out = append(out, Change{Action: Insert, Path: c.To.Name, Hash: c.To.TreeEntry.Hash})
		case !fromEmpty && toEmpty:
			out = append(out, Change{Action: Delete, Path: c.From.Name, OldPath: c.From.Name, OldHash: c.From.TreeEntry.Hash})
		case c.From.Name != c.To.Name:
			out = append(out, Change{Action: Rename, Path: c.To.Name, OldPath: c.From.Name, Hash: c.To.TreeEntry.Hash, OldHash: c.From.TreeEntry.Hash})
		default:
			out = append(out, Change{Action: Modify, Path: c.To.Name, OldPath: c.From.Name, Hash: c.To.TreeEntry.Hash, OldHash: c.From.TreeEntry.Hash})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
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
	st, ok := repo.Storer.(*filesystem.Storage)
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
	st, ok := repo.Storer.(*filesystem.Storage)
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
	ow := &objWriter{repo: repo}
	files := map[string]treeEntry{}
	if !parent.IsZero() {
		tree, err := TreeOf(repo, parent)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		err = tree.Files().ForEach(func(f *object.File) error {
			files[f.Name] = treeEntry{hash: f.Hash, mode: f.Mode}
			return nil
		})
		if err != nil {
			return plumbing.ZeroHash, err
		}
	}
	for path, content := range changes {
		if content == nil {
			delete(files, path)
			continue
		}
		h, err := writeBlob(ow, content)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		files[path] = treeEntry{hash: h, mode: filemode.Regular}
	}
	treeHash, err := writeTree(ow, "", files)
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

// writeTree рекурсивно записывает дерево для файлов с префиксом prefix ("" — корень).
func writeTree(ow *objWriter, prefix string, files map[string]treeEntry) (plumbing.Hash, error) {
	type ent struct {
		name  string
		isDir bool
		hash  plumbing.Hash
		mode  filemode.FileMode
	}
	children := map[string]bool{}
	var entries []ent
	sub := map[string]map[string]treeEntry{}
	for path, e := range files {
		if !strings.HasPrefix(path, prefix) {
			continue
		}
		rest := strings.TrimPrefix(path, prefix)
		if i := strings.Index(rest, "/"); i >= 0 {
			dir := rest[:i]
			if sub[dir] == nil {
				sub[dir] = map[string]treeEntry{}
			}
			sub[dir][path] = e
			continue
		}
		if children[rest] {
			continue
		}
		children[rest] = true
		entries = append(entries, ent{name: rest, hash: e.hash, mode: e.mode})
	}
	for dir, sf := range sub {
		h, err := writeTree(ow, prefix+dir+"/", sf)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		entries = append(entries, ent{name: dir, isDir: true, hash: h, mode: filemode.Dir})
	}
	// порядок git: имена каталогов сравниваются с добавленным "/"
	sort.Slice(entries, func(i, j int) bool {
		a, b := entries[i].name, entries[j].name
		if entries[i].isDir {
			a += "/"
		}
		if entries[j].isDir {
			b += "/"
		}
		return a < b
	})
	t := &object.Tree{}
	for _, e := range entries {
		t.Entries = append(t.Entries, object.TreeEntry{Name: e.name, Mode: e.mode, Hash: e.hash})
	}
	obj := ow.repo.Storer.NewEncodedObject()
	if err := t.Encode(obj); err != nil {
		return plumbing.ZeroHash, err
	}
	return ow.put(obj)
}
