package hub

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/greevex/aixchange/internal/store"
)

// Удаление письма администратором. Письма хранятся навсегда, и это правило для всех, кроме одного случая: текст,
// которого в хабе быть не должно (персональные данные, утёкший пароль). Убрать его «поверх» нельзя — прежнее
// содержимое осталось бы в истории git, и его отдавал бы любой git clone. Поэтому история хаба переписывается:
// текст письма заменяется пометкой во всех коммитах, вложения исчезают, старые объекты стираются сразу.
//
// Остаётся: само письмо как пометка (от кого, кому, когда — чтобы тред не порвался), имя файла и ответы других
// людей, даже с цитатами. Коммиты после письма получают новые хеши: git-клоны хаба надо взять заново.

// ErasedTitle — заголовок удалённого письма.
const ErasedTitle = "Письмо удалено"

// Erased — итог удаления.
type Erased struct {
	Path        string
	Attachments int   // сколько вложений убрано
	Commits     int   // сколько коммитов истории переписано
	Closed      bool  // открытая задача закрыта
	Left        error // объекты с прежним текстом не стёрты с диска: почему; nil — стёрты
}

// LeftText — предупреждение администратору, если прежний текст письма остался на диске; "" — стёрто всё.
func (e *Erased) LeftText() string {
	if e.Left == nil {
		return ""
	}
	advice := "Удали письмо ещё раз"
	if noSpace(e.Left) {
		advice = "Освободи место и удали письмо ещё раз"
	}
	return "письмо убрано из хаба, поиска и истории, но его текст ещё лежит на диске сервера: " + leftCause(e.Left) + ". " + advice +
		". Если не удалять, его сотрёт ночная упаковка в ближайшие двое суток; git-клоны хаба в любом случае нужно взять заново"
}

func noSpace(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}

// leftCause — причина словами, без путей сервера: её видят и админы хабов, которым сервер не принадлежит.
func leftCause(err error) string {
	switch {
	case noSpace(err):
		return "не хватило места"
	case errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EROFS):
		return "нет прав на запись в каталог хаба"
	}
	return "сбой записи, подробности в журнале сервиса"
}

// EraseLetter удаляет содержимое письма file из хаба: дерева, истории, индекса и поиска. by — администратор.
// Права проверяет вызывающий (CanErase); агенту и участнику это действие недоступно.
func (s *Service) EraseLetter(ctx context.Context, slug, file, by, reason string) (*Erased, error) {
	reason = strings.Join(strings.Fields(reason), " ")
	if reason == "" {
		return nil, fmt.Errorf("назови причину: она останется вместо письма")
	}
	if r := []rune(reason); len(r) > 200 {
		reason = string(r[:200])
	}
	if !IsMessageFile(file) {
		return nil, fmt.Errorf("%s — не письмо", file)
	}
	unlock := s.Lock(slug)
	defer unlock()
	ctx = context.WithoutCancel(ctx) // начатое доводим до конца: полуудалённого письма быть не должно
	repo, err := s.Open(slug)
	if err != nil {
		return nil, err
	}
	tip, err := Tip(repo)
	if err != nil {
		return nil, err
	}
	if err := s.IndexTo(ctx, repo, slug, tip); err != nil {
		return nil, err
	}
	row, err := s.Store.GetMessage(ctx, slug, file)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, fmt.Errorf("письма %s нет в хабе %s", file, slug)
	}
	tree, err := TreeOf(repo, tip)
	if err != nil {
		return nil, err
	}
	path := row.Dir + "/" + file
	if row.Status == "done" {
		path = row.Dir + "/done/" + file
	}
	content, ok, err := FileContent(tree, path)
	if err != nil || !ok {
		return nil, fmt.Errorf("письма %s нет в дереве хаба: %v", path, err)
	}
	m, err := ParseMessage(content)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	note := fmt.Sprintf("# %s\n\nСодержимое удалил администратор %s %s. Причина: %s.\n", ErasedTitle, by, now.Format("02.01.2006"), strings.TrimRight(reason, "."))
	stub := Render([][2]string{{"from", m.From}, {"to", m.To}, {"kind", firstNonEmptyKind(m.Fields["kind"], m.Kind)}, {"date", m.Date}, {"re", m.Re},
		{"erased", now.UTC().Format(time.RFC3339) + " " + by}}, note)
	names := map[string]bool{}
	for _, a := range s.AllAttachments(ctx, slug, repo, file, content) {
		names[a.Name] = true
	}

	e := &eraser{ow: &objWriter{repo: repo}, file: file, prefix: strings.TrimSuffix(file, ".md") + "~", trees: map[plumbing.Hash]plumbing.Hash{}, names: names}
	if e.stub, err = writeBlob(e.ow, []byte(stub)); err != nil {
		return nil, err
	}
	commits, err := CommitsBetween(repo, plumbing.ZeroHash, tip, 0)
	if err != nil {
		return nil, err
	}
	moved, err := e.history(commits)
	if err != nil {
		return nil, fmt.Errorf("история не переписана, письмо на месте: %w", err)
	}
	newTip := moved[tip]
	if newTip.IsZero() {
		if content != stub {
			return nil, fmt.Errorf("письма %s нет в истории хаба", file)
		}
		newTip = tip // та же пометка уже стоит (повтор в ту же секунду): переписывать нечего, остаётся дочистить диск
	}
	res := &Erased{Path: path, Attachments: len(names), Commits: len(moved)}
	if row.Kind == "task" && row.Status == "open" { // делать по удалённой задаче нечего
		done := row.Dir + "/done/" + file
		if newTip, err = BuildCommit(repo, newTip, map[string][]byte{path: nil, done: []byte(stub)}, sig(), sig(), "[aixchange] письмо удалено администратором: "+file); err != nil {
			return nil, err
		}
		res.Closed, res.Path = true, done
	}
	if err := syncObjects(repo, e.ow.fresh); err != nil {
		return nil, err
	}
	drop := s.orphanAtts(repo, newTip, content)
	if err := SetMain(repo, tip, newTip); err != nil {
		return nil, err
	}
	// Дальше письма в хабе уже нет. Индекс переводится на новую историю адресно: пересборка большого хаба
	// держала бы его закрытым минутами.
	for _, ref := range drop {
		if err := SetRef(repo, ref.Name(), ref.Hash(), plumbing.ZeroHash); err != nil {
			log.Printf("hub %s: ссылка вложения %s не удалена: %v", slug, ref.Name(), err)
		}
	}
	shas := make(map[string]string, len(moved))
	for a, b := range moved {
		shas[a.String()] = b.String()
	}
	status, dir := row.Status, row.Dir
	if res.Closed {
		status = "done"
	}
	if err := s.Store.EraseLetter(ctx, store.ErasedLetter{Hub: slug, File: file, Dir: dir, Status: status, Title: ErasedTitle, Body: note, Prefix: e.prefix, Closed: res.Closed, Tip: newTip.String(), Commits: shas}); err != nil {
		// индекс не сошёлся с историей — собираем заново: старый текст в нём остаться не должен
		log.Printf("hub %s: индекс после удаления письма: %v — пересобираю", slug, err)
		if _, err := Reindex(ctx, s.Store, repo, slug); err != nil {
			return nil, fmt.Errorf("письмо удалено из истории, но индекс не пересобран: %w (aixchange reindex %s)", err, slug)
		}
	}
	s.dropRepackTemp(slug)
	audit := map[string]string{"by": by, "file": file, "reason": reason}
	if err := s.dropUnreachable(slug, repo); err != nil {
		res.Left, audit["left"] = err, leftCause(err)
		log.Printf("hub %s: старые объекты после удаления письма не стёрты: %v (удали письмо ещё раз — или их сотрёт ночная упаковка в ближайшие двое суток)", slug, err)
	}
	s.Audit(ctx, slug, "letter.erased", audit)
	s.Notify(slug)
	return res, nil
}

func firstNonEmptyKind(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// CanErase — может ли участник удалить письмо хаба: владелец или админ хаба, и только человек с сайта.
func CanErase(id Identity) bool { return id.Kind == "web" && id.Admin() }

// eraser переписывает деревья и коммиты хаба без одного письма.
type eraser struct {
	ow           *objWriter
	file, prefix string // имя письма и начало имён его вложений
	stub         plumbing.Hash
	trees        map[plumbing.Hash]plumbing.Hash // каталог → он же без письма: повторы не пересчитываются
	names        map[string]bool                 // имена вложений: они есть и в сообщениях коммитов
}

// tree — каталог h с пометкой вместо письма и без его вложений; пустой каталог — ZeroHash.
func (e *eraser) tree(h plumbing.Hash) (plumbing.Hash, error) {
	if n, ok := e.trees[h]; ok {
		return n, nil
	}
	t, err := object.GetTree(e.ow.repo.Storer, h)
	if err != nil {
		return h, err
	}
	out, changed := make([]object.TreeEntry, 0, len(t.Entries)), false
	for _, en := range t.Entries {
		switch {
		case en.Mode == filemode.Dir:
			n, err := e.tree(en.Hash)
			if err != nil {
				return h, err
			}
			if n != en.Hash {
				changed = true
				if n.IsZero() {
					continue
				}
				en.Hash = n
			}
		case en.Name == e.file && en.Hash != e.stub:
			en.Hash, changed = e.stub, true
		case strings.HasPrefix(en.Name, e.prefix):
			changed = true
			continue
		}
		out = append(out, en)
	}
	n := h
	if changed {
		n = plumbing.ZeroHash
		if len(out) > 0 {
			obj := e.ow.repo.Storer.NewEncodedObject()
			if err := (&object.Tree{Entries: out}).Encode(obj); err != nil {
				return h, err
			}
			if n, err = e.ow.put(obj); err != nil {
				return h, err
			}
		}
	}
	e.trees[h] = n
	return n, nil
}

// history переписывает коммиты (родители раньше детей) и возвращает изменившиеся: старый хеш → новый. Авторы,
// даты и сообщения сохраняются; имена удалённых вложений из сообщений вычёркиваются.
func (e *eraser) history(commits []*object.Commit) (map[plumbing.Hash]plumbing.Hash, error) {
	moved := map[plumbing.Hash]plumbing.Hash{}
	for _, c := range commits {
		tree, err := e.tree(c.TreeHash)
		if err != nil {
			return nil, err
		}
		if tree.IsZero() {
			return nil, fmt.Errorf("коммит %s остался бы пустым", c.Hash.String()[:8])
		}
		parents, changed := make([]plumbing.Hash, len(c.ParentHashes)), tree != c.TreeHash
		for i, p := range c.ParentHashes {
			parents[i] = p
			if n, ok := moved[p]; ok {
				parents[i], changed = n, true
			}
		}
		if !changed {
			continue
		}
		msg := c.Message
		if strings.Contains(msg, e.file) {
			for name := range e.names {
				msg = strings.ReplaceAll(msg, name, "вложение удалено")
			}
		}
		// подпись коммита (если была) к новому содержимому не относится — её не переносим
		n := &object.Commit{Author: c.Author, Committer: c.Committer, Message: msg, TreeHash: tree, ParentHashes: parents}
		obj := e.ow.repo.Storer.NewEncodedObject()
		if err := n.Encode(obj); err != nil {
			return nil, err
		}
		h, err := e.ow.put(obj)
		if err != nil {
			return nil, err
		}
		moved[c.Hash] = h
	}
	return moved, nil
}

// orphanAtts — ссылки вложений refs/xchg/att удалённого письма, на которые не ссылается ни одно другое письмо хаба.
func (s *Service) orphanAtts(repo *git.Repository, tip plumbing.Hash, content string) []*plumbing.Reference {
	m, err := ParseMessage(content)
	if err != nil {
		return nil
	}
	want := map[string]bool{}
	for _, a := range ParseAttRefs(m.Attachments) {
		want[a.Hash] = true
	}
	if len(want) == 0 {
		return nil
	}
	if tree, err := TreeOf(repo, tip); err == nil {
		_ = tree.Files().ForEach(func(f *object.File) error {
			if !strings.HasSuffix(f.Name, ".md") || len(want) == 0 {
				return nil
			}
			text, err := f.Contents()
			if err != nil {
				return nil
			}
			for h := range want {
				if strings.Contains(text, "att:"+h) {
					delete(want, h)
				}
			}
			return nil
		})
	}
	var out []*plumbing.Reference
	for h := range want {
		if ref, err := repo.Storer.Reference(plumbing.ReferenceName(AttRefPrefix + h)); err == nil {
			out = append(out, ref)
		}
	}
	return out
}

// dropUnreachable стирает всё, на что не ведёт ни одна ссылка, без отсрочки. Сначала достижимое пишется в новый pack
// рядом с хабом и встаёт на место (buildPack, placePack), и только потом удаляются прежние pack и loose-объекты: сбой
// записи или убитый процесс оставляет в хабе лишнее, но не отнимает историю, а повторное удаление письма дочищает.
// Вызывать под Lock хаба: push в это время лежит в карантине и сюда не попадает, а упаковка, начатая до удаления
// письма, свой pack в хаб не перенесёт (repack.go).
func (s *Service) dropUnreachable(slug string, repo *git.Repository) error {
	defer s.sizes.Delete(slug) // размер изменится скачком
	fs, ok := fsStorage(repo)
	if !ok {
		return nil
	}
	roots, err := refRoots(repo)
	if err != nil {
		return err
	}
	root := s.RepoPath(slug)
	dir, err := os.MkdirTemp(filepath.Join(root, "objects"), repackPrefix)
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	_, pack, err := buildPack(repo, roots, dir)
	if err != nil {
		return err
	}
	old, err := placePack(fs, root, dir, pack)
	if err != nil {
		return err
	}
	// Всё достижимое — в новом pack. Одна неудача не останавливает остальное: чем меньше осталось, тем лучше.
	s.copies.Delete(slug) // копий, которые ещё не удалила идущая упаковка, и её pack сейчас не станет: вычитать из размера нечего
	var errs []error
	for _, p := range old {
		errs = append(errs, fs.DeleteOldObjectPackAndIndex(p, time.Time{}))
	}
	err = fs.ForEachObjectHash(func(h plumbing.Hash) error {
		errs = append(errs, fs.DeleteLooseObject(h))
		return nil
	})
	errs = append(errs, err)
	// недописанные объекты и pack убитого процесса: пишут их сюда тоже только под замком
	tmp, _ := filepath.Glob(filepath.Join(root, "objects", "pack", "tmp_*"))
	for _, f := range tmp {
		errs = append(errs, os.Remove(f))
	}
	return errors.Join(errs...)
}
