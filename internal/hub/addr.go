package hub

import (
	"fmt"
	"strings"

	"github.com/go-git/go-git/v5/plumbing/object"
)

// Addr — разобранный адрес письма.
type Addr struct {
	Kind    DirKind
	Project string
	User    string
}

// Label — каноническая метка: all | @p | user | @p:user.
func (a Addr) Label() string {
	return Loc{Kind: a.Kind, Project: a.Project, User: a.User}.Label()
}

// Dir — каталог адреса в репозитории.
func (a Addr) Dir() string {
	switch a.Kind {
	case DirAll:
		return "all"
	case DirPerson:
		return "people/" + a.User
	case DirProject:
		return "projects/" + a.Project
	case DirAgent:
		return "projects/" + a.Project + "/" + a.User
	}
	return ""
}

// UserResolver находит логин участника по логину, имени или алиасу.
type UserResolver func(query string) (login string, ok bool)

// ParseAddr разбирает адрес в стиле xchg: части через «:», порядок не важен,
// «all», «@проект», «человек», «me»; resolve отвечает за книгу контактов,
// hasProject — за существование проекта.
func ParseAddr(spec, me string, resolve UserResolver, hasProject func(string) bool) (Addr, error) {
	var a Addr
	allFlag := false
	user := ""
	for _, part := range strings.Split(spec, ":") {
		part = strings.TrimSpace(part)
		switch {
		case part == "":
		case part == "all":
			allFlag = true
		case strings.HasPrefix(part, "@"):
			if a.Project != "" {
				return a, fmt.Errorf("в адресе %q два проекта", spec)
			}
			a.Project = strings.TrimPrefix(part, "@")
		default:
			if user != "" {
				return a, fmt.Errorf("в адресе %q два человека", spec)
			}
			user = part
		}
	}
	if allFlag && (a.Project != "" || user != "") {
		return a, fmt.Errorf("адрес «all» не сочетается с проектом или человеком")
	}
	if a.Project != "" {
		if !ValidProject(a.Project) {
			return a, fmt.Errorf("имя проекта %q: только [a-z0-9._-]", a.Project)
		}
		if !hasProject(a.Project) {
			return a, fmt.Errorf("нет проекта «%s» в хабе (xchg projects add %s)", a.Project, a.Project)
		}
	}
	if user != "" {
		if user == "me" {
			a.User = me
		} else if login, ok := resolve(user); ok {
			a.User = login
		} else {
			return a, fmt.Errorf("адресат «%s» не найден в книге контактов (xchg who)", user)
		}
	}
	switch {
	case a.Project != "" && a.User != "":
		a.Kind = DirAgent
	case a.Project != "":
		a.Kind = DirProject
	case a.User != "":
		a.Kind = DirPerson
	default:
		a.Kind = DirAll
	}
	return a, nil
}

// ResolverFromContacts строит UserResolver по книге контактов: сначала точный логин,
// потом имя, слова имени и алиасы без учёта регистра — как resolve_user в xchg.
func ResolverFromContacts(rows []ContactRow) UserResolver {
	return func(q string) (string, bool) {
		q = strings.TrimSpace(q)
		lq := strings.ToLower(q)
		for _, r := range rows {
			if r.Login == q {
				return r.Login, true
			}
		}
		for _, r := range rows {
			cands := []string{r.Name}
			cands = append(cands, strings.Fields(r.Name)...)
			for _, al := range strings.Split(r.Aliases, ",") {
				cands = append(cands, strings.TrimSpace(al))
			}
			for _, c := range cands {
				if c != "" && strings.ToLower(c) == lq {
					return r.Login, true
				}
			}
		}
		return "", false
	}
}

// ContactsOf читает книгу контактов из дерева.
func ContactsOf(tree *object.Tree) []ContactRow {
	content, ok, err := FileContent(tree, "contacts.md")
	if err != nil || !ok {
		return nil
	}
	return ParseContacts(content)
}

// LabelFor — метка адреса относительно me: people/<me> → me, projects/p/<me> → @p:me.
func LabelFor(loc Loc, me string) string {
	switch loc.Kind {
	case DirPerson:
		if loc.User == me {
			return "me"
		}
	case DirAgent:
		if loc.User == me {
			return "@" + loc.Project + ":me"
		}
	}
	return loc.Label()
}
