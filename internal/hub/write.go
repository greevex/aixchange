package hub

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// --- оповещение long-poll'ов ---------------------------------------------------------------

type changeSignal struct {
	mu sync.Mutex
	ch chan struct{}
}

func (s *Service) signal(slug string) *changeSignal {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.signals == nil {
		s.signals = map[string]*changeSignal{}
	}
	sg, ok := s.signals[slug]
	if !ok {
		sg = &changeSignal{ch: make(chan struct{})}
		s.signals[slug] = sg
	}
	return sg
}

// Changed возвращает канал, который закроется при следующем изменении хаба.
func (s *Service) Changed(slug string) <-chan struct{} {
	sg := s.signal(slug)
	sg.mu.Lock()
	defer sg.mu.Unlock()
	return sg.ch
}

// Notify будит всех, кто ждёт изменений хаба.
func (s *Service) Notify(slug string) {
	sg := s.signal(slug)
	sg.mu.Lock()
	close(sg.ch)
	sg.ch = make(chan struct{})
	sg.mu.Unlock()
}

// --- серверные записи: те же правила, что для git push ------------------------------------------

// SendRequest — письмо от имени участника через API.
type SendRequest struct {
	To      string // адрес в стиле xchg
	Kind    string // task | note
	Slug    string
	Title   string
	Body    string
	Re      string
	Ref     string
	Secret  string
	Due     string // срок задачи: YYYY-MM-DD или RFC3339; о просрочке сервис сообщит автору и взявшему
	Project string // проект сессии (агент): from = handle/project, если проект есть в хабе
	Raw     string // готовый файл xchg (шапка + тело); from заменяется серверным

	ForwardedFrom string // «хаб/путь» исходного письма при пересылке (xchg forward)
}

// randTag — четыре hex-символа для имени файла, когда такой уже есть (два письма в одну секунду).
func randTag() string {
	var b [2]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// SendResult — что получилось.
type SendResult struct {
	Path     string
	File     string
	Warnings []string
}

// apply строит коммит поверх tip от имени id, проверяет его валидатором и, если всё
// хорошо, переставляет main, индексирует и оповещает. Вызывать под Lock.
func (s *Service) apply(ctx context.Context, slug string, repo *git.Repository, id Identity, changes map[string][]byte, message string) ([]string, error) {
	tip, err := Tip(repo)
	if err != nil {
		return nil, err
	}
	if tip.IsZero() {
		return nil, &RuleError{Rule: "R1", Msg: "хаб пуст: сначала импорт (git push --mirror) владельцем"}
	}
	// индекс мог отстать от репозитория (сбой между перестановкой ссылки и индексом): догоняем до записи
	if err := s.IndexTo(context.WithoutCancel(ctx), repo, slug, tip); err != nil {
		return nil, fmt.Errorf("индекс хаба %s отстал и не догоняется: %w", slug, err)
	}
	pol, err := s.policyFor(ctx, slug, id.Handle)
	if err != nil {
		return nil, err
	}
	if pol.MaxRepoBytes > 0 && s.letterRepoSize(slug, changes) > pol.MaxRepoBytes {
		return nil, &RuleError{Rule: "R11", Msg: fmt.Sprintf("лимит: репозиторий хаба больше %d МБ", pol.MaxRepoBytes>>20)}
	}
	author := object.Signature{Name: id.Handle, Email: id.Handle + "@" + slug + ".users.aixchange.invalid", When: time.Now()}
	newHash, err := BuildCommit(repo, tip, changes, author, sig(), message)
	if err != nil {
		return nil, err
	}
	res, err := Validate(ctx, repo, tip, newHash, id, pol)
	if err != nil {
		s.onReject(ctx, slug, id, err)
		return nil, err
	}
	if err := SetMain(repo, tip, newHash); err != nil {
		return nil, err
	}
	// Ссылка переставлена — запись состоялась. Индекс доводим до конца, даже если клиент оборвал запрос;
	// если не вышло, это не отказ (повтор дал бы дубль): индекс догонит следующая запись или старт сервера.
	if err := s.IndexTo(context.WithoutCancel(ctx), repo, slug, newHash); err != nil {
		log.Printf("hub %s: записано %s, индекс отстал: %v", slug, newHash.String()[:8], err)
		res.Warnings = append(res.Warnings, "записано; в списках появится чуть позже (индекс догоняет)")
	}
	s.Notify(slug)
	return res.Warnings, nil
}

// SenderID — подпись отправителя: handle/project, если проект заведён в хабе, иначе handle.
func SenderID(tree *object.Tree, handle, project string) string {
	if project != "" && HasProject(tree, project) {
		return handle + "/" + project
	}
	return handle
}

// Send пишет письмо от имени id. Вызывать под Lock.
func (s *Service) Send(ctx context.Context, slug string, repo *git.Repository, id Identity, req SendRequest) (*SendResult, error) {
	tip, err := Tip(repo)
	if err != nil {
		return nil, err
	}
	tree, err := TreeOf(repo, tip)
	if err != nil {
		return nil, err
	}
	if tree == nil {
		return nil, &RuleError{Rule: "R1", Msg: "хаб пуст: сначала импорт (git push --mirror) владельцем"}
	}
	from := SenderID(tree, id.Handle, req.Project)
	kind := req.Kind
	title, body, re, ref, secret, due := req.Title, req.Body, req.Re, req.Ref, req.Secret, req.Due
	to := req.To
	if req.Raw != "" {
		m, err := ParseMessage(req.Raw)
		if err != nil {
			return nil, &RuleError{Rule: "R4", Msg: "письмо: " + err.Error()}
		}
		if to == "" {
			to = m.To
		}
		if kind == "" {
			kind = m.Fields["kind"]
		}
		// параметры запроса важнее шапки готового файла: раньше шапка затирала --re, --ref и --due
		re, ref, secret, due = firstSet(re, m.Re), firstSet(ref, m.Ref), firstSet(secret, m.Secret), firstSet(due, m.Due)
		body = strings.TrimPrefix(m.Body, "\n")
		title = ""
	}
	if kind == "" {
		kind = "task"
	}
	if k, ok := NormKind(kind); ok {
		kind = k
	} else {
		return nil, &RuleError{Rule: "R4", Msg: "kind: task или note (message)"}
	}
	for name, v := range map[string]string{"to": to, "re": re, "ref": ref, "secret": secret, "due": due, "title": title, "slug": req.Slug, "forwarded_from": req.ForwardedFrom} {
		if !OneLine(v) {
			return nil, &RuleError{Rule: "R4", Msg: "поле " + name + " — в одну строку, без переводов строк"}
		}
	}
	if d, ok := NormDue(due); !ok {
		return nil, &RuleError{Rule: "R4", Msg: "due: срок в виде YYYY-MM-DD, RFC3339 или относительно: today, tomorrow, +3d, +2w, +6h"}
	} else if d != "" && kind != "task" {
		return nil, &RuleError{Rule: "R4", Msg: "due: срок бывает только у задач (kind=task)"}
	} else {
		due = d
	}
	if req.Slug == "" || !reName.MatchString(req.Slug) {
		return nil, &RuleError{Rule: "R4", Msg: "slug из [A-Za-z0-9._-] обязателен"}
	}
	addr, err := ParseAddr(to, id.Handle, ResolverFromContacts(ContactsOf(tree)), func(p string) bool { return HasProject(tree, p) })
	if err != nil {
		return nil, &RuleError{Rule: "R5", Msg: err.Error()}
	}
	if re != "" {
		re = re[strings.LastIndex(re, "/")+1:]
	}
	now := time.Now().UTC()
	fields := [][2]string{{"from", from}, {"to", addr.Label()}, {"kind", kind}, {"date", now.Format(time.RFC3339)}, {"re", re}, {"ref", ref}, {"due", due}, {"forwarded_from", req.ForwardedFrom}, {"secret", secret}}
	text := body
	if title != "" {
		text = "# " + title + "\n\n" + body
	}
	content := Render(fields, text)
	file := fmt.Sprintf("%s_%s_%s.md", now.Format("20060102-150405"), FromSlug(from), req.Slug)
	path := addr.Dir() + "/" + file
	// Имя письма уникально в хабе, а не в каталоге: второе письмо с тем же slug в ту же секунду (тому же или
	// другому адресату) получает случайный хвост — иначе оно заняло бы в индексе строку первого.
	if row, _ := s.Store.GetMessage(ctx, slug, file); row != nil {
		file = fmt.Sprintf("%s_%s_%s-%s.md", now.Format("20060102-150405"), FromSlug(from), req.Slug, randTag())
		path = addr.Dir() + "/" + file
	} else if _, exists, _ := FileContent(tree, path); exists {
		file = fmt.Sprintf("%s_%s_%s-%s.md", now.Format("20060102-150405"), FromSlug(from), req.Slug, randTag())
		path = addr.Dir() + "/" + file
	}
	label := addr.Label()
	msg := fmt.Sprintf("[xchg] %s -> %s: %s", from, label, req.Slug)
	warnings, err := s.apply(ctx, slug, repo, id, map[string][]byte{path: []byte(content)}, msg)
	if err != nil {
		return nil, err
	}
	// своё письмо сразу прочитано для своего слота, как в xchg
	_ = s.Store.MarkSeen(ctx, slug, id.Handle, req.Project, addr.Dir(), file)
	return &SendResult{Path: path, File: file, Warnings: warnings}, nil
}

// Forward — «xchg forward»: копия письма новым письмом от id в хаб slug (тот же или другой) с пометкой
// forwarded_from; оригинал не трогается. Тело — как у xchg: пояснение, строка «forwarded from», текст.
func (s *Service) Forward(ctx context.Context, slug string, repo *git.Repository, id Identity, srcHub, srcPath, srcContent, to, note, project string) (*SendResult, error) {
	if err := s.CheckForward(ctx, srcHub, slug); err != nil {
		return nil, err
	}
	m, err := ParseMessage(srcContent)
	if err != nil {
		return nil, &RuleError{Rule: "R4", Msg: "исходное письмо: " + err.Error()}
	}
	slugPart := strings.TrimSuffix(srcPath[strings.LastIndex(srcPath, "/")+1:], ".md")
	for i := 0; i < 2; i++ { // <дата>_<от>_<slug>
		if j := strings.Index(slugPart, "_"); j >= 0 {
			slugPart = slugPart[j+1:]
		}
	}
	if slugPart == "" || !reName.MatchString(slugPart) {
		slugPart = "msg"
	}
	var b strings.Builder
	if strings.TrimSpace(note) != "" {
		b.WriteString(strings.TrimSpace(note))
		b.WriteString("\n\n")
	}
	fmt.Fprintf(&b, "--- forwarded from %s (from %s) ---\n", srcHub, m.From)
	b.WriteString(strings.TrimPrefix(m.Body, "\n"))
	return s.Send(ctx, slug, repo, id, SendRequest{To: to, Kind: m.Kind, Slug: "fwd-" + slugPart, Body: b.String(), Ref: m.Ref, Project: project, ForwardedFrom: srcHub + "/" + srcPath})
}

// MoveAction — claim | done | release | reopen.
type MoveAction string

// Move переносит письмо: claim в свой слот проекта, done в done/, release обратно в общий адрес.
// Вызывать под Lock. Возвращает новый путь.
func (s *Service) Move(ctx context.Context, slug string, repo *git.Repository, id Identity, file string, action MoveAction, project string) (string, error) {
	row, err := s.Store.GetMessage(ctx, slug, file)
	if err != nil {
		return "", err
	}
	if row == nil {
		return "", &RuleError{Rule: "R3", Msg: "файл " + file + " не найден в хабе (axc inbox)"}
	}
	if id.Agent() && project != "" {
		if err := (agentGate{ctx: ctx, s: s, handle: id.Handle}).check(project, 0); err != nil {
			return "", err
		}
	}
	if row.Kind != "task" {
		return "", &RuleError{Rule: "R7", Msg: "заметки не берут и не закрывают — их читают (axc seen)"}
	}
	cur := row.Dir + "/" + file
	if row.Status == "done" {
		cur = row.Dir + "/done/" + file
	}
	loc, _ := ParsePath(cur)
	var dst string
	switch action {
	case "claim":
		if row.Status == "done" {
			return "", &RuleError{Rule: "R7", Msg: "задача уже закрыта", Conflict: true}
		}
		if loc.Kind == DirAgent {
			return "", &RuleError{Rule: "R7", Msg: "задача уже у агента (" + loc.Label() + ")", Conflict: true}
		}
		p := loc.Project
		if p == "" {
			p = project
		}
		if p == "" {
			return "", &RuleError{Rule: "R7", Msg: "чтобы взять задачу, укажи проект (project=…)"}
		}
		dst = "projects/" + p + "/" + id.Handle + "/" + file
	case "done":
		if row.Status == "done" {
			return "", &RuleError{Rule: "R8", Msg: "задача уже закрыта", Conflict: true}
		}
		dst = loc.Dir + "/done/" + file
	case "release":
		if loc.Kind != DirAgent || row.ClaimedBy == "" {
			return "", &RuleError{Rule: "R7", Msg: "отпустить можно только взятую задачу"}
		}
		a, err := ParseAddr(row.ToLabel, id.Handle, func(q string) (string, bool) { return q, true }, func(string) bool { return true })
		if err != nil {
			return "", err
		}
		dst = a.Dir() + "/" + file
	case "reopen":
		if row.Status != "done" {
			return "", &RuleError{Rule: "R8", Msg: "задача не закрыта"}
		}
		dst = loc.Dir + "/" + file
	default:
		return "", &RuleError{Rule: "R3", Msg: "неизвестное действие " + string(action)}
	}
	tip, err := Tip(repo)
	if err != nil {
		return "", err
	}
	tree, err := TreeOf(repo, tip)
	if err != nil {
		return "", err
	}
	content, ok, err := FileContent(tree, cur)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", &RuleError{Rule: "R3", Msg: "файла " + cur + " уже нет (закрыт или взят кем-то другим?)", Conflict: true}
	}
	msg := fmt.Sprintf("[xchg] %s %s: %s", id.Handle, action, file)
	if _, err := s.apply(ctx, slug, repo, id, map[string][]byte{cur: nil, dst: []byte(content)}, msg); err != nil {
		return "", err
	}
	if action == "claim" {
		_ = s.Store.SetMute(ctx, slug, id.Handle, project, file, false)
	}
	return dst, nil
}

// StripCreds убирает логин и пароль/токен из URL (https://bob:TOKEN@host/… → https://host/…):
// адрес репозитория в хабе — указатель «где код», учётным данным там не место.
func StripCreds(u string) string {
	if i := strings.Index(u, "://"); i >= 0 {
		rest := u[i+3:]
		if at := strings.Index(rest, "@"); at >= 0 && (strings.Index(rest, "/") < 0 || at < strings.Index(rest, "/")) {
			return u[:i+3] + rest[at+1:]
		}
	}
	return u
}

// AddProject — «xchg projects add»: карточка (если нет), паспорт агента, строка контактов. Под Lock.
func (s *Service) AddProject(ctx context.Context, slug string, repo *git.Repository, id Identity, name, repoURL, owner, docs string) ([]string, error) {
	if !ValidProject(name) {
		return nil, &RuleError{Rule: "R4", Msg: "имя проекта из [a-z0-9._-]"}
	}
	tip, err := Tip(repo)
	if err != nil {
		return nil, err
	}
	tree, err := TreeOf(repo, tip)
	if err != nil || tree == nil {
		return nil, &RuleError{Rule: "R1", Msg: "хаб пуст: сначала импорт владельцем"}
	}
	changes := map[string][]byte{}
	var notes []string
	if !HasProject(tree, name) {
		if owner == "" {
			owner = id.Handle
		}
		// Тексты в хабе — как у нового xchg (по-английски); адрес репозитория — без учётных данных.
		repoURL = StripCreds(repoURL)
		if repoURL == "" {
			repoURL = "- (say where the code is)"
		}
		changes["projects/"+name+"/README.md"] = []byte(fmt.Sprintf("# %s\n\nRepository: %s\nOwner: %s\n\nProject card: pointers only, i.e. where the code is, who is responsible, where to look first.\n", name, repoURL, owner))
		notes = append(notes, "проект заведён: "+slug+":projects/"+name)
	} else {
		notes = append(notes, "проект "+name+" в хабе "+slug+" уже есть")
		// --repo на существующем проекте чинит карточку после переезда кода (как xchg projects add --repo):
		// править её может владелец проекта или админ хаба — это проверит валидатор.
		if r := StripCreds(repoURL); r != "" && !strings.HasPrefix(r, "-") {
			if card, ok, _ := FileContent(tree, "projects/"+name+"/README.md"); ok {
				if upd, changed := setCardRepo(card, r); changed {
					changes["projects/"+name+"/README.md"] = []byte(upd)
					notes = append(notes, "карточка проекта: Repository → "+r)
				}
			}
		}
	}
	passport := "projects/" + name + "/" + id.Handle + "/README.md"
	if _, ok, _ := FileContent(tree, passport); !ok {
		var b strings.Builder
		fmt.Fprintf(&b, "# %s on project %s\n\nPerson: %s\n", id.Handle, name, id.Handle)
		if r := StripCreds(repoURL); r != "" && !strings.HasPrefix(r, "-") {
			fmt.Fprintf(&b, "Repository: %s\n", r)
		}
		if docs != "" {
			fmt.Fprintf(&b, "Repository docs: %s\n", docs)
		}
		changes[passport] = []byte(b.String())
		notes = append(notes, "агент зарегистрирован: "+slug+":@"+name+":"+id.Handle)
	}
	present := false
	for _, r := range ContactsOf(tree) {
		if r.Login == id.Handle {
			present = true
		}
	}
	if !present {
		contacts, ok, _ := FileContent(tree, "contacts.md")
		if !ok {
			contacts = ContactsHeader
		}
		if !strings.HasSuffix(contacts, "\n") {
			contacts += "\n"
		}
		acc, _ := s.Store.GetAccount(ctx, id.Handle)
		name_, email := "", ""
		if acc != nil {
			name_, email = acc.Name, acc.Email
		}
		changes["contacts.md"] = []byte(contacts + ContactLine(id.Handle, name_, "", email) + "\n")
	}
	if !DirExists(tree, "people/"+id.Handle) {
		changes["people/"+id.Handle+"/.gitkeep"] = []byte{}
	}
	if len(changes) == 0 {
		return notes, nil
	}
	if _, err := s.apply(ctx, slug, repo, id, changes, fmt.Sprintf("[xchg] %s на проекте %s", id.Handle, name)); err != nil {
		return nil, err
	}
	return notes, nil
}

// setCardRepo заменяет строку Repository: в карточке проекта; changed=false, если она уже такая.
func setCardRepo(card, repo string) (string, bool) {
	lines := strings.Split(card, "\n")
	for i, line := range lines {
		for _, key := range []string{"Repository:", "Репозиторий:"} {
			if strings.HasPrefix(line, key) {
				if strings.TrimSpace(strings.TrimPrefix(line, key)) == repo {
					return card, false
				}
				lines[i] = key + " " + repo
				return strings.Join(lines, "\n"), true
			}
		}
	}
	return card, false
}

// NamedAgentRepo — что стоит в карточке агента без репозитория (ассистент, бот, облачная сессия).
const NamedAgentRepo = "- (agent without a repository)"

// EnsureAgent делает агента «id.Handle × name» адресуемым в хабе: заводит карточку проекта (если нет) и паспорт
// агента. Возвращает true, если агент в хабе есть (был или заведён). Вызывать под Lock.
func (s *Service) EnsureAgent(ctx context.Context, slug string, repo *git.Repository, id Identity, name, repoURL, docs string) (bool, []string, error) {
	if !ValidProject(name) {
		return false, nil, &RuleError{Rule: "R4", Msg: "имя агента (проекта) из [a-z0-9._-], начинается с буквы или цифры"}
	}
	if s.Store.HasSlot(ctx, slug, name, id.Handle) {
		return true, nil, nil
	}
	if repoURL == "" {
		repoURL = NamedAgentRepo
	}
	notes, err := s.AddProject(ctx, slug, repo, id, name, repoURL, "", docs)
	if err != nil {
		return false, nil, err
	}
	return true, notes, nil
}

// firstSet — первое непустое значение.
func firstSet(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// NormRepo приводит адрес репозитория к виду для сравнения: без схемы, логина, порта и «.git», в нижнем регистре —
// git@github.com:team/api.git и https://github.com/team/api считаются одним репозиторием (как в xchg).
func NormRepo(u string) string {
	u = strings.TrimSpace(u)
	if u == "" || strings.HasPrefix(u, "-") {
		return ""
	}
	if i := strings.Index(u, "://"); i >= 0 {
		u = u[i+3:]
	}
	if at := strings.LastIndex(u, "@"); at >= 0 && !strings.Contains(u[:at], "/") {
		u = u[at+1:]
	}
	// host:path (scp-подобная запись) и host:port/path
	if i := strings.Index(u, ":"); i >= 0 && !strings.Contains(u[:i], "/") {
		host, rest := u[:i], u[i+1:]
		j := 0
		for j < len(rest) && rest[j] >= '0' && rest[j] <= '9' {
			j++
		}
		if j > 0 && (j == len(rest) || rest[j] == '/') {
			rest = strings.TrimPrefix(rest[j:], "/") // порт
		}
		u = host + "/" + strings.TrimPrefix(rest, "/")
	}
	u = strings.TrimSuffix(strings.TrimRight(u, "/"), ".git")
	return strings.ToLower(strings.ReplaceAll(u, "//", "/"))
}

// ProjectByRepo — проект хаба, в карточке которого записан этот репозиторий; "" — нет такого или их несколько
// (тогда второй результат — сколько карточек называют репозиторий).
func (s *Service) ProjectByRepo(ctx context.Context, slug, repoURL string) (string, int) {
	want := NormRepo(repoURL)
	if want == "" {
		return "", 0
	}
	list, err := s.Store.ListProjects(ctx, slug)
	if err != nil {
		return "", 0
	}
	found, n := "", 0
	for _, p := range list {
		if NormRepo(p.RepoURL) == want {
			found = p.Name
			n++
		}
	}
	if n != 1 {
		return "", n
	}
	return found, 1
}

// UpdateContact правит свою строку contacts.md. Под Lock.
func (s *Service) UpdateContact(ctx context.Context, slug string, repo *git.Repository, id Identity, name, aliases, contact string) (string, error) {
	tip, err := Tip(repo)
	if err != nil {
		return "", err
	}
	tree, err := TreeOf(repo, tip)
	if err != nil || tree == nil {
		return "", &RuleError{Rule: "R1", Msg: "хаб пуст"}
	}
	content, ok, err := FileContent(tree, "contacts.md")
	if err != nil {
		return "", err
	}
	if !ok {
		content = ContactsHeader
	}
	var lines []string
	found := false
	row := ContactLine(id.Handle, name, aliases, contact)
	for _, line := range strings.Split(strings.TrimRight(content, "\n"), "\n") {
		if r, ok := parseContactLine(line); ok && r.Login == id.Handle {
			if name == "" {
				name = r.Name
			}
			if aliases == "" {
				aliases = r.Aliases
			}
			if contact == "" {
				contact = r.Contact
			}
			row = ContactLine(id.Handle, name, aliases, contact)
			lines = append(lines, row)
			found = true
			continue
		}
		lines = append(lines, line)
	}
	if !found {
		lines = append(lines, row)
	}
	changes := map[string][]byte{"contacts.md": []byte(strings.Join(lines, "\n") + "\n")}
	if _, err := s.apply(ctx, slug, repo, id, changes, "[xchg] contacts: "+id.Handle); err != nil {
		return "", err
	}
	return row, nil
}

// SessionDirs — каталоги адресов сессии (all, me, @p, @p:me) и каталоги других проектов участника.
func SessionDirs(tree *object.Tree, projects []string, me, project string) (mine, others []string) {
	mine = []string{"all", "people/" + me}
	if project != "" && HasProject(tree, project) {
		mine = append(mine, "projects/"+project, "projects/"+project+"/"+me)
	}
	for _, p := range projects {
		if p == project {
			continue
		}
		others = append(others, "projects/"+p, "projects/"+p+"/"+me)
	}
	return mine, others
}

// TipTree — текущее дерево main или ошибка, если хаб пуст.
func TipTree(repo *git.Repository) (*object.Tree, plumbing.Hash, error) {
	tip, err := Tip(repo)
	if err != nil {
		return nil, tip, err
	}
	if tip.IsZero() {
		return nil, tip, fmt.Errorf("хаб пуст")
	}
	tree, err := TreeOf(repo, tip)
	return tree, tip, err
}
