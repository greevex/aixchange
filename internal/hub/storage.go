package hub

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

// hubStorage — файловое хранилище хаба, которое переживает упаковку (repack.go) и удаление письма. go-git
// запоминает список pack при первом чтении, а файл pack открывает на каждом объекте заново: хаб, открытый до
// упаковки, искал бы объекты в удалённых файлах и не знал бы о новом pack. Здесь неудачное чтение сверяет список
// pack с диском и, если он изменился, повторяется — так же поступает git.
//
// Объекты читаются через снимок packView. Один открытый хаб читают сразу несколько горутин (packfile.Encoder при
// git clone), поэтому загруженный снимок не меняется: вместо него ставится новый.
type hubStorage struct {
	*filesystem.Storage // ссылки, запись, обслуживание
	mu                  sync.Mutex
	cur                 atomic.Pointer[packView]
}

// packView — хранилище go-git с уже загруженными индексами и список pack, по которому они загружены.
type packView struct {
	*filesystem.Storage
	packs []plumbing.Hash
	err   error // не все индексы прочитались (диск, дескрипторы): снимок неполный
}

func newHubStorage(st *filesystem.Storage) *hubStorage {
	return &hubStorage{Storage: filesystem.NewStorage(hubFS{st.Filesystem()}, cache.NewObjectLRUDefault())}
}

// hubFS — каталог хаба, из которого во время чтения могут удалять файлы. go-billy читает каталог и затем делает stat
// каждой записи: исчезла хоть одна — весь список теряется с ошибкой «нет файла», а go-git понимает её как «каталога
// нет» и молча считает, что в хабе нет ни одного pack (или ссылки). Здесь исчезнувшая запись просто пропускается.
type hubFS struct{ billy.Filesystem }

func (f hubFS) ReadDir(path string) ([]os.FileInfo, error) {
	ents, err := os.ReadDir(filepath.Join(f.Root(), path))
	if err != nil {
		return nil, err
	}
	infos := make([]os.FileInfo, 0, len(ents))
	for _, e := range ents {
		fi, err := e.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		infos = append(infos, fi)
	}
	return infos, nil
}

func (f hubFS) Capabilities() billy.Capability { return billy.Capabilities(f.Filesystem) }

// Chmod нужен go-git: записанный объект и pack он делает файлами только для чтения.
func (f hubFS) Chmod(name string, mode os.FileMode) error {
	if c, ok := f.Filesystem.(billy.Chmod); ok {
		return c.Chmod(name, mode)
	}
	return nil
}

// load читает индексы всех pack в новый снимок. Листинг каталога не атомарен: прочитанный посреди подмены, он может
// не увидеть ни прежнего pack, ни нового. Поэтому снимок берётся, только если до и после загрузки список один. Индекс не
// прочитался, хотя список не менялся, — снимок неполный: его ошибка идёт в ответ, а следующее неудачное чтение
// загружает индексы заново.
func (s *hubStorage) load() *packView {
	var v *packView
	for i := 0; i < 5; i++ {
		before, _ := s.Storage.ObjectPacks()
		st := filesystem.NewStorage(s.Storage.Filesystem(), cache.NewObjectLRUDefault())
		err := st.HasEncodedObject(plumbing.ZeroHash) // такого объекта нет: go-git просмотрит все idx
		after, _ := s.Storage.ObjectPacks()
		if errors.Is(err, plumbing.ErrObjectNotFound) {
			err = nil
		}
		v = &packView{st, after, err}
		if slices.Equal(before, after) { // имена идут по порядку
			break
		}
	}
	return v
}

func (s *hubStorage) view() *packView {
	if v := s.cur.Load(); v != nil {
		return v
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur.Load() == nil {
		s.cur.Store(s.load())
	}
	return s.cur.Load()
}

// refresh — снимок новее old; nil — список pack на диске тот же, перечитывать нечего.
func (s *hubStorage) refresh(old *packView) *packView {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v := s.cur.Load(); v != old { // уже обновила другая горутина
		return v
	}
	if now, err := s.Storage.ObjectPacks(); err != nil || old.err == nil && slices.Equal(now, old.packs) {
		return nil
	}
	v := s.load()
	s.cur.Store(v)
	return v
}

// retry выполняет чтение и повторяет его, пока неудача совпадает с переменой списка pack. Перемена — это
// завершённая упаковка или удаление письма, поэтому нескольких повторов хватает с запасом.
func (s *hubStorage) retry(read func(*filesystem.Storage) error) error {
	v := s.view()
	err := read(v.Storage)
	for i := 0; i < 3 && err != nil; i++ {
		if v = s.refresh(v); v == nil {
			break
		}
		err = read(v.Storage)
	}
	if v = s.cur.Load(); v.err != nil && errors.Is(err, plumbing.ErrObjectNotFound) {
		return fmt.Errorf("индексы pack прочитаны не все: %w", v.err) // объект, может быть, есть
	}
	return err
}

func (s *hubStorage) EncodedObject(t plumbing.ObjectType, h plumbing.Hash) (plumbing.EncodedObject, error) {
	var obj plumbing.EncodedObject
	err := s.retry(func(st *filesystem.Storage) (err error) {
		obj, err = st.EncodedObject(t, h)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &lazyObject{EncodedObject: obj, s: s, t: t}, nil
}

// DeltaObject читает объект для packfile.Encoder: дельту — как она лежит в pack.
func (s *hubStorage) DeltaObject(t plumbing.ObjectType, h plumbing.Hash) (plumbing.EncodedObject, error) {
	var obj plumbing.EncodedObject
	err := s.retry(func(st *filesystem.Storage) (err error) {
		obj, err = st.DeltaObject(t, h)
		return err
	})
	if err != nil {
		return nil, err
	}
	if _, delta := obj.(plumbing.DeltaObject); delta { // содержимое дельты уже в памяти
		return obj, nil
	}
	return &lazyObject{EncodedObject: obj, s: s, t: t}, nil
}

func (s *hubStorage) EncodedObjectSize(h plumbing.Hash) (int64, error) {
	var n int64
	err := s.retry(func(st *filesystem.Storage) (err error) {
		n, err = st.EncodedObjectSize(h)
		return err
	})
	return n, err
}

func (s *hubStorage) HasEncodedObject(h plumbing.Hash) error {
	return s.retry(func(st *filesystem.Storage) error { return st.HasEncodedObject(h) })
}

// lazyObject — объект, содержимое которого go-git может читать из файла pack позже, чем нашёл сам объект. Файл за
// это время могли удалить: тогда объект ищется заново.
type lazyObject struct {
	plumbing.EncodedObject
	s *hubStorage
	t plumbing.ObjectType
}

func (o *lazyObject) Reader() (io.ReadCloser, error) {
	r, err := o.EncodedObject.Reader()
	if err == nil {
		return r, nil
	}
	err = o.s.retry(func(st *filesystem.Storage) error {
		obj, err := st.EncodedObject(o.t, o.Hash())
		if err != nil {
			return err
		}
		r, err = obj.Reader()
		return err
	})
	return r, err
}

// fsStorage — файловое хранилище хаба (false — хранилище в памяти, тесты).
func fsStorage(repo *git.Repository) (*filesystem.Storage, bool) {
	switch st := repo.Storer.(type) {
	case *hubStorage:
		return st.Storage, true
	case *filesystem.Storage:
		return st, true
	}
	return nil, false
}

// syncPacks сверяет список pack открытого хаба с диском. Вызывается под Lock перед записью объектов: objWriter
// не пишет объект, который уже есть, а pack, где он был при открытии хаба, упаковка могла удалить.
func syncPacks(repo *git.Repository) {
	if st, ok := repo.Storer.(*hubStorage); ok {
		st.refresh(st.view())
	}
}
