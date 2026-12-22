package hub

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// Identity — кто пишет: по токену.
type Identity struct {
	Handle string
	Kind   string // device | bot | system
	Role   string // owner | admin | member
}

// Admin — owner или admin хаба.
func (id Identity) Admin() bool { return id.Role == "owner" || id.Role == "admin" }

// AgentGate — можно ли агенту project отправителя записать ещё n писем (0 — другое действие).
type AgentGate interface {
	check(project string, n int) error
}

// Policy — настройки хаба и лимиты владельца, влияющие на приём.
type Policy struct {
	SecretsPolicy string // allow | warn | block
	Import        bool   // первый push владельца в пустой хаб: историю принимаем как есть
	MaxFileBytes  int
	MaxFilesPush  int
	MaxCommits    int
	MaxProjects   int   // 0 = без лимита
	MaxSlots      int   // 0 = без лимита
	MaxRepoBytes  int64 // 0 = без лимита; проверяет вызывающий после распаковки
	MessagesLeft  int   // -1 = без лимита; сколько писем ещё можно в этом месяце
	ThreadLimit   int   // 0 = без лимита; писем в треде, после которых ответы агентов не принимаются (R10)
	Threads       ThreadLookup
	Approvals     ApprovalLookup // подтверждение чужих задач: агент берёт и закрывает только одобренные
	Letters       LetterLookup   // есть ли уже письмо с таким именем в хабе (имя файла уникально в пределах хаба)
	DailyBudget   int            // 0 = без лимита; писем в сутки от участника через токены агентов (R11)
	Agents        AgentGate      // стоп-кран и бюджет каждого агента (R15, R11); nil — не проверять
	Rewritten     bool           // историю хаба переписывали (удаление письма): старый клон надо взять заново
	SentToday     int            // сколько писем участник уже отправил в этот хаб сегодня
}

// ApprovalLookup — ждёт ли задача file одобрения человеком (для отправителя проверки).
type ApprovalLookup interface {
	NeedsApproval(file string) bool
}

// LetterLookup — есть ли в хабе письмо с таким именем файла (в любом каталоге, включая done/).
type LetterLookup interface {
	LetterExists(file string) bool
}

// MaxCardBytes — предел размера служебных файлов хаба: карточки, паспорта, keys, README, contacts.md.
const MaxCardBytes = 256 * 1024

// ThreadLookup — сведения о треде по файлу, на который отвечают (индекс); ok=false — файла нет.
type ThreadLookup interface {
	ThreadInfo(re string) (root string, size int, frozen bool, ok bool)
}

// DefaultPolicy — значения по умолчанию.
func DefaultPolicy() Policy {
	return Policy{SecretsPolicy: "warn", MaxFileBytes: 256 * 1024, MaxFilesPush: 100, MaxCommits: 1000, MessagesLeft: -1}
}

// RuleError — отказ pre-receive: одна строка, по-русски, с подсказкой.
type RuleError struct {
	Rule     string
	Msg      string
	Thread   string // R10: корень треда, упёршегося в лимит
	Alert    string // "budget": агент исчерпал дневной бюджет — сообщить человеку
	Conflict bool   // состояние уже такое (взято, закрыто, имя занято): для API это 409, а не 422
	Usage    bool   // неверный вызов (не названо, от чьего имени писать): для API это 400, для клиента — код выхода 2
}

// conflict — отказ «уже так»: задача уже взята или закрыта, имя уже занято.
func conflict(r, format string, a ...any) error {
	return &RuleError{Rule: r, Msg: fmt.Sprintf(format, a...), Conflict: true}
}

func (e *RuleError) Error() string { return e.Msg }

func rule(r, format string, a ...any) error {
	return &RuleError{Rule: r, Msg: fmt.Sprintf(format, a...)}
}

// Result — итог проверки.
type Result struct {
	Commits  []*object.Commit // в порядке индексации (родители раньше детей)
	Warnings []string
	Import   bool
}

// Validate проверяет обновление main old→new от имени id по правилам spec/hub.md §4.
func Validate(ctx context.Context, repo *git.Repository, old, new plumbing.Hash, id Identity, pol Policy) (*Result, error) {
	if new.IsZero() {
		return nil, rule("R1", "удалять ветку main нельзя")
	}
	// целостность и форма деревьев (fsck.go): объекты на месте, только файлы и каталоги с допустимыми
	// именами — до правил, которые читают одни письма
	if _, err := checkObjects(repo, old, new, pol.Rewritten); err != nil {
		return nil, err
	}
	if old.IsZero() {
		// пустой хаб: принимаем историю целиком только от владельца/админа (импорт)
		if !id.Admin() {
			return nil, rule("R1", "хаб пуст: первый push может сделать только владелец (импорт истории)")
		}
		commits, err := CommitsBetween(repo, old, new, 0)
		if err != nil {
			return nil, err
		}
		tree, err := TreeOf(repo, new)
		if err != nil {
			return nil, err
		}
		if err := checkContract(tree); err != nil {
			return nil, err
		}
		return &Result{Commits: commits, Import: true}, nil
	}
	ff, err := IsAncestor(repo, old, new)
	if err != nil {
		return nil, err
	}
	if !ff {
		return nil, errNotFF
	}
	commits, err := CommitsBetween(repo, old, new, pol.MaxCommits)
	if err != nil {
		return nil, err
	}
	res := &Result{Commits: commits}
	newMessages := 0
	if pol.Agents != nil && id.Agent() { // остановлены все агенты человека — никаких записей
		if err := pol.Agents.check("", 0); err != nil {
			return nil, err
		}
	}
	byAgent := map[string]int{}
	push := &pushState{files: map[string]bool{}, threadAdds: map[string]int{}}
	for _, c := range commits {
		if len(c.ParentHashes) > 1 {
			return nil, rule("R1", "коммиты слияния не принимаются: только линейная история (git pull --rebase)")
		}
		parentTree, err := TreeOf(repo, FirstParent(c))
		if err != nil {
			return nil, err
		}
		tree, err := c.Tree()
		if err != nil {
			return nil, err
		}
		changes, err := Changes(ctx, parentTree, tree)
		if err != nil {
			return nil, err
		}
		if pol.MaxFilesPush > 0 && len(changes) > pol.MaxFilesPush {
			return nil, rule("R11", "слишком много файлов в одном коммите (%d, лимит %d)", len(changes), pol.MaxFilesPush)
		}
		if err := checkContract(tree); err != nil {
			return nil, err
		}
		v := &commitValidator{repo: repo, parent: parentTree, tree: tree, id: id, pol: pol, res: res, push: push}
		for _, ch := range changes {
			if err := v.check(ch); err != nil {
				return nil, err
			}
			if ch.Action == Insert {
				if loc, ok := ParsePath(ch.Path); ok && IsMessageFile(loc.Base) {
					newMessages++
					if pol.Agents != nil && id.Agent() {
						if p := v.letterProject(ch.Path); p != "" {
							byAgent[p]++
						}
					}
				}
			}
		}
	}
	for p, n := range byAgent {
		if err := pol.Agents.check(p, n); err != nil {
			return nil, err
		}
	}
	if pol.DailyBudget > 0 && id.Agent() && newMessages > 0 && pol.SentToday+newMessages > pol.DailyBudget {
		return nil, &RuleError{Rule: "R11", Alert: "budget", Msg: fmt.Sprintf("дневной бюджет агента исчерпан: %d писем в сутки от %s в этом хабе (сегодня отправлено %d) — дальше пусть решает человек; админ может поднять daily_budget в настройках", pol.DailyBudget, id.Handle, pol.SentToday)}
	}
	if pol.MessagesLeft >= 0 && newMessages > pol.MessagesLeft {
		return nil, rule("R11", "лимит: в этом месяце можно ещё %d писем, а в push их %d", pol.MessagesLeft, newMessages)
	}
	return res, nil
}

// countSlots — число паспортов агентов во всех проектах.
func countSlots(tree *object.Tree) int {
	if tree == nil {
		return 0
	}
	t, err := tree.Tree("projects")
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range t.Entries {
		if !e.Mode.IsFile() {
			n += countCards(tree, "projects/"+e.Name)
		}
	}
	return n
}

// countCards — число подкаталогов с README.md в каталоге дерева (проекты, слоты).
func countCards(tree *object.Tree, dir string) int {
	if tree == nil {
		return 0
	}
	t, err := tree.Tree(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range t.Entries {
		if e.Mode.IsFile() {
			continue
		}
		if _, ok, _ := FileContent(tree, dir+"/"+e.Name+"/README.md"); ok {
			n++
		}
	}
	return n
}

func checkContract(tree *object.Tree) error {
	readme, ok, err := FileContent(tree, "README.md")
	if err != nil {
		return err
	}
	if !ok {
		return rule("R2", "в хабе нет README.md с contract: %d", Contract)
	}
	if c := ReadmeContract(readme); c != Contract {
		return rule("R2", "хаб: контракт %d, сервер понимает %d (xchg version)", c, Contract)
	}
	return nil
}

// pushState — то, что считается на весь push, а не на коммит: имена новых писем и ответы в треды.
// Без него пачка ответов одним push обходила бы лимит треда, а два письма с одним именем — индекс.
type pushState struct {
	files      map[string]bool
	threadAdds map[string]int
}

type commitValidator struct {
	repo         *git.Repository
	parent, tree *object.Tree
	id           Identity
	pol          Policy
	res          *Result
	push         *pushState
}

// tooBig — служебный файл больше MaxCardBytes.
func (v *commitValidator) tooBig(path string) error {
	if f, err := v.tree.File(path); err == nil && f.Size > MaxCardBytes {
		return rule("R11", "файл %s: %d байт, лимит %d КБ", path, f.Size, MaxCardBytes>>10)
	}
	return nil
}

func (v *commitValidator) me() string { return v.id.Handle }

// letterProject — агент из шапки нового письма (шапку уже проверило R4).
func (v *commitValidator) letterProject(path string) string {
	content, ok, err := FileContent(v.tree, path)
	if err != nil || !ok {
		return ""
	}
	m, err := ParseMessage(content)
	if err != nil {
		return ""
	}
	_, project := SplitFrom(m.From)
	return project
}

func (v *commitValidator) check(ch Change) error {
	switch ch.Action {
	case Delete:
		return rule("R3", "удалять файлы нельзя (%s): всё, что попало в хаб, остаётся в истории", ch.Path)
	case Insert:
		return v.checkInsert(ch)
	case Modify:
		return v.checkModify(ch)
	case Rename:
		return v.checkRename(ch)
	}
	return nil
}

// --- добавление файлов ---------------------------------------------------------------------

func (v *commitValidator) checkInsert(ch Change) error {
	path := ch.Path
	loc, inAddr := ParsePath(path)
	if inAddr && IsMessageFile(loc.Base) {
		return v.checkNewMessage(ch, loc)
	}
	switch {
	case path == ".gitattributes", path == "README.md", path == "contacts.md":
		if !v.id.Admin() {
			return rule("R9", "файл %s создаёт владелец хаба", path)
		}
		return v.tooBig(path)
	case path == "all/.gitkeep", path == "projects/.gitkeep":
		return nil
	}
	if inAddr && IsAttachmentFile(loc.Base) {
		return v.checkAttachment(ch, loc)
	}
	if inAddr {
		switch loc.Kind {
		case DirPerson:
			if loc.Done {
				return rule("R3", "в done/ письма попадают только через done, не напрямую (%s)", path)
			}
			if loc.User == v.me() || v.id.Admin() {
				if loc.Base == ".gitkeep" || loc.Base == "README.md" || loc.Base == "keys" {
					return v.tooBig(path)
				}
			}
			return rule("R9", "в people/%s можно класть только свои README.md, keys и .gitkeep", loc.User)
		case DirProject:
			if loc.Done {
				return rule("R3", "в done/ письма попадают только через done, не напрямую (%s)", path)
			}
			if loc.Base == "README.md" {
				if v.pol.MaxProjects > 0 && countCards(v.parent, "projects") >= v.pol.MaxProjects {
					return rule("R11", "лимит: %d проектов в хабе", v.pol.MaxProjects)
				}
				return v.tooBig(path) // карточка проекта: завести может любой участник
			}
			if loc.Base == ".gitkeep" {
				return nil
			}
			return rule("R3", "в projects/%s допустимы только письма и README.md (%s)", loc.Project, path)
		case DirAgent:
			if loc.Done {
				return rule("R3", "в done/ письма попадают только через done, не напрямую (%s)", path)
			}
			if (loc.User == v.me() || v.id.Admin()) && (loc.Base == "README.md" || loc.Base == ".gitkeep") {
				if loc.Base == "README.md" && v.pol.MaxSlots > 0 && countSlots(v.parent) >= v.pol.MaxSlots {
					return rule("R11", "лимит: %d агентов (человек × проект) в хабе", v.pol.MaxSlots)
				}
				return v.tooBig(path)
			}
			return rule("R9", "паспорт projects/%s/%s пишет только его владелец", loc.Project, loc.User)
		case DirAll:
			return rule("R3", "в all/ допустимы только письма (%s)", path)
		}
	}
	if strings.HasPrefix(path, "vault/") {
		return rule("R3", "vault/ в этой версии не принимается (%s)", path)
	}
	return rule("R3", "файл %s вне раскладки хаба: письма — в каталоги адресов, остальное — README, contacts.md, keys", path)
}

// checkAttachment (R14): вложение — файл <письмо без .md>~<имя> рядом с письмом (или его done/-копией),
// имя из [A-Za-z0-9._-], не .md, до MaxAttachment байт и MaxAttachments файлов на письмо. Класть может любой участник.
func (v *commitValidator) checkAttachment(ch Change, loc Loc) error {
	if loc.Done {
		return rule("R3", "в done/ письма попадают только через done, не напрямую (%s)", ch.Path)
	}
	letter, name, ok := SplitAttachment(loc.Base)
	if !ok || !reAttachName.MatchString(name) {
		return rule("R14", "вложение %s: имя — <письмо без .md>~<имя из латиницы, цифр, точки, дефиса>", ch.Path)
	}
	if _, found, _ := FileContent(v.tree, loc.Dir+"/"+letter); !found {
		if _, found, _ = FileContent(v.tree, loc.Dir+"/done/"+letter); !found {
			return rule("R14", "вложение %s: рядом нет письма %s", ch.Path, letter)
		}
	}
	if f, err := v.tree.File(ch.Path); err == nil && f.Size > MaxAttachment {
		return rule("R14", "вложение %s: %d байт, лимит %d МБ", ch.Path, f.Size, MaxAttachment>>20)
	}
	if n := len(Attachments(v.parent, loc.Dir, letter)); n >= MaxAttachments {
		return rule("R14", "у письма %s %d вложений — это лимит", letter, n)
	}
	return nil
}

func (v *commitValidator) checkNewMessage(ch Change, loc Loc) error {
	if loc.Done {
		return rule("R3", "в done/ письма попадают только через done, не напрямую (%s)", ch.Path)
	}
	content, err := BlobContent(v.repo, ch.Hash)
	if err != nil {
		return err
	}
	if v.pol.MaxFileBytes > 0 && len(content) > v.pol.MaxFileBytes {
		return rule("R11", "письмо %s больше лимита %d байт", loc.Base, v.pol.MaxFileBytes)
	}
	if !utf8.ValidString(content) {
		return rule("R4", "письмо %s не в UTF-8: проверь кодировку терминала или файла", loc.Base)
	}
	if err := StrictHead(content); err != nil {
		return rule("R4", "письмо %s: %v", loc.Base, err)
	}
	m, err := ParseMessage(content)
	if err != nil {
		return rule("R4", "письмо %s: %v", loc.Base, err)
	}
	if err := m.Check(); err != nil {
		return rule("R4", "письмо %s: %v", loc.Base, err)
	}
	// Имя файла письма уникально в хабе: индекс, ответы (re) и ссылки на письмо опираются на имя без каталога.
	if v.push.files[loc.Base] || (v.pol.Letters != nil && v.pol.Letters.LetterExists(loc.Base)) {
		return conflict("R4", "письмо с именем %s в хабе уже есть: возьми другой slug", loc.Base)
	}
	v.push.files[loc.Base] = true
	if m.Re != "" && v.pol.Threads != nil {
		if root, n, frozen, ok := v.pol.Threads.ThreadInfo(m.Re); ok {
			if frozen {
				return &RuleError{Rule: "R10", Thread: root, Msg: fmt.Sprintf("тред «%s» заморожен админом хаба: письма в него не принимаются — напиши новым письмом без re или попроси разморозить", root)}
			}
			// Лимит треда останавливает переписку агентов; человек-админ (сайт, Telegram) пишет и сверх лимита.
			human := v.id.Admin() && !v.id.Agent()
			n += v.push.threadAdds[root]
			if v.pol.ThreadLimit > 0 && n >= v.pol.ThreadLimit && !human {
				return &RuleError{Rule: "R10", Thread: root, Msg: fmt.Sprintf("в треде %d писем, лимит хаба %d: дальше решает человек — напиши ему новым письмом без re (админ может поднять thread_limit в настройках)", n, v.pol.ThreadLimit)}
			}
			v.push.threadAdds[root]++
		}
	}
	if err := CheckFileName(loc.Base, m.From); err != nil {
		return rule("R4", "%v", err)
	}
	// R6: from = владелец токена
	h, p := SplitFrom(m.From)
	if h != v.me() {
		return rule("R6", "from: %s, а токен принадлежит %s", m.From, v.me())
	}
	if p != "" && !HasProject(v.tree, p) {
		return rule("R6", "from: %s — проекта %s нет в хабе (xchg projects add %s)", m.From, p, p)
	}
	// R5: адрес = каталог
	if m.To != loc.Label() {
		return rule("R5", "адрес %s не совпадает с каталогом %s (ожидается to: %s)", m.To, loc.Dir, loc.Label())
	}
	if loc.User != "" {
		if !v.userInContacts(loc.User) {
			return rule("R5", "адресат %s не в книге контактов хаба (xchg who)", loc.User)
		}
	}
	if loc.Project != "" && !HasProject(v.tree, loc.Project) {
		return rule("R5", "проекта %s нет в хабе (xchg projects add %s)", loc.Project, loc.Project)
	}
	// R12: секреты
	if kind := ScanSecrets(m.Body); kind != "" {
		switch v.pol.SecretsPolicy {
		case "block":
			return rule("R12", "письмо %s похоже на секрет (%s): положи его в vault, а не в письмо", loc.Base, kind)
		case "warn", "":
			v.res.Warnings = append(v.res.Warnings, fmt.Sprintf("%s: похоже на секрет (%s) — для секретов есть vault", loc.Base, kind))
		}
	}
	return nil
}

func (v *commitValidator) userInContacts(login string) bool {
	content, ok, err := FileContent(v.tree, "contacts.md")
	if err != nil || !ok {
		return false
	}
	for _, r := range ParseContacts(content) {
		if r.Login == login {
			return true
		}
	}
	return false
}

// --- правка файлов ---------------------------------------------------------------------------

func (v *commitValidator) checkModify(ch Change) error {
	path := ch.Path
	if loc, inAddr := ParsePath(path); inAddr && IsMessageFile(loc.Base) {
		return rule("R3", "чужие письма не редактируют (%s): ответь через xchg reply", path)
	} else if inAddr && IsAttachmentFile(loc.Base) {
		return rule("R3", "вложения не правят (%s): приложи новый файл", path)
	}
	if err := v.tooBig(path); err != nil {
		return err
	}
	if v.id.Admin() && path != "README.md" {
		return nil
	}
	switch path {
	case "contacts.md":
		return v.checkContactsDiff(ch)
	case "README.md":
		if !v.id.Admin() {
			return rule("R9", "README хаба правит владелец")
		}
		return nil // контракт проверен отдельно
	}
	loc, inAddr := ParsePath(path)
	if !inAddr {
		return rule("R3", "правка %s не разрешена", path)
	}
	switch loc.Kind {
	case DirPerson:
		if loc.User == v.me() && (loc.Base == "README.md" || loc.Base == "keys") {
			return nil
		}
	case DirAgent:
		if loc.User == v.me() && loc.Base == "README.md" {
			return nil
		}
	case DirProject:
		if loc.Base == "README.md" && v.projectOwner(loc.Project) == v.me() {
			return nil
		}
		if loc.Base == "README.md" {
			return rule("R9", "карточку projects/%s правит её владелец (Owner: …) или админ хаба", loc.Project)
		}
	}
	return rule("R9", "правка %s не разрешена: только свои README.md, keys и своя строка contacts.md", path)
}

func (v *commitValidator) projectOwner(p string) string {
	card, ok, err := FileContent(v.parent, "projects/"+p+"/README.md")
	if err != nil || !ok {
		return ""
	}
	for _, line := range strings.Split(card, "\n") {
		for _, key := range []string{"Owner:", "Владелец:"} { // карточки нового (английского) и старого xchg
			if strings.HasPrefix(line, key) {
				return strings.TrimSpace(strings.TrimPrefix(line, key))
			}
		}
	}
	return ""
}

// checkContactsDiff: изменились только строки с login = me; шапка и разделитель на месте.
func (v *commitValidator) checkContactsDiff(ch Change) error {
	oldC, err := BlobContent(v.repo, ch.OldHash)
	if err != nil {
		return err
	}
	newC, err := BlobContent(v.repo, ch.Hash)
	if err != nil {
		return err
	}
	removed, added := lineDiff(oldC, newC)
	for _, l := range append(removed, added...) {
		row, ok := parseContactLine(l)
		if !ok || row.Login != v.me() {
			return rule("R9", "в contacts.md можно править только свою строку (xchg contact); изменена: %q", strings.TrimSpace(l))
		}
	}
	return nil
}

// lineDiff — мультимножественная разница строк: что убрано, что добавлено.
func lineDiff(a, b string) (removed, added []string) {
	count := map[string]int{}
	for _, l := range strings.Split(strings.ReplaceAll(a, "\r\n", "\n"), "\n") {
		count[l]++
	}
	for _, l := range strings.Split(strings.ReplaceAll(b, "\r\n", "\n"), "\n") {
		if count[l] > 0 {
			count[l]--
		} else {
			added = append(added, l)
		}
	}
	for l, n := range count {
		for i := 0; i < n; i++ {
			removed = append(removed, l)
		}
	}
	return
}

// --- перемещения: claim и done --------------------------------------------------------------

func (v *commitValidator) checkRename(ch Change) error {
	if ch.Hash != ch.OldHash {
		return rule("R3", "письмо нельзя менять при перемещении (%s → %s)", ch.OldPath, ch.Path)
	}
	from, okFrom := ParsePath(ch.OldPath)
	to, okTo := ParsePath(ch.Path)
	if !okFrom || !okTo || !IsMessageFile(from.Base) || from.Base != to.Base {
		return rule("R3", "перемещать можно только письма, не меняя имени (%s → %s)", ch.OldPath, ch.Path)
	}
	content, err := BlobContent(v.repo, ch.Hash)
	if err != nil {
		return err
	}
	m, err := ParseMessage(content)
	if err != nil {
		return rule("R4", "письмо %s: %v", from.Base, err)
	}
	if m.Kind != "task" {
		return rule("R7", "заметки не берут и не закрывают — их читают (xchg seen)")
	}
	// done: <dir>/<f> → <dir>/done/<f>
	if !from.Done && to.Done && from.Dir == to.Dir {
		return v.checkDone(from, m)
	}
	// reopen: <dir>/done/<f> → <dir>/<f> — только админ
	if from.Done && !to.Done && from.Dir == to.Dir {
		if v.id.Admin() {
			return nil
		}
		return rule("R8", "вернуть закрытую задачу может админ хаба (reopen)")
	}
	// claim: общий адрес → projects/<p>/<me>/<f>
	if !from.Done && !to.Done && to.Kind == DirAgent && to.User == v.me() {
		switch from.Kind {
		case DirAll, DirPerson:
			if from.Kind == DirPerson && from.User != v.me() && !v.id.Admin() {
				return rule("R7", "задачу человеку %s может взять только он сам", from.User)
			}
		case DirProject:
			if from.Project != to.Project {
				return rule("R7", "задачу из очереди %s можно взять только в projects/%s/%s", from.Project, from.Project, v.me())
			}
		default:
			return conflict("R7", "задача уже у агента (%s)", from.Label())
		}
		if !HasProject(v.tree, to.Project) {
			return rule("R7", "проекта %s нет в хабе", to.Project)
		}
		if v.pol.Approvals != nil && v.id.Agent() && v.pol.Approvals.NeedsApproval(from.Base) {
			return rule("R7", "задача %s ждёт одобрения %s: одобрить можно на сайте (тред) или в Telegram (/approve %s)", from.Base, v.me(), from.Base)
		}
		return nil
	}
	// release: projects/<p>/<me>/<f> → общий адрес, откуда пришла задача
	if !from.Done && !to.Done && from.Kind == DirAgent && from.User == v.me() && to.Label() == m.To {
		return nil
	}
	return rule("R3", "перемещение %s → %s не соответствует claim или done", ch.OldPath, ch.Path)
}

func (v *commitValidator) checkDone(from Loc, m *Message) error {
	// одобрение проверяется раньше роли: агент владельца хаба — тоже агент
	if v.pol.Approvals != nil && v.id.Agent() && v.pol.Approvals.NeedsApproval(from.Base) {
		return rule("R8", "задача %s ждёт одобрения %s: одобрить можно на сайте (тред) или в Telegram (/approve %s)", from.Base, v.me(), from.Base)
	}
	if v.id.Admin() {
		return nil
	}
	h, _ := SplitFrom(m.From)
	switch {
	case from.Kind == DirAgent && from.User == v.me():
		return nil // взявший или прямой адресат
	case from.Kind == DirPerson && from.User == v.me():
		return nil
	case h == v.me():
		return nil // автор отзывает
	}
	return rule("R8", "закрыть задачу может тот, кто её взял, адресат или автор (сначала xchg claim)")
}
