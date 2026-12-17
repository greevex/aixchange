package hub

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"path"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// Вложения xchg ≥ 0.7. Клиент xchg кладёт каждый файл отдельной ссылкой refs/xchg/att/<хеш blob>: коммит
// без родителей, в дереве которого лежит только этот файл. Письмо ссылается на файл строкой шапки
// «attachments: att:<хеш>/<имя> …». Обычный pull тянет только ветки, файл скачивает тот, кто его открывает
// (xchg get — fetch одной ссылки). Сервер принимает такую ссылку созданием: файл неизменяем, хеш в имени
// ссылки — хеш содержимого, так что «обновить» значит подменить чужое вложение. Удалить может админ хаба.

// AttRefPrefix — пространство ссылок вложений xchg.
const AttRefPrefix = "refs/xchg/att/"

// ErrNoAtt — вложения с таким хешем в хабе нет.
var ErrNoAtt = errors.New("вложения нет в хабе: его ещё не загрузили (xchg sync у отправителя) или хеш неверен")

// AttRef — ссылка на вложение из шапки письма: att:<Hash>/<Name>.
type AttRef struct {
	Hash string
	Name string
}

// attHash — хеш blob в записи xchg: SHA-1 (40) или SHA-256 (64) строчными hex.
func attHash(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// IsAttRef — ссылка вложения xchg? Возвращает хеш blob из её имени.
func IsAttRef(name plumbing.ReferenceName) (string, bool) {
	h, ok := strings.CutPrefix(name.String(), AttRefPrefix)
	return h, ok && attHash(h)
}

// AttName — имя файла вложения, как его делает xchg (att_name): последняя часть пути; байты вне
// [A-Za-z0-9._-] и не из букв UTF-8 — «_», подряд идущие «_» — один; пустое, «.», «..» — file.
func AttName(s string) string {
	s = path.Base(strings.ReplaceAll(s, "\\", "/"))
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-' || c >= 0x80
		if !ok {
			c = '_'
		}
		if c == '_' && strings.HasSuffix(b.String(), "_") {
			continue
		}
		b.WriteByte(c)
	}
	switch n := b.String(); n {
	case "", ".", "..":
		return "file"
	default:
		return n
	}
}

// ParseAttRefs разбирает значение поля attachments: из шапки письма xchg: слова att:<хеш>/<имя>.
// Остальные слова (не ссылки xchg) пропускаются.
func ParseAttRefs(header string) []AttRef {
	var out []AttRef
	for _, w := range strings.Fields(header) {
		rest, ok := strings.CutPrefix(w, "att:")
		if !ok {
			continue
		}
		h, name, _ := strings.Cut(rest, "/")
		if !attHash(h) {
			continue
		}
		out = append(out, AttRef{Hash: h, Name: AttName(name)})
	}
	return out
}

// AttBlob — вложение xchg с хешем hash: имя файла (как в дереве ссылки), размер и чтение содержимого.
// Нет ссылки refs/xchg/att/<hash> — ErrNoAtt.
func AttBlob(repo *git.Repository, hash string) (name string, size int64, read func() (io.ReadCloser, error), err error) {
	if !attHash(hash) {
		return "", 0, nil, ErrNoAtt
	}
	ref, err := repo.Storer.Reference(plumbing.ReferenceName(AttRefPrefix + hash))
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return "", 0, nil, ErrNoAtt
	}
	if err != nil {
		return "", 0, nil, err
	}
	c, err := object.GetCommit(repo.Storer, ref.Hash())
	if err != nil {
		return "", 0, nil, fmt.Errorf("вложение %s: %w", hash[:8], err)
	}
	tree, err := c.Tree()
	if err != nil {
		return "", 0, nil, fmt.Errorf("вложение %s: %w", hash[:8], err)
	}
	if len(tree.Entries) != 1 || tree.Entries[0].Hash.String() != hash {
		return "", 0, nil, fmt.Errorf("вложение %s: ссылка повреждена", hash[:8])
	}
	blob, err := object.GetBlob(repo.Storer, tree.Entries[0].Hash)
	if err != nil {
		return "", 0, nil, fmt.Errorf("вложение %s: %w", hash[:8], err)
	}
	return tree.Entries[0].Name, blob.Size, blob.Reader, nil
}

// attCommit проверяет коммит вложения: без родителей, в дереве ровно один обычный файл, его хеш — hash из
// имени ссылки, размер до MaxAttachment. Возвращает имя файла и объекты коммита (для переноса из карантина).
func attCommit(repo *git.Repository, commit plumbing.Hash, hash string) (string, []plumbing.Hash, error) {
	f := &fsck{s: repo.Storer, has: map[plumbing.Hash]bool{}}
	c, err := f.commit(commit)
	if err != nil {
		return "", nil, err
	}
	if len(c.ParentHashes) != 0 {
		return "", nil, rule("R14", "вложение %s: коммит вложения — без родителей (xchg attach делает так сам)", hash[:8])
	}
	ents, err := f.readTree("вложение "+hash[:8], c.TreeHash)
	if err != nil {
		return "", nil, err
	}
	if len(ents) != 1 {
		return "", nil, rule("R14", "вложение %s: в дереве коммита вложения %d элементов, а должен быть один файл", hash[:8], len(ents))
	}
	e := ents[0]
	if why := badEntryName(e.name); why != "" {
		return "", nil, rule("R14", "вложение %s: %s (%q)", hash[:8], why, e.name)
	}
	if strings.IndexFunc(e.name, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return "", nil, rule("R14", "вложение %s: управляющие символы в имени файла", hash[:8])
	}
	if e.mode != "100644" {
		return "", nil, rule("R14", "вложение %s: %s — не обычный файл (режим %s)", hash[:8], e.name, e.mode)
	}
	if e.hash.String() != hash {
		return "", nil, rule("R14", "вложение %s: в коммите файл %s с другим содержимым (%s) — хеш в имени ссылки должен быть хешем файла", hash[:8], e.name, short(e.hash))
	}
	obj, err := f.object("вложение "+e.name, e.hash, plumbing.BlobObject)
	if err != nil {
		return "", nil, err
	}
	if obj.Size() > MaxAttachment {
		return "", nil, rule("R14", "вложение %s: %d байт, лимит %d МБ", e.name, obj.Size(), MaxAttachment>>20)
	}
	return e.name, []plumbing.Hash{e.hash, c.TreeHash, commit}, nil
}

// ReceiveAtt — приём ссылки вложения xchg name (refs/xchg/att/<хеш>) от id из карантина in. Вызывается под
// Lock(slug). Принимается создание; тот же файл повторно (ссылка уже есть) — успех без изменений; удаление —
// только от админа хаба.
func (s *Service) ReceiveAtt(ctx context.Context, slug string, in *Incoming, name plumbing.ReferenceName, old, new plumbing.Hash, id Identity) ([]string, error) {
	hash, ok := IsAttRef(name)
	if !ok {
		return nil, rule("R14", "%s — не ссылка вложения xchg (refs/xchg/att/<хеш файла>)", name)
	}
	if len(hash) != 40 {
		return nil, rule("R14", "вложение %s: хаб хранит объекты с хешами SHA-1, хеш SHA-256 не подходит", hash[:8])
	}
	if err := in.refresh(); err != nil {
		return nil, err
	}
	if new.IsZero() {
		// удаление (git push origin :refs/xchg/att/<хеш>) — только админ: письма на вложение ссылаются, но
		// утёкший файл должен быть убираем; объект уйдёт из хаба с ближайшим repack (недостижимое старше суток)
		if !id.Admin() {
			return nil, rule("R14", "вложение %s: удалить вложение может только админ хаба — письма на него ссылаются", hash[:8])
		}
		cur, err := refHash(in.main, name)
		if err != nil || cur.IsZero() {
			return nil, err
		}
		if err := SetRef(in.main, name, old, plumbing.ZeroHash); err != nil {
			return nil, err
		}
		log.Printf("hub %s: %s удалил вложение xchg %s", slug, id.Handle, hash[:8])
		return nil, nil
	}
	file, objs, err := attCommit(in.repo, new, hash)
	if err != nil {
		return nil, err
	}
	cur, err := refHash(in.main, name)
	if err != nil {
		return nil, err
	}
	if !cur.IsZero() {
		// ссылка уже есть, а хеш в имени — хеш содержимого: это тот же файл
		return []string{"вложение " + file + " уже в хабе"}, nil
	}
	pol, err := s.policyFor(ctx, slug, id.Handle)
	if err != nil {
		return nil, err
	}
	if pol.MaxRepoBytes > 0 && s.RepoSize(slug) > pol.MaxRepoBytes {
		return nil, &RuleError{Rule: "R11", Msg: fmt.Sprintf("лимит: репозиторий хаба больше %d МБ", pol.MaxRepoBytes>>20)}
	}
	if err := in.promote(objs); err != nil {
		return nil, err
	}
	if err := SetRef(in.main, name, plumbing.ZeroHash, new); err != nil {
		return nil, err
	}
	log.Printf("hub %s: %s загрузил вложение xchg %s (%s)", slug, id.Handle, file, hash[:8])
	return nil, nil
}
