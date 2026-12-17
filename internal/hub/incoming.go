package hub

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/storage"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

// Карантин push. Объекты присланного pack распаковываются не в хаб, а в отдельный каталог внутри его
// репозитория (objects/incoming-*: go-git, как и git, видит в objects/ только каталоги из двух hex-символов),
// и переносятся в хаб только после проверки целостности и правил. Отклонённый или оборванный push не оставляет
// в хабе ничего: ни недостижимых объектов, которые раньше копились навсегда и съедали квоту, ни мусора для
// upload-pack. Пока push проверяется, объекты читаются через overlay: сначала карантин, потом хаб (thin-pack
// опирается на объекты хаба).

// ErrMoved — гонка: ветка ушла вперёд, пока push принимался. Это не отказ правил: клиент делает
// pull --rebase и повторяет (xchg — сам), поэтому в ответе git нет префикса «xchg:».
var ErrMoved = errors.New("ветка main ушла вперёд: git pull --rebase и повтори (xchg sync)")

const incomingPrefix = "incoming-"

// Incoming — объекты одного push в карантине. Закрыть (Close) обязательно: каталог удаляется со всем,
// что не перенесено в хаб.
type Incoming struct {
	svc  *Service
	slug string
	dir  string
	tmp  *filesystem.Storage
	main *git.Repository // хаб; под Lock открывается заново (refresh)
	repo *git.Repository // overlay: объекты карантина и хаба, ссылки хаба
}

// NewIncoming заводит карантин для push в хаб slug. Блокировка хаба не нужна.
func (s *Service) NewIncoming(slug string) (*Incoming, error) {
	main, err := s.Open(slug)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(filepath.Join(s.RepoPath(slug), "objects"), incomingPrefix)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(dir, "objects", "pack"), 0o755); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	in := &Incoming{svc: s, slug: slug, dir: dir, tmp: filesystem.NewStorage(osfs.New(dir), cache.NewObjectLRUDefault())}
	if err := in.bind(main); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return in, nil
}

func (in *Incoming) bind(main *git.Repository) error {
	repo, err := git.Open(&overlay{Storer: main.Storer, tmp: in.tmp}, nil)
	if err != nil {
		return err
	}
	in.main, in.repo = main, repo
	return nil
}

// refresh открывает хаб заново (под Lock): пока pack принимался, repack мог переложить объекты хаба.
func (in *Incoming) refresh() error {
	main, err := in.svc.Open(in.slug)
	if err != nil {
		return err
	}
	return in.bind(main)
}

// Dir — каталог карантина: временные файлы распаковки кладутся сюда и уходят вместе с ним.
func (in *Incoming) Dir() string { return in.dir }

// Storer — куда распаковывать pack: пишет в карантин, читает из карантина и хаба.
func (in *Incoming) Storer() storer.EncodedObjectStorer { return in.repo.Storer }

// Repo — репозиторий-overlay: объекты карантина поверх хаба, ссылки хаба.
func (in *Incoming) Repo() *git.Repository { return in.repo }

// Close удаляет карантин.
func (in *Incoming) Close() error { return os.RemoveAll(in.dir) }

// promote переносит объекты objs из карантина в хаб: файл объекта сбрасывается на диск (fsync) и
// переименовывается в objects/ хаба (тот же том — rename атомарен), затем fsync каталогов. Объекты, которых
// в карантине нет (уже были в хабе: база thin-pack, неизменённое), пропускаются. Только после этого
// переставляется ссылка: после сбоя питания она не укажет на объекты, которых нет на диске.
func (in *Incoming) promote(objs []plumbing.Hash) error {
	root := filepath.Join(in.svc.RepoPath(in.slug), "objects")
	dirs := map[string]bool{}
	for _, h := range objs {
		hex := h.String()
		src := filepath.Join(in.dir, "objects", hex[:2], hex[2:])
		if _, err := os.Lstat(src); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if in.main.Storer.HasEncodedObject(h) == nil {
			continue
		}
		if err := syncFile(src); err != nil {
			return err
		}
		d := filepath.Join(root, hex[:2])
		if _, err := os.Stat(d); errors.Is(err, fs.ErrNotExist) {
			if err := os.Mkdir(d, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
			dirs[root] = true
		}
		if err := os.Rename(src, filepath.Join(d, hex[2:])); err != nil {
			return fmt.Errorf("перенос объекта %s в хаб: %w", short(h), err)
		}
		dirs[d] = true
	}
	for d := range dirs {
		if err := syncDir(d); err != nil {
			return err
		}
	}
	return nil
}

// dropStaleIncoming удаляет брошенные карантины (процесс упал посреди push): старше age.
func (s *Service) dropStaleIncoming(slug string, age time.Duration) {
	root := filepath.Join(s.RepoPath(slug), "objects")
	ents, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range ents {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), incomingPrefix) {
			continue
		}
		if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > age {
			_ = os.RemoveAll(filepath.Join(root, e.Name()))
		}
	}
}

// overlay — хранилище для проверки push: объекты пишутся в карантин, читаются из карантина, потом из хаба;
// ссылки, конфиг и остальное — хаба. Хаб встроен интерфейсом, а не типом: наружу не торчат методы
// файлового хранилища (PackfileWriter, удаление loose-объектов), которые обошли бы карантин.
type overlay struct {
	storage.Storer
	tmp *filesystem.Storage
}

func (o *overlay) NewEncodedObject() plumbing.EncodedObject { return o.tmp.NewEncodedObject() }

func (o *overlay) SetEncodedObject(obj plumbing.EncodedObject) (plumbing.Hash, error) {
	return o.tmp.SetEncodedObject(obj)
}

func (o *overlay) EncodedObject(t plumbing.ObjectType, h plumbing.Hash) (plumbing.EncodedObject, error) {
	obj, err := o.tmp.EncodedObject(t, h)
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		return o.Storer.EncodedObject(t, h)
	}
	return obj, err
}

func (o *overlay) HasEncodedObject(h plumbing.Hash) error {
	if o.tmp.HasEncodedObject(h) == nil {
		return nil
	}
	return o.Storer.HasEncodedObject(h)
}

func (o *overlay) EncodedObjectSize(h plumbing.Hash) (int64, error) {
	n, err := o.tmp.EncodedObjectSize(h)
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		return o.Storer.EncodedObjectSize(h)
	}
	return n, err
}

func (o *overlay) IterEncodedObjects(t plumbing.ObjectType) (storer.EncodedObjectIter, error) {
	a, err := o.tmp.IterEncodedObjects(t)
	if err != nil {
		return nil, err
	}
	b, err := o.Storer.IterEncodedObjects(t)
	if err != nil {
		a.Close()
		return nil, err
	}
	return storer.NewMultiEncodedObjectIter([]storer.EncodedObjectIter{a, b}), nil
}

func (o *overlay) AddAlternate(string) error {
	return errors.New("карантин push: alternates не поддерживаются")
}
