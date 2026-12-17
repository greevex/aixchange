// Package hub описывает раскладку хаба xchg (contract 6) и всё, что сервис
// делает с репозиторием хаба: разбор писем, проверка push, индексация.
package hub

import (
	"fmt"
	"regexp"
	"strings"
)

// Contract — версия раскладки xchg, которую понимает сервер.
const Contract = 6

var (
	reName    = regexp.MustCompile(`^[A-Za-z0-9._-]+$`) // логин, slug
	reProject = regexp.MustCompile(`^[a-z0-9._-]+$`)
	reStamp   = regexp.MustCompile(`^\d{8}-\d{6}$`)
)

// Зарезервированные имена: не могут быть логином или проектом.
var reserved = map[string]bool{"done": true, "me": true, "all": true, "README.md": true, "login": true}

// Имена устройств Windows: каталог с таким именем ломает checkout у клиента xchg на Windows.
var reservedWin = map[string]bool{"con": true, "prn": true, "aux": true, "nul": true,
	"com1": true, "com2": true, "com3": true, "com4": true, "com5": true, "com6": true, "com7": true, "com8": true, "com9": true,
	"lpt1": true, "lpt2": true, "lpt3": true, "lpt4": true, "lpt5": true, "lpt6": true, "lpt7": true, "lpt8": true, "lpt9": true}

// safeDirName — имя годится для каталога в хабе: начинается с буквы, цифры или «_», не кончается точкой,
// не «.git…» и не имя устройства Windows. Имена «.», «..» и «.git» git принимает в дерево, но клиенты на них падают.
func safeDirName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	c := s[0]
	if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
		return false
	}
	l := strings.ToLower(s)
	if strings.HasSuffix(s, ".") || strings.HasPrefix(l, ".git") || strings.HasSuffix(l, ".lock") {
		return false
	}
	if i := strings.Index(l, "."); i >= 0 {
		l = l[:i] // con.txt — тоже имя устройства
	}
	return !reservedWin[l]
}

// ValidName — логин по правилам xchg (и имя хаба).
func ValidName(s string) bool { return reName.MatchString(s) && !reserved[s] && safeDirName(s) }

// ValidProject — имя проекта (оно же имя агента) по правилам xchg.
func ValidProject(s string) bool { return reProject.MatchString(s) && !reserved[s] && safeDirName(s) }

// DirKind — уровень адреса.
type DirKind int

const (
	DirNone    DirKind = iota
	DirAll             // all/
	DirPerson          // people/<u>/
	DirProject         // projects/<p>/
	DirAgent           // projects/<p>/<u>/
)

// Loc — разобранный путь файла внутри хаба.
type Loc struct {
	Path    string  // исходный путь
	Dir     string  // каталог адреса без done/: all, people/u, projects/p, projects/p/u
	Base    string  // имя файла
	Done    bool    // лежит в done/
	Kind    DirKind // уровень адреса
	Project string
	User    string
}

// Label — каноническая метка адреса каталога: all, u, @p, @p:u.
func (l Loc) Label() string {
	switch l.Kind {
	case DirAll:
		return "all"
	case DirPerson:
		return l.User
	case DirProject:
		return "@" + l.Project
	case DirAgent:
		return "@" + l.Project + ":" + l.User
	}
	return ""
}

// ParsePath разбирает путь файла в каталоге адреса. ok=false — путь не в
// каталоге адреса (README, контакты, ключи, служебные файлы) или некорректен.
func ParsePath(path string) (Loc, bool) {
	parts := strings.Split(path, "/")
	l := Loc{Path: path, Base: parts[len(parts)-1]}
	dirParts := parts[:len(parts)-1]
	if len(dirParts) > 0 && dirParts[len(dirParts)-1] == "done" {
		l.Done = true
		dirParts = dirParts[:len(dirParts)-1]
	}
	switch {
	case len(dirParts) == 1 && dirParts[0] == "all":
		l.Kind = DirAll
	case len(dirParts) == 2 && dirParts[0] == "people":
		l.Kind, l.User = DirPerson, dirParts[1]
	case len(dirParts) == 2 && dirParts[0] == "projects":
		l.Kind, l.Project = DirProject, dirParts[1]
	case len(dirParts) == 3 && dirParts[0] == "projects":
		l.Kind, l.Project, l.User = DirAgent, dirParts[1], dirParts[2]
	default:
		return l, false
	}
	if l.User != "" && !ValidName(l.User) {
		return l, false
	}
	if l.Project != "" && !ValidProject(l.Project) {
		return l, false
	}
	l.Dir = strings.Join(dirParts, "/")
	return l, true
}

// IsMessageFile — имя файла похоже на письмо (не README и не служебный файл).
func IsMessageFile(base string) bool {
	return strings.HasSuffix(base, ".md") && base != "README.md"
}

// FromSlug — часть имени файла, соответствующая from: alice/api → alice-api.
func FromSlug(from string) string { return strings.ReplaceAll(from, "/", "-") }

// CheckFileName сверяет имя файла письма с полем from: YYYYMMDD-HHMMSS_<from>_<slug>.md.
func CheckFileName(base, from string) error {
	if !strings.HasSuffix(base, ".md") {
		return fmt.Errorf("имя файла письма должно заканчиваться на .md: %s", base)
	}
	stem := strings.TrimSuffix(base, ".md")
	i := strings.Index(stem, "_")
	if i < 0 || !reStamp.MatchString(stem[:i]) {
		return fmt.Errorf("плохое имя файла %s: ожидается YYYYMMDD-HHMMSS_<from>_<slug>.md", base)
	}
	rest := stem[i+1:]
	prefix := FromSlug(from) + "_"
	if !strings.HasPrefix(rest, prefix) {
		return fmt.Errorf("имя файла %s не совпадает с from: %s (ожидается …_%s_<slug>.md)", base, from, FromSlug(from))
	}
	slug := strings.TrimPrefix(rest, prefix)
	if !reName.MatchString(slug) {
		return fmt.Errorf("slug в имени файла %s должен быть из [A-Za-z0-9._-]", base)
	}
	return nil
}

// SplitFrom разбирает from: «alice» → (alice, ""), «alice/api» → (alice, api).
func SplitFrom(from string) (handle, project string) {
	if i := strings.Index(from, "/"); i >= 0 {
		return from[:i], from[i+1:]
	}
	return from, ""
}

// ContactRow — строка книги контактов.
type ContactRow struct {
	Login, Name, Aliases, Contact string
	Raw                           string
}

// ParseContacts разбирает contacts.md: таблица | login | имя | алиасы | контакт |.
func ParseContacts(content string) []ContactRow {
	var rows []ContactRow
	for _, line := range strings.Split(content, "\n") {
		row, ok := parseContactLine(line)
		if ok {
			rows = append(rows, row)
		}
	}
	return rows
}

func parseContactLine(line string) (ContactRow, bool) {
	t := strings.TrimRight(line, "\r")
	if !strings.HasPrefix(t, "|") {
		return ContactRow{}, false
	}
	cells := strings.Split(strings.Trim(t, "|"), "|")
	for i := range cells {
		cells[i] = strings.TrimSpace(cells[i])
	}
	if len(cells) < 1 {
		return ContactRow{}, false
	}
	login := cells[0]
	if login == "" || login == "login" || strings.HasPrefix(login, "-") {
		return ContactRow{}, false
	}
	row := ContactRow{Login: login, Raw: t}
	if len(cells) > 1 {
		row.Name = cells[1]
	}
	if len(cells) > 2 {
		row.Aliases = cells[2]
	}
	if len(cells) > 3 {
		row.Contact = cells[3]
	}
	return row, true
}

// ContactsHeader — шапка contacts.md, как её создаёт xchg.
const ContactsHeader = "# Contacts\n\n| login | name | aliases | contact |\n|---|---|---|---|\n"

// ContactLine — строка контакта в формате xchg. Разделитель ячеек и переводы строк из значений убираются:
// иначе именем можно дописать в книгу чужую строку.
func ContactLine(login, name, aliases, contact string) string {
	clean := func(v string) string {
		v = strings.NewReplacer("|", "/", "\r", " ", "\n", " ", "\t", " ").Replace(v)
		return strings.Join(strings.Fields(v), " ")
	}
	return fmt.Sprintf("| %s | %s | %s | %s |", clean(login), clean(name), clean(aliases), clean(contact))
}

// ReadmeContract извлекает contract: N из README хаба (первое вхождение в шапке).
func ReadmeContract(content string) int {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "contract:") {
			var n int
			fmt.Sscanf(strings.TrimSpace(strings.TrimPrefix(line, "contract:")), "%d", &n)
			return n
		}
	}
	return 0
}

// ReadmeField — значение поля шапки README (history:, service:).
func ReadmeField(content, key string) string {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, key+":") {
			return strings.TrimSpace(strings.TrimPrefix(line, key+":"))
		}
	}
	return ""
}
