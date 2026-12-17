package hub

import "testing"

func TestParseAddr(t *testing.T) {
	resolve := ResolverFromContacts(ParseContacts(ContactsHeader + "| alice | Alice |  | a@x |\n| bob | Борис Петров | боря, bobby | b@x |\n"))
	has := func(p string) bool { return p == "api" || p == "web" }
	cases := []struct {
		spec, label, dir string
		ok               bool
	}{
		{"all", "all", "all", true},
		{"@api", "@api", "projects/api", true},
		{"bob", "bob", "people/bob", true},
		{"@api:bob", "@api:bob", "projects/api/bob", true},
		{"bob:@api", "@api:bob", "projects/api/bob", true},
		{"боря", "bob", "people/bob", true},
		{"Борис Петров", "bob", "people/bob", true},
		{"BOBBY:@web", "@web:bob", "projects/web/bob", true},
		{"me", "alice", "people/alice", true},
		{"@api:me", "@api:alice", "projects/api/alice", true},
		{"@nope", "", "", false},
		{"nobody", "", "", false},
		{"all:bob", "", "", false},
		{"@api:@web", "", "", false},
	}
	for _, c := range cases {
		a, err := ParseAddr(c.spec, "alice", resolve, has)
		if (err == nil) != c.ok {
			t.Errorf("%q: ok=%v, err=%v", c.spec, err == nil, err)
			continue
		}
		if !c.ok {
			continue
		}
		if a.Label() != c.label || a.Dir() != c.dir {
			t.Errorf("%q: label=%s dir=%s, want %s %s", c.spec, a.Label(), a.Dir(), c.label, c.dir)
		}
	}
}

func TestLabelFor(t *testing.T) {
	l, _ := ParsePath("people/alice/x.md")
	if LabelFor(l, "alice") != "me" || LabelFor(l, "bob") != "alice" {
		t.Error("people label")
	}
	l, _ = ParsePath("projects/api/alice/x.md")
	if LabelFor(l, "alice") != "@api:me" || LabelFor(l, "bob") != "@api:alice" {
		t.Error("agent label")
	}
}
