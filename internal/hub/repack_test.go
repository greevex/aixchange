package hub

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// onRepack подставляет работу живого сервера в точку упаковки point (один раз).
func onRepack(t *testing.T, point string, f func()) {
	t.Helper()
	done := false
	repackHook = func(p string) {
		if p == point && !done {
			done = true
			f()
		}
	}
	t.Cleanup(func() {
		repackHook = func(string) {}
		if !done {
			t.Errorf("упаковка не дошла до точки %q", point)
		}
	})
}

func mustNote(t *testing.T, s *Service, slug string) string {
	t.Helper()
	file, err := sendNote(t, s, Identity{Handle: "alice", Kind: "device", Role: "owner"}, slug)
	if err != nil {
		t.Fatal(err)
	}
	return file
}

// commitFile — запись в хаб через уже открытый repo, как её делает сервис: под замком, коммит поверх main.
func commitFile(t *testing.T, s *Service, repo *git.Repository, path, content string) {
	t.Helper()
	defer s.Lock("work")()
	tip, err := Tip(repo)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Commit(repo, tip, map[string][]byte{path: []byte(content)}, sig(), sig(), "w"); err != nil {
		t.Fatal(err)
	}
}

// push — письмо через карантин, как его принимает git-сервер.
func push(t *testing.T, s *Service, name string) {
	t.Helper()
	in, err := s.NewIncoming("work")
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	tip, err := Tip(in.Repo())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	text := Render([][2]string{{"from", "alice"}, {"to", "alice"}, {"kind", "note"}, {"date", now.UTC().Format(time.RFC3339)}}, "# Push\n\nтекст\n")
	who := object.Signature{Name: "alice", Email: "a@x", When: now}
	c, err := BuildCommit(in.Repo(), tip, map[string][]byte{"people/alice/" + now.Format("20060102-150405") + "_alice_" + name + ".md": []byte(text)}, who, who, "письмо")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Lock("work")()
	if _, err := s.Receive(context.Background(), "work", in, tip, c, Identity{Handle: "alice", Kind: "device", Role: "owner"}); err != nil {
		t.Fatal(err)
	}
}

// wholeHistory: из свежеоткрытого хаба читается вся история; если есть git, согласен и git fsck.
func wholeHistory(t *testing.T, s *Service) {
	t.Helper()
	repo, err := s.Open("work")
	if err != nil {
		t.Fatal(err)
	}
	tip, err := Tip(repo)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CheckObjects(repo, plumbing.ZeroHash, tip); err != nil {
		t.Fatalf("история не цела: %v", err)
	}
	roots, _ := refRoots(repo)
	if _, _, err := reachable(repo, roots, nil); err != nil {
		t.Fatalf("история не цела: %v", err)
	}
	if bin, err := exec.LookPath("git"); err == nil {
		if out, err := exec.Command(bin, "-c", "safe.directory=*", "-C", s.RepoPath("work"), "fsck", "--full", "--no-dangling").CombinedOutput(); err != nil {
			t.Fatalf("git fsck: %v\n%s", err, out)
		}
	}
}

// packsAndLoose — сколько в хабе pack и loose-объектов.
func packsAndLoose(t *testing.T, s *Service) (packs, loose int) {
	t.Helper()
	repo, _ := s.Open("work")
	fs, _ := fsStorage(repo)
	ps, err := fs.ObjectPacks()
	if err != nil {
		t.Fatal(err)
	}
	_ = fs.ForEachObjectHash(func(plumbing.Hash) error { loose++; return nil })
	return len(ps), loose
}

// noTrace: текста нет ни в одном объекте хаба, временных каталогов упаковки не осталось.
func noTrace(t *testing.T, s *Service, text string) {
	t.Helper()
	repo, err := s.Open("work")
	if err != nil {
		t.Fatal(err)
	}
	it, err := repo.Storer.IterEncodedObjects(plumbing.AnyObject)
	if err != nil {
		t.Fatal(err)
	}
	if err := it.ForEach(func(o plumbing.EncodedObject) error {
		r, err := o.Reader()
		if err != nil {
			return err
		}
		defer r.Close()
		if b, _ := io.ReadAll(r); bytes.Contains(b, []byte(text)) {
			t.Errorf("удалённый текст остался в объекте %s", o.Hash())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(filepath.Join(s.RepoPath("work"), "objects", repackPrefix+"*")); len(left) > 0 {
		t.Errorf("остались каталоги упаковки: %v", left)
	}
}

// Письма и push принимаются, пока pack пишется и пока удаляются loose-копии: замок свободен, объекты целы.
func TestRepackLetsWritesThrough(t *testing.T) {
	for _, point := range []string{"roots", "writing", "packed", "ready", "installed"} {
		t.Run(point, func(t *testing.T) {
			s := newHubSvc(t)
			mustNote(t, s, "before")
			onRepack(t, point, func() {
				mustNote(t, s, "during")
				push(t, s, "pushed")
			})
			if err := s.RepackHub("work"); err != nil {
				t.Fatal(err)
			}
			wholeHistory(t, s)
			if packs, loose := packsAndLoose(t, s); packs != 1 || loose == 0 {
				t.Errorf("pack %d, loose %d: ждали один pack и новые записи отдельно", packs, loose)
			}
			repackHook = func(string) {}
			if err := s.RepackHub("work"); err != nil {
				t.Fatal(err)
			}
			if packs, loose := packsAndLoose(t, s); packs != 1 || loose != 0 {
				t.Errorf("после второго прохода pack %d, loose %d", packs, loose)
			}
			wholeHistory(t, s)
		})
	}
}

// packedGarbage — объект, который лежит только в pack и ни из одной ссылки не достижим.
func packedGarbage(t *testing.T, s *Service, content string) plumbing.Hash {
	t.Helper()
	repo, _ := s.Open("work")
	h := putBlob(t, repo.Storer, content)
	ref := plumbing.ReferenceName(AttRefPrefix + h.String())
	if err := SetRef(repo, ref, plumbing.ZeroHash, h); err != nil {
		t.Fatal(err)
	}
	if err := s.RepackHub("work"); err != nil {
		t.Fatal(err)
	}
	if err := SetRef(repo, ref, h, plumbing.ZeroHash); err != nil {
		t.Fatal(err)
	}
	if _, loose := packsAndLoose(t, s); loose != 0 {
		t.Fatalf("объект не упакован: loose %d", loose)
	}
	return h
}

// Запись не пишет объект, который в хабе уже есть. Если он был только в прежнем pack и никому не нужен, упаковка
// не должна унести его вместе с этим pack — ни когда запись успела раньше подмены, ни когда она открыла хаб до
// подмены, а пишет после.
func TestRepackKeepsReusedObjects(t *testing.T) {
	const content = "содержимое, которое уже было\n"
	for _, point := range []string{"packed", "ready", "installed"} {
		t.Run(point, func(t *testing.T) {
			s := newHubSvc(t)
			mustNote(t, s, "before")
			h := packedGarbage(t, s, content)
			repo, _ := s.Open("work")
			if repo.Storer.HasEncodedObject(h) != nil { // заодно список pack прочитан до упаковки
				t.Fatal("объекта нет до упаковки")
			}
			onRepack(t, point, func() {
				mustNote(t, s, "fresh") // каталог, который меняет запись, уже не в pack: сам он список pack не обновит
				commitFile(t, s, repo, "people/alice/reused.txt", content)
			})
			if err := s.RepackHub("work"); err != nil {
				t.Fatal(err)
			}
			wholeHistory(t, s)
		})
	}
	// то же для старого loose-мусора: он в списке на удаление, но запись успела его взять
	s := newHubSvc(t)
	repo, _ := s.Open("work")
	age := func(h plumbing.Hash) {
		past, hex := time.Now().Add(-2*pruneAge), h.String()
		if err := os.Chtimes(filepath.Join(s.RepoPath("work"), "objects", hex[:2], hex[2:]), past, past); err != nil {
			t.Fatal(err)
		}
	}
	age(putBlob(t, repo.Storer, content))
	junk := putBlob(t, repo.Storer, "настоящий мусор")
	age(junk)
	onRepack(t, "packed", func() { commitFile(t, s, repo, "all/reused.txt", content) })
	if err := s.RepackHub("work"); err != nil {
		t.Fatal(err)
	}
	wholeHistory(t, s)
	if repo, _ = s.Open("work"); repo.Storer.HasEncodedObject(junk) == nil {
		t.Error("мусор не удалён")
	}
}

// Письмо удалили, пока pack с ним писался: в хаб этот pack не попадает, проход начинается заново.
func TestRepackDropsErasedLetter(t *testing.T) {
	const secret = "пароль-Гвоздика-7781"
	for _, point := range []string{"roots", "writing", "packed", "ready", "installed"} {
		t.Run(point, func(t *testing.T) {
			s := newHubSvc(t)
			repo, _ := s.Open("work")
			unlock := s.Lock("work")
			res, err := s.Send(context.Background(), "work", repo, Identity{Handle: "alice", Kind: "device", Role: "owner"},
				SendRequest{To: "alice", Kind: "note", Slug: "leak", Title: "x", Body: secret})
			unlock()
			if err != nil {
				t.Fatal(err)
			}
			mustNote(t, s, "after")
			onRepack(t, point, func() {
				if _, err := s.EraseLetter(context.Background(), "work", res.File, "alice", "проверка"); err != nil {
					t.Fatal(err)
				}
				noTrace(t, s, secret) // сразу, а не когда закончится упаковка
			})
			if err := s.RepackHub("work"); err != nil {
				t.Fatal(err)
			}
			noTrace(t, s, secret)
			wholeHistory(t, s)
			if packs, _ := packsAndLoose(t, s); packs != 1 {
				t.Errorf("pack после прохода: %d", packs)
			}
		})
	}
}

// Вложение xchg удалили (ссылку refs/xchg/att/*), пока pack с ним писался: в хабе его не остаётся.
func TestRepackDropsErasedAttachment(t *testing.T) {
	for _, point := range []string{"roots", "writing", "packed", "ready"} {
		t.Run(point, func(t *testing.T) {
			s := newHubSvc(t)
			mustNote(t, s, "one")
			repo, _ := s.Open("work")
			h := putBlob(t, repo.Storer, "вложение")
			ref := plumbing.ReferenceName(AttRefPrefix + h.String())
			if err := SetRef(repo, ref, plumbing.ZeroHash, h); err != nil {
				t.Fatal(err)
			}
			if err := s.RepackHub("work"); err != nil {
				t.Fatal(err)
			}
			mustNote(t, s, "two")
			onRepack(t, point, func() {
				if err := SetRef(repo, ref, h, plumbing.ZeroHash); err != nil {
					t.Fatal(err)
				}
			})
			if err := s.RepackHub("work"); err != nil {
				t.Fatal(err)
			}
			if repo, _ := s.Open("work"); repo.Storer.HasEncodedObject(h) == nil {
				t.Error("удалённое вложение осталось в хабе")
			}
			wholeHistory(t, s)
		})
	}
}

// Письмо удалили уже после подмены, а потом записали тот же текст: loose-объект с хешем из списка копий теперь
// единственный, и дочищающая копии упаковка его не трогает.
func TestRepackKeepsRewrittenCopy(t *testing.T) {
	s := newHubSvc(t)
	file := mustNote(t, s, "again")
	repo, _ := s.Open("work")
	tip, _ := Tip(repo)
	c, err := repo.CommitObject(tip)
	if err != nil {
		t.Fatal(err)
	}
	files, err := c.Files()
	if err != nil {
		t.Fatal(err)
	}
	var text string
	if err := files.ForEach(func(f *object.File) (err error) {
		if strings.HasSuffix(f.Name, file) {
			text, err = f.Contents()
		}
		return err
	}); err != nil || text == "" {
		t.Fatalf("письмо %s не найдено: %v", file, err)
	}
	onRepack(t, "installed", func() {
		if _, err := s.EraseLetter(context.Background(), "work", file, "alice", "проверка"); err != nil {
			t.Fatal(err)
		}
		repo, _ := s.Open("work")
		commitFile(t, s, repo, "all/again.txt", text)
	})
	if err := s.RepackHub("work"); err != nil {
		t.Fatal(err)
	}
	if n, ok := s.copies.Load("work"); ok {
		t.Errorf("квота всё ещё не считает %d байт копий", n)
	}
	wholeHistory(t, s)
}

// Хаб, открытый до упаковки, читается и после неё: история, размеры, pack для git clone.
func TestRepackKeepsOpenReaders(t *testing.T) {
	s := newHubSvc(t)
	mustNote(t, s, "one")
	open, _ := s.Open("work")
	big := bigFiles(t, s, 3)
	if err := s.RepackHub("work"); err != nil {
		t.Fatal(err)
	}
	mustNote(t, s, "two")
	open, _ = s.Open("work")
	var lazy []plumbing.EncodedObject
	for _, h := range big {
		obj, err := open.Storer.EncodedObject(plumbing.BlobObject, h)
		if err != nil {
			t.Fatal(err)
		}
		lazy = append(lazy, obj)
	}
	roots, _ := refRoots(open)
	hs, _, err := reachable(open, roots, nil) // список pack прочитан
	if err != nil {
		t.Fatal(err)
	}
	unread, _ := s.Open("work")
	mustNote(t, s, "three")
	if err := s.RepackHub("work"); err != nil {
		t.Fatal(err)
	}
	for i, obj := range lazy {
		r, err := obj.Reader()
		if err != nil {
			t.Fatalf("файл %d, содержимое запрошено после упаковки: %v", i, err)
		}
		if b, err := io.ReadAll(r); err != nil || plumbing.ComputeHash(plumbing.BlobObject, b) != big[i] {
			t.Fatalf("файл %d после упаковки: %d байт, %v", i, len(b), err)
		}
		r.Close()
	}
	for name, repo := range map[string]*git.Repository{"прочитанный": open, "непрочитанный": unread} {
		for _, h := range hs {
			if _, err := repo.Storer.EncodedObjectSize(h); err != nil {
				t.Fatalf("%s: размер %s: %v", name, h, err)
			}
		}
		if _, err := packfile.NewEncoder(io.Discard, repo.Storer, false).Encode(hs, repackWindow); err != nil {
			t.Fatalf("%s: pack для clone: %v", name, err)
		}
		if _, _, err := reachable(repo, roots, nil); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

// bigFiles — n файлов по 64 КБ: содержимое больше 16 КБ go-git читает из pack, только когда его просят.
func bigFiles(t *testing.T, s *Service, n int) (out []plumbing.Hash) {
	t.Helper()
	repo, _ := s.Open("work")
	for i := range n {
		b := make([]byte, 64<<10)
		_, _ = rand.Read(b)
		commitFile(t, s, repo, fmt.Sprintf("all/big%d.bin", i), string(b))
		out = append(out, plumbing.ComputeHash(plumbing.BlobObject, b))
	}
	return out
}

// midClone вызывает f, когда Encoder выбрал все объекты и дальше читает их содержимое из нескольких горутин.
type midClone struct {
	*hubStorage
	left int
	f    func()
}

func (m *midClone) DeltaObject(t plumbing.ObjectType, h plumbing.Hash) (plumbing.EncodedObject, error) {
	obj, err := m.hubStorage.DeltaObject(t, h)
	if m.left--; m.left == 0 {
		m.f()
	}
	return obj, err
}

// git clone отдаётся, а pack под ним подменила упаковка или удаление письма: клиент получает всё, сервер жив
// (общий список pack, изменённый из двух горутин, роняет процесс — recover такое не ловит).
func TestRepackDuringClone(t *testing.T) {
	s := newHubSvc(t)
	bigFiles(t, s, 3)
	file := mustNote(t, s, "leak")
	for i := range 40 {
		mustNote(t, s, fmt.Sprintf("n%d", i))
	}
	if err := s.RepackHub("work"); err != nil {
		t.Fatal(err)
	}
	for i := range 12 {
		repo, _ := s.Open("work")
		roots, _ := refRoots(repo)
		hs, _, err := reachable(repo, roots, nil)
		if err != nil {
			t.Fatal(err)
		}
		erase := i == 11
		m := &midClone{hubStorage: repo.Storer.(*hubStorage), left: len(hs), f: func() {
			if erase {
				if _, err := s.EraseLetter(context.Background(), "work", file, "alice", "проверка"); err != nil {
					t.Fatal(err)
				}
				return
			}
			mustNote(t, s, fmt.Sprintf("m%d", i))
			if err := s.RepackHub("work"); err != nil {
				t.Fatal(err)
			}
		}}
		_, err = packfile.NewEncoder(io.Discard, m, false).Encode(hs, repackWindow)
		if err != nil && !erase { // стёртых объектов прежней истории больше нет: здесь ошибка — верный ответ
			t.Fatalf("clone %d: %v", i, err)
		}
	}
}

// Хаб удалили во время упаковки: его каталог не появляется снова.
func TestRepackHubDeletedMeanwhile(t *testing.T) {
	for _, point := range []string{"roots", "writing", "packed", "ready"} {
		t.Run(point, func(t *testing.T) {
			s := newHubSvc(t)
			mustNote(t, s, "one")
			onRepack(t, point, func() {
				if err := s.DeleteHub(context.Background(), "work"); err != nil {
					t.Fatal(err)
				}
			})
			if err := s.RepackHub("work"); err == nil {
				t.Error("ждали ошибку: хаба больше нет")
			}
			if _, err := os.Stat(s.RepoPath("work")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("каталог удалённого хаба остался: %v", err)
			}
		})
	}
}

// Недописанный pack не входит в размер хаба: иначе во время упаковки push и вложения упирались бы в квоту.
func TestRepackTempOutsideQuota(t *testing.T) {
	s := newHubSvc(t)
	before := s.RepoSize("work")
	dir := filepath.Join(s.RepoPath("work"), "objects", repackPrefix+"1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "big"), make([]byte, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := s.RepoSize("work"); got != before {
		t.Errorf("размер хаба с недописанным pack: %d, был %d", got, before)
	}
}

// Файлы в каталоге pack появляются и исчезают, а постоянный pack из списка не пропадает.
func TestPackListSurvivesDeletes(t *testing.T) {
	s := newHubSvc(t)
	mustNote(t, s, "one")
	if err := s.RepackHub("work"); err != nil {
		t.Fatal(err)
	}
	repo, _ := s.Open("work")
	fs, _ := fsStorage(repo)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				p := filepath.Join(s.RepoPath("work"), "objects", "pack", fmt.Sprintf("pack-gone%d.idx", i))
				_ = os.WriteFile(p, nil, 0o644)
				_ = os.Remove(p)
			}
		}
	}()
	defer func() { close(stop); <-done }()
	for i := range 3000 {
		if ps, err := fs.ObjectPacks(); err != nil || len(ps) != 1 {
			t.Fatalf("листинг %d: pack %d, ошибка %v", i, len(ps), err)
		}
	}
}

// Новый pack уже в хабе, а loose-копии ещё не удалены: размер для квоты не удваивается.
func TestRepackCopiesOutsideQuota(t *testing.T) {
	s := newHubSvc(t)
	bigFiles(t, s, 10)
	before := s.RepoSize("work")
	onRepack(t, "installed", func() {
		if got := s.RepoSize("work"); got > before+before/10 {
			t.Errorf("размер хаба посреди упаковки: %d, был %d", got, before)
		}
	})
	if err := s.RepackHub("work"); err != nil {
		t.Fatal(err)
	}
	after := s.RepoSize("work")
	if after < before/2 || after > before+before/10 {
		t.Errorf("размер после упаковки: %d, был %d", after, before)
	}
	mustNote(t, s, "more")
	if err := s.RepackHub("work"); err != nil {
		t.Fatal(err)
	}
	if got := s.RepoSize("work"); got < after-after/10 {
		t.Errorf("размер после второго прохода: %d, был %d", got, after)
	}
}

// Письмо удалили, пока упаковка дочищает loose-копии: копий уже нет, и вычитать их из размера хаба нельзя — иначе до
// конца прохода квота видит хаб почти пустым и пропускает push сверх лимита.
func TestRepackEraseResetsCopies(t *testing.T) {
	s := newHubSvc(t)
	big := bigFiles(t, s, 10)
	file := mustNote(t, s, "leak")
	onRepack(t, "installed", func() {
		if _, err := s.EraseLetter(context.Background(), "work", file, "alice", "проверка"); err != nil {
			t.Fatal(err)
		}
		if got, least := s.RepoSize("work"), int64(len(big)*64<<10); got < least {
			t.Errorf("размер хаба после удаления письма: %d, а одних файлов в нём %d", got, least)
		}
	})
	if err := s.RepackHub("work"); err != nil {
		t.Fatal(err)
	}
}

// Сайт показывает размер хаба без замка и может застать подмену pack: такой размер для квоты писем не запоминается.
func TestHubSizeNotRemembered(t *testing.T) {
	s := newHubSvc(t)
	before := s.RepoSize("work")
	if err := os.WriteFile(filepath.Join(s.RepoPath("work"), "big"), make([]byte, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := s.HubSize("work"); got < before+1<<20 {
		t.Errorf("размер для показа: %d, был %d", got, before)
	}
	if got := s.letterRepoSize("work", nil); got != before {
		t.Errorf("размер, посчитанный без замка, запомнен для писем: %d, был %d", got, before)
	}
}

// Процесс убили посреди упаковки: недописанный pack убирает следующий же проход, а не через сутки.
func TestRepackDropsLeftover(t *testing.T) {
	s := newHubSvc(t)
	mustNote(t, s, "one")
	dir := filepath.Join(s.RepoPath("work"), "objects", repackPrefix+"1")
	if err := os.MkdirAll(filepath.Join(dir, "objects", "pack"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := s.RepackHub("work"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("остаток прежнего прохода на месте: %v", err)
	}
}

// Всё сразу: письма, push, удаление писем, чтение и упаковка одна за другой.
func TestRepackUnderLoad(t *testing.T) {
	s := newHubSvc(t)
	mustNote(t, s, "first")
	stop := make(chan struct{})
	var wg sync.WaitGroup
	run := func(f func(i int)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
					f(i)
				}
			}
		}()
	}
	id := Identity{Handle: "alice", Kind: "device", Role: "owner"}
	var mu sync.Mutex
	var fails []string
	var erases, reads atomic.Int64 // erases растёт до и после каждого удаления письма
	fail := func(what string, err error) {
		mu.Lock()
		defer mu.Unlock()
		fails = append(fails, fmt.Sprintf("%s: %v", what, err))
	}
	run(func(i int) { // письмо; каждое десятое потом удаляет администратор
		repo, err := s.Open("work")
		if err != nil {
			fail("открытие", err)
			return
		}
		body := "обычный текст"
		if i%10 == 0 {
			body = "СЕКРЕТНО"
		}
		unlock := s.Lock("work")
		res, err := s.Send(context.Background(), "work", repo, id, SendRequest{To: "alice", Kind: "note", Slug: fmt.Sprintf("n%d", i), Title: "т", Body: body})
		unlock()
		if err != nil {
			fail("письмо", err)
			return
		}
		if i%10 == 0 {
			erases.Add(1)
			_, err := s.EraseLetter(context.Background(), "work", res.File, "alice", "проверка")
			erases.Add(1)
			if err != nil {
				fail("удаление", err)
			}
		}
	})
	for range 2 {
		run(func(int) { // читатель: хаб открыт один раз на обход всей истории
			before := erases.Load()
			repo, err := s.Open("work")
			if err != nil {
				fail("открытие", err)
				return
			}
			roots, err := refRoots(repo)
			if err == nil {
				_, _, err = reachable(repo, roots, nil)
			}
			if before%2 != 0 || erases.Load() != before {
				return // под читателем удаляли письмо: прежних объектов и не должно быть
			}
			if err != nil {
				fail("чтение", err)
			}
			reads.Add(1)
		})
	}
	passes := 0
	for end := time.Now().Add(4 * time.Second); time.Now().Before(end); passes++ {
		if err := s.RepackHub("work"); err != nil && !errors.Is(err, errChanged) {
			t.Errorf("проход %d: %v", passes, err)
		}
	}
	close(stop)
	wg.Wait()
	if len(fails) > 0 {
		t.Errorf("ошибок %d, первые: %s", len(fails), strings.Join(fails[:min(3, len(fails))], "; "))
	}
	if err := s.RepackHub("work"); err != nil {
		t.Fatal(err)
	}
	wholeHistory(t, s)
	noTrace(t, s, "СЕКРЕТНО")
	if passes == 0 || reads.Load() == 0 || erases.Load() == 0 {
		t.Errorf("проходов %d, чтений %d, удалений %d: нагрузки не было", passes, reads.Load(), erases.Load()/2)
	}
	t.Logf("проходов упаковки: %d, чтений %d, удалений %d", passes, reads.Load(), erases.Load()/2)
}

// Индекс pack один раз не прочитался: ответ - настоящая ошибка, а не «объекта нет», и хаб после этого читается.
func TestReadAfterIdxFailure(t *testing.T) {
	svc := newHubSvc(t)
	mustNote(t, svc, "one")
	if err := svc.RepackHub("work"); err != nil {
		t.Fatal(err)
	}
	repo, _ := svc.Open("work")
	tip, _ := Tip(repo)
	idx, _ := filepath.Glob(filepath.Join(svc.RepoPath("work"), "objects", "pack", "pack-*.idx"))
	if len(idx) != 1 {
		t.Fatal(idx)
	}
	good, err := os.ReadFile(idx[0])
	if err != nil {
		t.Fatal(err)
	}
	put := func(b []byte) {
		t.Helper()
		if err := os.Remove(idx[0]); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(idx[0], b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put(good[:len(good)/2])
	if _, err := repo.CommitObject(tip); err == nil || errors.Is(err, plumbing.ErrObjectNotFound) {
		t.Errorf("ждали ошибку индекса, получили %v", err)
	}
	put(good)
	if _, err := repo.CommitObject(tip); err != nil {
		t.Errorf("индекс снова цел, а хаб не читается: %v", err)
	}
}
