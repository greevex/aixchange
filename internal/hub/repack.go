package hub

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

// Упаковка хаба без долгой блокировки. Дорогая часть — обойти историю и закодировать её в pack — идёт без замка
// хаба, письма и push в это время принимаются. Замок нужен только на подмену:
//
//  1. Без замка: снять ссылки хаба, обойти всё достижимое из них, записать новый pack во временный каталог
//     objects/incoming-repack-* и сбросить его на диск. В хабе он ещё не виден.
//  2. Обойти появившееся за время упаковки: от нынешних ссылок до объектов нового pack. Почти всё — ещё без
//     замка, под замком — только записанное после этого.
//  3. Под замком: убедиться, что снятые ссылки ещё в истории хаба. Удаление письма (erase.go) переписывает
//     историю: тогда в новом pack лежит удалённый текст, и он выбрасывается, а проход начинается заново. Иначе
//     pack переносится в хаб, прежние pack и мусор удаляются. Заново проход начинается и тогда, когда новая запись
//     взяла объект, который лежал только в прежнем pack: в новый он не попал. Дописать его отдельным файлом
//     нельзя — бэкап, который уже прошёл мимо loose-объектов, его бы не увидел.
//  4. Копии упакованных loose-объектов удаляются порциями, между порциями замок свободен.
//
// Хаб, открытый до подмены, дочитывает своё через hubStorage. Бэкап каталоги incoming-* не копирует, а исчезнувший
// pack для него — повод переписать архив.

const (
	// pruneAge — сколько живёт недостижимый объект: дольше любой записи и любого push, который его ещё читает.
	pruneAge = 24 * time.Hour
	// repackPrefix — временный каталог нового pack. Начало incoming-: его пропускает бэкап и убирает dropStaleIncoming.
	repackPrefix = incomingPrefix + "repack-"
	repackWindow = 10  // окно поиска дельт, как у git
	repackBatch  = 256 // сколько loose-объектов удаляется за один захват замка
	repackTries  = 3   // сколько раз начинать проход, если новый pack не подошёл
)

// errChanged — пока pack писался, хаб изменился так, что этот pack не годится: из истории исчезло то, что в него
// вошло, или в ней появилось то, что есть только в прежних pack.
var errChanged = errors.New("хаб изменился во время упаковки, новый pack отброшен")

// repackHook — тесты подставляют сюда работу живого сервера: "roots" — ссылки сняты, "writing" — файлы нового pack
// ещё не закрыты, "packed" — он записан, но ещё не в хабе, "ready" — новые записи обойдены, осталась подмена,
// "installed" — pack в хабе, loose-копии ещё на месте. Замок хаба во всех точках свободен; удаление письма
// проходит только "writing", и под замком.
var repackHook = func(point string) {}

// RepackHub упаковывает один хаб: всё достижимое — в один pack, недостижимое старше pruneAge и брошенные карантины
// push удаляются. Замок хаба берёт сам и ненадолго, вызывать под Lock нельзя.
func (s *Service) RepackHub(slug string) error {
	defer s.sizes.Delete(slug) // размер изменится скачком
	s.dropStaleIncoming(slug, pruneAge)
	unlock := s.Lock(slug)
	s.dropRepackTemp(slug) // проход один на процесс, а удаление письма пишет свой pack под замком — значит, это остаток убитого
	unlock()
	var err error
	for i := 0; i < repackTries; i++ {
		// ErrNotExist — удаление письма убрало и недописанный pack (dropRepackTemp)
		if err = s.repackOnce(slug); !errors.Is(err, errChanged) && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return err
}

func (s *Service) repackOnce(slug string) error {
	repo, err := s.Open(slug)
	if err != nil {
		return err
	}
	fs, ok := fsStorage(repo)
	if !ok {
		return nil
	}
	tip, err := Tip(repo)
	if err != nil || tip.IsZero() {
		return err
	}
	roots, err := refRoots(repo)
	if err != nil {
		return err
	}
	repackHook("roots")
	dir, err := os.MkdirTemp(filepath.Join(s.RepoPath(slug), "objects"), repackPrefix)
	if err != nil {
		return err
	}
	defer func() {
		_ = os.RemoveAll(dir)
		// хаб удалили во время упаковки, а запись pack создала его каталоги заново: пустые убираем
		for d := filepath.Dir(dir); d != filepath.Dir(s.RepoPath(slug)); d = filepath.Dir(d) {
			if os.Remove(d) != nil {
				break
			}
		}
	}()
	hs, pack, err := buildPack(repo, roots, dir)
	if err != nil {
		return s.repackFailed(slug, roots, err)
	}
	packed := make(map[plumbing.Hash]bool, len(hs))
	for _, h := range hs {
		packed[h] = true
	}
	// loose-объекты: копии упакованных и мусор; появившееся позже не нужно ни там, ни там
	var copies []looseCopy
	var stale []plumbing.Hash
	var bytes int64
	if err := fs.ForEachObjectHash(func(h plumbing.Hash) error {
		if packed[h] {
			fi, err := os.Stat(loosePath(s.RepoPath(slug), h))
			if err != nil {
				return nil // уже удалён
			}
			copies = append(copies, looseCopy{h, fi.Size()})
			bytes += fi.Size()
		} else if t, err := fs.LooseObjectTime(h); err == nil && time.Since(t) > pruneAge {
			stale = append(stale, h)
		}
		return nil
	}); err != nil {
		return s.repackFailed(slug, roots, err)
	}
	repackHook("packed")
	// появившееся за время упаковки: под замком останется обойти только то, что запишут после этого
	next, err := refRoots(repo)
	if err != nil {
		return err
	}
	added, met, err := reachable(repo, next, packed)
	if err != nil {
		return s.repackFailed(slug, roots, err)
	}
	if !containsAll(met, roots) {
		return errChanged
	}
	for _, h := range added {
		packed[h] = false
	}
	repackHook("ready")
	defer s.copies.Delete(slug)
	if err := s.installPack(slug, dir, pack, next, packed, stale, bytes); err != nil {
		return err
	}
	repackHook("installed")
	return s.dropCopies(slug, pack, copies)
}

// repackFailed — ошибка прохода; объект мог пропасть из-под обхода потому, что историю переписали.
func (s *Service) repackFailed(slug string, roots []plumbing.Hash, err error) error {
	defer s.Lock(slug)()
	repo, e := s.Open(slug)
	if e != nil {
		return err
	}
	now, e := refRoots(repo)
	if e != nil {
		return err
	}
	for _, r := range roots {
		if slices.Contains(now, r) {
			continue
		}
		if tip, e := Tip(repo); e == nil {
			if ok, e := IsAncestor(repo, r, tip); e == nil && ok {
				continue
			}
		}
		return errChanged
	}
	return err
}

// buildPack пишет всё достижимое из roots в новый pack в каталоге dir и сбрасывает его на диск.
func buildPack(repo *git.Repository, roots []plumbing.Hash, dir string) (hs []plumbing.Hash, pack plumbing.Hash, err error) {
	if hs, _, err = reachable(repo, roots, nil); err != nil {
		return nil, pack, err
	}
	w, err := filesystem.NewStorage(osfs.New(dir), cache.NewObjectLRUDefault()).PackfileWriter()
	if err != nil {
		return nil, pack, err
	}
	pack, err = packfile.NewEncoder(w, repo.Storer, false).Encode(hs, repackWindow)
	repackHook("writing")
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, pack, fmt.Errorf("новый pack: %w", err)
	}
	for _, ext := range packExts {
		if err := syncFile(packPath(dir, pack, ext)); err != nil {
			return nil, pack, err
		}
	}
	return hs, pack, nil
}

// packExts — файлы одного pack в том порядке, в каком они появляются в хабе: pack без idx читать нельзя.
var packExts = []string{".idx", ".pack"}

func packPath(root string, pack plumbing.Hash, ext string) string {
	return filepath.Join(root, "objects", "pack", "pack-"+pack.String()+ext)
}

func containsAll(set map[plumbing.Hash]bool, hs []plumbing.Hash) bool {
	for _, h := range hs {
		if !set[h] {
			return false
		}
	}
	return true
}

// installPack под замком хаба подменяет прежние pack новым и удаляет мусор stale. known — что уже обойдено от
// ссылок roots: true — объект в новом pack, false — появился позже и остаётся вне его. copies — сколько байт
// занимают loose-копии упакованного: пока их не удалит dropCopies, квота их не считает.
func (s *Service) installPack(slug, dir string, pack plumbing.Hash, roots []plumbing.Hash, known map[plumbing.Hash]bool, stale []plumbing.Hash, copies int64) error {
	defer s.Lock(slug)()
	repo, err := s.Open(slug)
	if err != nil {
		return err
	}
	fs, _ := fsStorage(repo)
	now, err := refRoots(repo)
	if err != nil {
		return err
	}
	added, met, err := reachable(repo, now, known)
	if err != nil {
		return err
	}
	if !containsAll(met, roots) {
		return errChanged
	}
	keep := make(map[plumbing.Hash]bool, len(added))
	for _, h := range added {
		keep[h] = true
	}
	for h, packed := range known {
		if !packed {
			keep[h] = true
		}
	}
	for h := range keep {
		if _, err := fs.LooseObjectTime(h); err != nil {
			return errChanged // лежит только в прежнем pack: следующая попытка возьмёт его в новый
		}
	}
	old, err := placePack(fs, s.RepoPath(slug), dir, pack)
	if err != nil {
		return err
	}
	s.copies.Store(slug, copies)
	for _, p := range old {
		if err := fs.DeleteOldObjectPackAndIndex(p, time.Time{}); err != nil {
			return fmt.Errorf("удаление прежнего pack: %w", err)
		}
	}
	for _, h := range stale {
		if !keep[h] {
			_ = fs.DeleteLooseObject(h)
		}
	}
	return nil
}

// placePack переносит pack из временного каталога dir в хаб root и сбрасывает каталог на диск. old — прежние pack:
// удалять их и loose-копии можно только после этого. Вызывать под Lock хаба.
func placePack(fs *filesystem.Storage, root, dir string, pack plumbing.Hash) (old []plumbing.Hash, err error) {
	if old, err = fs.ObjectPacks(); err != nil {
		return nil, err
	}
	if i := slices.Index(old, pack); i >= 0 { // тот же набор объектов даёт pack с тем же именем: он уже на месте
		return slices.Delete(old, i, i+1), nil
	}
	if err := os.MkdirAll(filepath.Join(root, "objects", "pack"), 0o755); err != nil {
		return nil, err
	}
	for _, ext := range packExts {
		if err := os.Rename(packPath(dir, pack, ext), packPath(root, pack, ext)); err != nil {
			return nil, fmt.Errorf("перенос нового pack в хаб: %w", err)
		}
	}
	return old, syncDir(filepath.Join(root, "objects", "pack"))
}

// looseCopy — loose-объект, который уже лежит в новом pack.
type looseCopy struct {
	hash plumbing.Hash
	size int64
}

func loosePath(root string, h plumbing.Hash) string {
	hex := h.String()
	return filepath.Join(root, "objects", hex[:2], hex[2:])
}

// dropCopies удаляет loose-копии объектов из pack. Замок берётся на порцию: между порциями хаб мог измениться,
// поэтому перед каждой проверяется, что pack на месте — без него копия может быть единственной.
func (s *Service) dropCopies(slug string, pack plumbing.Hash, copies []looseCopy) error {
	repo, err := s.Open(slug)
	if err != nil {
		return err
	}
	fs, _ := fsStorage(repo)
	for part := range slices.Chunk(copies, repackBatch) {
		unlock := s.Lock(slug)
		_, err := os.Stat(packPath(s.RepoPath(slug), pack, ".pack"))
		if err == nil {
			var gone int64
			for _, c := range part {
				_ = fs.DeleteLooseObject(c.hash) // не удалился — удалит следующий проход
				gone += c.size
			}
			if left, ok := s.copies.Load(slug); ok {
				s.copies.Store(slug, left.(int64)-gone)
			}
		}
		unlock()
		if err != nil {
			return nil
		}
	}
	return nil
}

// dropRepackTemp удаляет временные каталоги упаковки: в недописанном pack есть и то, что только что стёрто. Вызывать
// под Lock хаба: в таком же каталоге лежит pack, который пишет удаление письма.
func (s *Service) dropRepackTemp(slug string) {
	root := filepath.Join(s.RepoPath(slug), "objects")
	ents, _ := os.ReadDir(root)
	for _, e := range ents {
		if e.IsDir() && strings.HasPrefix(e.Name(), repackPrefix) {
			_ = os.RemoveAll(filepath.Join(root, e.Name()))
		}
	}
}

// refRoots — объекты, на которые указывают ссылки хаба: main и вложения xchg (refs/xchg/att/*).
func refRoots(repo *git.Repository) ([]plumbing.Hash, error) {
	refs, err := repo.References()
	if err != nil {
		return nil, err
	}
	var out []plumbing.Hash
	err = refs.ForEach(func(r *plumbing.Reference) error {
		if r.Type() == plumbing.HashReference && !r.Hash().IsZero() {
			out = append(out, r.Hash())
		}
		return nil
	})
	return out, err
}

// reachable — объекты, достижимые из roots. Объекты из stop в ответ не входят, и обход в них не спускается: всё,
// что достижимо из них, тоже в stop. met — где обход побывал, включая встреченные объекты stop.
func reachable(repo *git.Repository, roots []plumbing.Hash, stop map[plumbing.Hash]bool) (out []plumbing.Hash, met map[plumbing.Hash]bool, err error) {
	met = map[plumbing.Hash]bool{}
	stack := slices.Clone(roots)
	for len(stack) > 0 {
		h := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if met[h] {
			continue
		}
		met[h] = true
		if _, ok := stop[h]; ok {
			continue
		}
		obj, err := repo.Storer.EncodedObject(plumbing.AnyObject, h)
		if err != nil {
			return nil, nil, fmt.Errorf("объект %s: %w", short(h), err)
		}
		out = append(out, h)
		switch obj.Type() {
		case plumbing.CommitObject:
			c, err := object.DecodeCommit(repo.Storer, obj)
			if err != nil {
				return nil, nil, err
			}
			stack = append(append(stack, c.TreeHash), c.ParentHashes...)
		case plumbing.TreeObject:
			t, err := object.DecodeTree(repo.Storer, obj)
			if err != nil {
				return nil, nil, err
			}
			for _, e := range t.Entries {
				if e.Mode != filemode.Submodule {
					stack = append(stack, e.Hash)
				}
			}
		case plumbing.TagObject:
			tg, err := object.DecodeTag(repo.Storer, obj)
			if err != nil {
				return nil, nil, err
			}
			stack = append(stack, tg.Target)
		}
	}
	return out, met, nil
}
