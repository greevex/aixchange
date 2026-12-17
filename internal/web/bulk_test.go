package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// Задачи закрываются пачкой («Закрыть отмеченные»), ответом с галочкой «и закрыть», а пришедшее после
// прошлого визита помечается «новое».
func TestBulkCloseReplyCloseAndNew(t *testing.T) {
	ctx := context.Background()
	e := newTeamEnv(t)
	alice, dave := e.login("alice"), e.login("dave")
	// первый визит dave: ничего не «новое», визит запомнен
	if body := e.do("GET", "/inbox", dave, nil).Body.String(); strings.Contains(body, `class="pill new"`) {
		t.Fatalf("первый визит — всё новое:\n%s", body)
	}
	var files []string
	for _, s := range []string{"t1", "t2", "t3"} {
		if code, msg := e.fetch("/h/team/send", alice, url.Values{"to": {"dave"}, "kind": {"task"}, "slug": {s}, "title": {"Задача " + s}}); code != http.StatusOK {
			t.Fatalf("задача %s: %d %s", s, code, msg)
		}
	}
	rows, _ := e.st.ListMessages(ctx, "team", 10)
	for _, r := range rows {
		files = append(files, r.File)
	}
	if len(files) != 3 {
		t.Fatalf("задач: %d", len(files))
	}
	body := e.do("GET", "/inbox", dave, nil).Body.String()
	mustContain(t, body, `class="pill new"`, "пришло с прошлого визита: 3", `class="pick"`, `id="bulk"`)
	// второй показ — уже не новое
	if body := e.do("GET", "/inbox", dave, nil).Body.String(); strings.Contains(body, "пришло с прошлого визита") {
		t.Errorf("новое после повторного визита")
	}
	// чужому хабу и мусору — отказ по каждому, свои две закрываются
	form := url.Values{"csrf": {e.csrf(dave)}, "do": {"done"}, "back": {"/inbox?f=mine"}, "f": {"team:" + files[0], "team:" + files[1], "nohub:x.md", "team:../x"}}
	w := e.do("POST", "/inbox/bulk", dave, form)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/inbox?f=mine" {
		t.Fatalf("bulk: %d %s", w.Code, w.Header().Get("Location"))
	}
	mustContain(t, e.flash(dave, "/inbox"), "закрыто задач: 2")
	for _, f := range files[:2] {
		if r, _ := e.st.GetMessage(ctx, "team", f); r == nil || r.Status != "done" {
			t.Errorf("%s не закрыта: %+v", f, r)
		}
	}
	// без csrf — 403; чужой адрес возврата — во входящие
	if w := e.do("POST", "/inbox/bulk", dave, url.Values{"do": {"done"}, "f": {"team:" + files[2]}}); w.Code != http.StatusForbidden {
		t.Errorf("bulk без csrf: %d", w.Code)
	}
	if bulkBack("https://evil.example/") != "/inbox" || bulkBack("//evil") != "/inbox" || bulkBack("/h/team?f=open") != "/h/team?f=open" {
		t.Errorf("bulkBack пропускает чужой адрес")
	}
	// ответ с галочкой «и закрыть»: ответ — сообщение автору, задача закрыта
	page := e.do("GET", "/h/team/m/"+files[2], dave, nil).Body.String()
	mustContain(t, page, `name="close"`, `value="note" checked`)
	code, msg := e.fetch("/h/team/send", dave, url.Values{"to": {"alice"}, "kind": {"note"}, "re": {files[2]}, "title": {"Готово"}, "body": {"сделал"}, "close": {"1"}})
	if code != http.StatusOK || !strings.Contains(msg, "задача закрыта") {
		t.Fatalf("ответ и закрыть: %d %s", code, msg)
	}
	if r, _ := e.st.GetMessage(ctx, "team", files[2]); r == nil || r.Status != "done" {
		t.Errorf("задача после ответа с галочкой: %+v", r)
	}
}
