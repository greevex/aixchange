package gitserver

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/store"
)

// Переговоры upload-pack: multi_ack_detailed + no-done — общие коммиты подтверждаются, «ready» приходит,
// когда общих хватает, и пакет уходит в том же ответе; старый клиент без capabilities получает NAK + пакет.
func TestUploadPackNegotiation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := hub.NewService(st, dir, "https://x.test")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(svc.Register(ctx, "alice", "Alice", "a@x"))
	must(svc.Register(ctx, "bob", "Bob", "b@x"))
	must(svc.CreateHub(ctx, "work", "Work", "immutable", "alice", false))
	must(svc.AddMember(ctx, "work", "bob", "member"))
	tok, err := st.CreateToken(ctx, "alice", "t", "device", "")
	must(err)
	repo, err := svc.Open("work")
	must(err)
	alice := hub.Identity{Handle: "alice", Kind: "device", Role: "owner"}
	var tips []plumbing.Hash
	for i := 0; i < 3; i++ {
		unlock := svc.Lock("work")
		_, err := svc.Send(ctx, "work", repo, alice, hub.SendRequest{To: "bob", Kind: "task", Slug: "t" + strconv.Itoa(i), Title: "x", Body: "y"})
		unlock()
		must(err)
		tip, err := hub.Tip(repo)
		must(err)
		tips = append(tips, tip)
	}
	mux := http.NewServeMux()
	New(svc).Register(mux)
	post := func(body string) (int, string) {
		req := httptest.NewRequest("POST", "/git/work.git/git-upload-pack", strings.NewReader(body))
		req.SetBasicAuth("alice", tok)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	pkt := func(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }
	unknown := "0123456789012345678901234567890123456789"

	// раунд без done: общий have найден, want покрыт → common, ready, NAK, финальный ACK и пакет (no-done)
	code, out := post(pkt("want "+tips[2].String()+" multi_ack_detailed no-done ofs-delta agent=test\n") + "0000" + pkt("have "+tips[0].String()+"\n") + "0000")
	if code != 200 {
		t.Fatalf("status %d: %s", code, out)
	}
	for _, want := range []string{"ACK " + tips[0].String() + " common\n", "ACK " + tips[0].String() + " ready\n", "NAK\n", "ACK " + tips[0].String() + "\n", "PACK"} {
		if !strings.Contains(out, want) {
			t.Errorf("нет %q в ответе:\n%.300q", want, out)
		}
	}
	if strings.Index(out, " ready\n") > strings.Index(out, "PACK") {
		t.Error("ready должен идти до пакета")
	}

	// неизвестный have: ни common, ни ready, только NAK — пакета нет, клиент пришлёт ещё have
	_, out = post(pkt("want "+tips[2].String()+" multi_ack_detailed no-done ofs-delta\n") + "0000" + pkt("have "+unknown+"\n") + "0000")
	if strings.Contains(out, "common") || strings.Contains(out, "ready") || strings.Contains(out, "PACK") || !strings.Contains(out, "NAK\n") {
		t.Errorf("неизвестный have: %.200q", out)
	}

	// свой непосланный коммит и общие в одной порции (git pull --rebase после «ветка ушла вперёд»): общие
	// подтверждаются, но ready нет — значит, нет ни финального ACK, ни пакета: клиент их не ждёт
	mixed := pkt("have "+unknown+"\n") + pkt("have "+tips[1].String()+"\n") + pkt("have "+tips[0].String()+"\n")
	_, out = post(pkt("want "+tips[2].String()+" multi_ack_detailed no-done ofs-delta\n") + "0000" + mixed + "0000")
	if want := pkt("ACK "+tips[1].String()+" common\n") + pkt("ACK "+tips[0].String()+" common\n") + pkt("NAK\n"); out != want {
		t.Errorf("неизвестный have среди общих:\n%.300q\nждали %q", out, want)
	}
	// с done пакет уходит и при неизвестном have: финальный ACK и сразу пакет
	_, out = post(pkt("want "+tips[2].String()+" multi_ack_detailed no-done ofs-delta\n") + "0000" + mixed + pkt("done\n"))
	if !strings.Contains(out, pkt("ACK "+tips[0].String()+"\n")+"PACK") || strings.Contains(out, "ready") {
		t.Errorf("неизвестный have среди общих, done: %.300q", out)
	}
	// multi_ack без detailed: ready в нём нет, поэтому и с no-done пакет — только после done
	_, out = post(pkt("want "+tips[2].String()+" multi_ack no-done ofs-delta\n") + "0000" + pkt("have "+tips[1].String()+"\n") + "0000")
	if want := pkt("ACK "+tips[1].String()+" continue\n") + pkt("NAK\n"); out != want {
		t.Errorf("multi_ack без done: %.300q, ждали %q", out, want)
	}

	// старый клиент без capabilities: done без have → NAK и пакет
	_, out = post(pkt("want "+tips[2].String()+" ofs-delta\n") + "0000" + pkt("done\n"))
	if !strings.HasPrefix(out, pkt("NAK\n")) || !strings.Contains(out, "PACK") {
		t.Errorf("done без have: %.200q", out)
	}

	// multi_ack (не detailed) с have и done: continue, финальный ACK, пакет
	_, out = post(pkt("want "+tips[2].String()+" multi_ack ofs-delta\n") + "0000" + pkt("have "+tips[1].String()+"\n") + pkt("done\n"))
	for _, want := range []string{"ACK " + tips[1].String() + " continue\n", "ACK " + tips[1].String() + "\n", "PACK"} {
		if !strings.Contains(out, want) {
			t.Errorf("multi_ack done: нет %q:\n%.300q", want, out)
		}
	}

	// readyFor: общий предок покрывает want; чужой хеш — нет
	if !readyFor(repo, []plumbing.Hash{tips[2]}, map[plumbing.Hash]bool{tips[0]: true}) {
		t.Error("readyFor: общий предок должен покрывать want")
	}
	if readyFor(repo, []plumbing.Hash{tips[2]}, map[plumbing.Hash]bool{plumbing.NewHash(unknown): true}) {
		t.Error("readyFor: чужой хеш не покрывает want")
	}
}

// upload-pack: строка из пробела не роняет разбор, want — только вершины ссылок и их история, have сверх
// предела отбрасываются, тело больше 8 МБ — отказ, отдач pack не больше семафора (лишним — 503 с Retry-After).
func TestUploadPackLimits(t *testing.T) {
	e := newPushEnv(t)
	first := e.tip()
	unlock := e.svc.Lock("work")
	_, err := e.svc.Send(context.Background(), "work", e.hub(), hub.Identity{Handle: "alice", Kind: "device", Role: "owner"},
		hub.SendRequest{To: "bob", Kind: "task", Slug: "t", Title: "x", Body: "y"})
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	tip := e.tip()
	post := func(mux *http.ServeMux, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/git/work.git/git-upload-pack", strings.NewReader(body))
		req.SetBasicAuth("alice", e.tok)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	clone := func(want string) string { return pkt("want "+want+" ofs-delta\n") + "0000" + pkt("done\n") }

	if rec := post(e.mux, pkt(" ")+clone(tip.String())); rec.Code != 200 || !strings.Contains(rec.Body.String(), "PACK") {
		t.Errorf("строка из пробела: %d %.200q", rec.Code, rec.Body.String())
	}
	for _, bad := range []string{pkt("want\n"), pkt("want nothex\n")} {
		if rec := post(e.mux, bad+"0000"+pkt("done\n")); rec.Code != 400 {
			t.Errorf("плохой want %q: %d", bad, rec.Code)
		}
	}
	// прежняя вершина main — история ссылки (main ушёл вперёд между info/refs и запросом): отдаётся
	if rec := post(e.mux, clone(first.String())); rec.Code != 200 || !strings.Contains(rec.Body.String(), "PACK") {
		t.Errorf("want на историю main: %d %.200q", rec.Code, rec.Body.String())
	}
	// объект хаба, но не вершина и не коммит истории (дерево), и чужой хеш — отказ
	c, _ := object.GetCommit(e.hub().Storer, tip)
	for _, h := range []plumbing.Hash{c.TreeHash, plumbing.NewHash("0123456789abcdef0123456789abcdef01234567")} {
		if rec := post(e.mux, clone(h.String())); rec.Code != 400 || !strings.Contains(rec.Body.String(), "не вершина") {
			t.Errorf("want %s не по ссылке: %d %s", h, rec.Code, rec.Body.String())
		}
	}
	// have сверх предела не учитываются
	var b strings.Builder
	b.WriteString(pkt("want " + tip.String() + "\n"))
	b.WriteString("0000")
	for i := 0; i < maxHaves+50; i++ {
		b.WriteString(pkt("have " + first.String() + "\n"))
	}
	req, err := parseUploadRequest(strings.NewReader(b.String()))
	if err != nil || len(req.haves) != maxHaves {
		t.Errorf("have: %d %v", len(req.haves), err)
	}
	// тело больше 8 МБ
	if rec := post(e.mux, strings.Repeat("0000", maxUploadBody/4+1)); rec.Code != 400 || !strings.Contains(rec.Body.String(), "больше 8 МБ") {
		t.Errorf("большое тело: %d %s", rec.Code, rec.Body.String())
	}
	// семафор занят: pack не собирается, 503 с Retry-After; раунд переговоров без pack идёт
	busy := New(e.svc)
	busy.clones = make(chan struct{})
	busy.cloneWait = 10 * time.Millisecond
	mux := http.NewServeMux()
	busy.Register(mux)
	if rec := post(mux, clone(tip.String())); rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Errorf("семафор: %d %q", rec.Code, rec.Header().Get("Retry-After"))
	}
	unknown := "0123456789012345678901234567890123456789"
	if rec := post(mux, pkt("want "+tip.String()+" multi_ack_detailed ofs-delta\n")+"0000"+pkt("have "+unknown+"\n")+"0000"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "NAK") {
		t.Errorf("переговоры при занятом семафоре: %d %q", rec.Code, rec.Body.String())
	}
	// общий have рядом с неизвестным: пакета в ответе не будет — место в семафоре не нужно
	if rec := post(mux, pkt("want "+tip.String()+" multi_ack_detailed no-done ofs-delta\n")+"0000"+pkt("have "+unknown+"\n")+pkt("have "+first.String()+"\n")+"0000"); rec.Code != 200 || strings.Contains(rec.Body.String(), "PACK") {
		t.Errorf("переговоры с неизвестным have при занятом семафоре: %d %.200q", rec.Code, rec.Body.String())
	}
}
