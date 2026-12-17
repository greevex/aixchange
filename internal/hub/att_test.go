package hub

import (
	"errors"
	"reflect"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
)

// Шапка attachments: — слова через пробел (xchg делает имя без пробелов сам), имя приводится как в xchg att_name.
func TestParseAttRefs(t *testing.T) {
	h1 := "0123456789abcdef0123456789abcdef01234567"
	h2 := "89abcdef0123456789abcdef0123456789abcdef0123456789abcdef01234567"
	got := ParseAttRefs("att:" + h1 + "/report.pdf  att:" + h2 + "/Отчёт_за_год.txt att:XYZ/bad.txt plain att:" + h1 + "/../../etc/passwd att:" + h1)
	want := []AttRef{{h1, "report.pdf"}, {h2, "Отчёт_за_год.txt"}, {h1, "passwd"}, {h1, "file"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseAttRefs:\n got %+v\nwant %+v", got, want)
	}
	for in, out := range map[string]string{"a b&c.txt": "a_b_c.txt", "..": "file", "": "file", "x//y": "y", `C:\dir\f.txt`: "f.txt", "__a__": "_a_"} {
		if n := AttName(in); n != out {
			t.Errorf("AttName(%q) = %q, ждали %q", in, n, out)
		}
	}
	if _, ok := IsAttRef(plumbing.ReferenceName("refs/xchg/att/" + h1)); !ok {
		t.Error("IsAttRef: ссылка вложения не узнана")
	}
	for _, bad := range []string{"refs/xchg/att/" + h1[:39], "refs/xchg/att/" + h1 + "/x", "refs/heads/main", "refs/xchg/att/" + "0123456789ABCDEF0123456789abcdef01234567"} {
		if _, ok := IsAttRef(plumbing.ReferenceName(bad)); ok {
			t.Errorf("IsAttRef(%q) — не ссылка вложения", bad)
		}
	}
	svc := newHubSvc(t)
	repo, _ := svc.Open("work")
	if _, _, _, err := AttBlob(repo, h1); !errors.Is(err, ErrNoAtt) {
		t.Errorf("AttBlob без ссылки: %v", err)
	}
}
