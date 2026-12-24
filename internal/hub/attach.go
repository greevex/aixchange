package hub

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// Вложение — файл не-.md рядом с письмом: <письмо без .md>~<имя>. письмом считается только .md (contract 6:
// в каталогах адресов он смотрит только *.md), сайт, API и axc — показывают и отдают. В done/ вложения не
// переезжают: они ищутся в каталоге адреса по имени письма. Удалить нельзя (R3), как и всё в хабе.
const (
	MaxAttachment  = 2 << 20 // байт на файл
	MaxAttachments = 10      // файлов на письмо
)

var reAttachName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,79}$`)

// Attachment — вложение письма.
type Attachment struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// SizeText — размер по-человечески: 512 байт, 12 КБ, 1,5 МБ.
func (a Attachment) SizeText() string {
	switch {
	case a.Size >= 1<<20:
		return strings.Replace(fmt.Sprintf("%.1f МБ", float64(a.Size)/(1<<20)), ".", ",", 1)
	case a.Size >= 1<<10:
		return fmt.Sprintf("%d КБ", a.Size>>10)
	}
	return fmt.Sprintf("%d байт", a.Size)
}

// AttachmentName — имя файла вложения рядом с письмом letter.
func AttachmentName(letter, name string) string {
	return strings.TrimSuffix(letter, ".md") + "~" + name
}

// IsAttachmentFile — файл вложения: есть «~», не .md, не скрытый.
func IsAttachmentFile(base string) bool {
	return strings.Contains(base, "~") && !strings.HasSuffix(base, ".md") && !strings.HasPrefix(base, ".")
}

// SplitAttachment — письмо и имя вложения из имени файла.
func SplitAttachment(base string) (letter, name string, ok bool) {
	i := strings.Index(base, "~")
	if i <= 0 || i == len(base)-1 {
		return "", "", false
	}
	return base[:i] + ".md", base[i+1:], true
}

// SafeAttachmentName приводит имя файла к [A-Za-z0-9._-]: путь отбрасывается, пробелы → «_», прочее
// выкидывается, .md → .md.txt (иначе файл приняли бы за письмо), не длиннее 80 символов.
func SafeAttachmentName(name string) (string, error) {
	name = strings.TrimSpace(name)
	name = name[strings.LastIndexAny(name, "/\\")+1:]
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		case r == ' ':
			b.WriteByte('_')
		}
	}
	name = strings.TrimLeft(b.String(), "._-")
	if name == "" {
		return "", fmt.Errorf("имя вложения: латиница, цифры, точка, дефис, подчёркивание (name=log.txt)")
	}
	if strings.HasSuffix(name, ".md") {
		name += ".txt"
	}
	if len(name) > 80 {
		name = strings.TrimLeft(name[len(name)-80:], "._-")
	}
	return name, nil
}

// Attachments — вложения письма file из каталога адреса dir (дерево tip).
func Attachments(tree *object.Tree, dir, file string) []Attachment {
	if tree == nil {
		return nil
	}
	t, err := tree.Tree(dir)
	if err != nil {
		return nil
	}
	prefix := strings.TrimSuffix(file, ".md") + "~"
	var out []Attachment
	for _, e := range t.Entries {
		if !e.Mode.IsFile() || !strings.HasPrefix(e.Name, prefix) || strings.HasSuffix(e.Name, ".md") {
			continue
		}
		a := Attachment{Name: strings.TrimPrefix(e.Name, prefix), Path: dir + "/" + e.Name}
		if f, err := t.File(e.Name); err == nil {
			a.Size = f.Size
		}
		out = append(out, a)
	}
	return out
}

// Attach — серверный коммит вложения к письму file от id: те же правила, что у git push (R14).
func (s *Service) Attach(ctx context.Context, slug string, repo *git.Repository, id Identity, file, name string, data []byte) (*Attachment, error) {
	row, err := s.Store.GetMessage(ctx, slug, file)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, &RuleError{Rule: "R14", Msg: "нет письма " + file + " (axc inbox)"}
	}
	safe, err := SafeAttachmentName(name)
	if err != nil {
		return nil, &RuleError{Rule: "R14", Msg: err.Error()}
	}
	if len(data) == 0 {
		return nil, &RuleError{Rule: "R14", Msg: "вложение пустое"}
	}
	if len(data) > MaxAttachment {
		return nil, &RuleError{Rule: "R14", Msg: fmt.Sprintf("вложение больше %d МБ", MaxAttachment>>20)}
	}
	path := row.Dir + "/" + AttachmentName(file, safe)
	if tree, _, err := TipTree(repo); err == nil {
		if _, found, _ := FileContent(tree, path); found {
			return nil, &RuleError{Rule: "R14", Msg: "вложение " + safe + " уже есть у письма " + file + " (--name другое)", Conflict: true}
		}
	}
	msg := fmt.Sprintf("[aixchange] attach %s: %s", file, safe)
	if _, err := s.apply(ctx, slug, repo, id, map[string][]byte{path: data}, msg); err != nil {
		return nil, err
	}
	return &Attachment{Name: safe, Path: path, Size: int64(len(data))}, nil
}

// LetterAttachments — вложения письма по индексу: файлы остаются в каталоге, куда их положили, а письмо
// после claim или release лежит уже в другом — поиск «рядом с письмом» их терял.
func (s *Service) LetterAttachments(ctx context.Context, slug, file string) []Attachment {
	rows, err := s.Store.ListAttachments(ctx, slug, file)
	if err != nil {
		return nil
	}
	out := make([]Attachment, 0, len(rows))
	for _, r := range rows {
		out = append(out, Attachment{Name: r.Name, Path: r.Path, Size: r.Size})
	}
	return out
}

// AttachmentContent — содержимое вложения name письма file.
func (s *Service) AttachmentContent(ctx context.Context, slug string, tree *object.Tree, file, name string) (string, bool) {
	for _, a := range s.LetterAttachments(ctx, slug, file) {
		if a.Name == name {
			content, ok, _ := FileContent(tree, a.Path)
			return content, ok
		}
	}
	return "", false
}

// BackfillAttachments наполняет индекс вложений по дереву хаба — один раз для хабов, проиндексированных до
// появления таблицы вложений. Возвращает, сколько файлов нашёл.
func (s *Service) BackfillAttachments(ctx context.Context, slug string) (int, error) {
	rows, counted, err := s.Store.CountAttachmentRows(ctx, slug)
	if err != nil || rows > 0 || counted == 0 {
		return 0, err
	}
	repo, err := s.Open(slug)
	if err != nil {
		return 0, err
	}
	tree, _, err := TipTree(repo)
	if err != nil {
		return 0, nil // пустой хаб
	}
	n := 0
	err = tree.Files().ForEach(func(f *object.File) error {
		loc, ok := ParsePath(f.Name)
		if !ok || !IsAttachmentFile(loc.Base) {
			return nil
		}
		letter, name, ok := SplitAttachment(loc.Base)
		if !ok {
			return nil
		}
		n++
		return s.Store.PutAttachment(ctx, slug, letter, name, f.Name, f.Size, "")
	})
	return n, err
}

// XchgAttachments — вложения импортированных писем: поле attachments: в шапке письма ссылается на
// refs/xchg/att/<хеш>. Ещё не загруженные (ссылки нет) пропускаются. Path у таких вложений — «att:<хеш>».
func XchgAttachments(repo *git.Repository, content string) []Attachment {
	m, err := ParseMessage(content)
	if err != nil || m.Attachments == "" {
		return nil
	}
	var out []Attachment
	for _, a := range ParseAttRefs(m.Attachments) {
		name, size, _, err := AttBlob(repo, a.Hash)
		if err != nil {
			continue
		}
		if a.Name != "" {
			name = a.Name
		}
		out = append(out, Attachment{Name: name, Path: "att:" + a.Hash, Size: size})
	}
	return out
}

// ReadAttachment — содержимое вложения: файл рядом с письмом (путь в дереве) или вложение из шапки (att:<хеш>).
func ReadAttachment(repo *git.Repository, tree *object.Tree, a Attachment) (string, bool) {
	if h, ok := strings.CutPrefix(a.Path, "att:"); ok {
		_, _, read, err := AttBlob(repo, h)
		if err != nil {
			return "", false
		}
		rc, err := read()
		if err != nil {
			return "", false
		}
		defer rc.Close()
		b, err := io.ReadAll(io.LimitReader(rc, MaxAttachment+1))
		return string(b), err == nil
	}
	content, ok, _ := FileContent(tree, a.Path)
	return content, ok
}

// AllAttachments — вложения письма обоих видов: файлы рядом с письмом (по индексу) и названные в шапке.
func (s *Service) AllAttachments(ctx context.Context, slug string, repo *git.Repository, file, content string) []Attachment {
	out := s.LetterAttachments(ctx, slug, file)
	seen := map[string]bool{}
	for _, a := range out {
		seen[a.Name] = true
	}
	for _, a := range XchgAttachments(repo, content) {
		if !seen[a.Name] {
			out = append(out, a)
			seen[a.Name] = true
		}
	}
	return out
}
