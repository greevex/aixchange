package gitserver

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/store"
)

// pushEnv — хаб work (alice — владелец, bob — участник) и git smart HTTP над ним.
type pushEnv struct {
	t    *testing.T
	svc  *hub.Service
	mux  *http.ServeMux
	user string // от чьего имени push (по умолчанию alice)
	tok  string
}

func newPushEnv(t *testing.T) *pushEnv {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	svc := hub.NewService(st, dir, "https://x.test")
	for _, err := range []error{
		svc.Register(ctx, "alice", "Alice", "a@x"),
		svc.Register(ctx, "bob", "Bob", "b@x"),
		svc.CreateHub(ctx, "work", "Work", "immutable", "alice", false),
		svc.AddMember(ctx, "work", "bob", "member"),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	tok, err := st.CreateToken(ctx, "alice", "t", "device", "")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	New(svc).Register(mux)
	return &pushEnv{t: t, svc: svc, mux: mux, user: "alice", tok: tok}
}

func (e *pushEnv) hub() *git.Repository {
	e.t.Helper()
	repo, err := e.svc.Open("work")
	if err != nil {
		e.t.Fatal(err)
	}
	return repo
}

func (e *pushEnv) tip() plumbing.Hash {
	e.t.Helper()
	tip, err := hub.Tip(e.hub())
	if err != nil {
		e.t.Fatal(err)
	}
	return tip
}

// clone — клиентская копия хаба в памяти: все объекты хаба.
func (e *pushEnv) clone() *git.Repository {
	e.t.Helper()
	st := memory.NewStorage()
	iter, err := e.hub().Storer.IterEncodedObjects(plumbing.AnyObject)
	if err != nil {
		e.t.Fatal(err)
	}
	err = iter.ForEach(func(o plumbing.EncodedObject) error {
		mo := &plumbing.MemoryObject{}
		mo.SetType(o.Type())
		mo.SetSize(o.Size())
		r, err := o.Reader()
		if err != nil {
			return err
		}
		defer r.Close()
		if _, err := io.Copy(mo, r); err != nil {
			return err
		}
		_, err = st.SetEncodedObject(mo)
		return err
	})
	if err != nil {
		e.t.Fatal(err)
	}
	repo, err := git.Init(st, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	return repo
}

// fresh — объекты клиента, которых нет в хабе: их и шлёт push.
func (e *pushEnv) fresh(cl *git.Repository) []plumbing.Hash {
	e.t.Helper()
	main := e.hub()
	var out []plumbing.Hash
	iter, _ := cl.Storer.IterEncodedObjects(plumbing.AnyObject)
	_ = iter.ForEach(func(o plumbing.EncodedObject) error {
		if main.Storer.HasEncodedObject(o.Hash()) != nil {
			out = append(out, o.Hash())
		}
		return nil
	})
	return out
}

func (e *pushEnv) packOf(cl *git.Repository, hs []plumbing.Hash) []byte {
	e.t.Helper()
	var buf bytes.Buffer
	if _, err := packfile.NewEncoder(&buf, cl.Storer, false).Encode(hs, 0); err != nil {
		e.t.Fatal(err)
	}
	return buf.Bytes()
}

// objects — все файлы и каталоги objects/ хаба: отказанный push не должен оставить там ничего.
func (e *pushEnv) objects() map[string]bool {
	e.t.Helper()
	root := filepath.Join(e.svc.RepoPath("work"), "objects")
	out := map[string]bool{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		out[rel] = true
		return nil
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return out
}

func pkt(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

func pushBody(old, new plumbing.Hash, ref string, pack []byte) []byte {
	var b bytes.Buffer
	b.WriteString(pkt(old.String() + " " + new.String() + " " + ref + "\x00report-status side-band-64k agent=test\n"))
	b.WriteString("0000")
	b.Write(pack)
	return b.Bytes()
}

// pushResult — разобранный ответ receive-pack: строки report-status и строки sideband (remote: …).
type pushResult struct {
	status []string
	say    []string
}

func (p pushResult) String() string {
	return fmt.Sprintf("status=%q say=%q", p.status, p.say)
}

func (p pushResult) ok() bool {
	return len(p.status) >= 2 && p.status[0] == "unpack ok" && strings.HasPrefix(p.status[1], "ok ")
}

func (p pushResult) refusedByHub() bool {
	for _, s := range p.say {
		if strings.HasPrefix(s, "aixchange: отказ — ") {
			return true
		}
	}
	return false
}

func parsePush(t *testing.T, body []byte) pushResult {
	t.Helper()
	var res pushResult
	var rep bytes.Buffer
	sc := pktline.NewScanner(bytes.NewReader(body))
	for sc.Scan() {
		p := sc.Bytes()
		if len(p) == 0 {
			continue
		}
		switch p[0] {
		case 1:
			rep.Write(p[1:])
		case 2:
			res.say = append(res.say, strings.TrimSuffix(string(p[1:]), "\n"))
		}
	}
	sc = pktline.NewScanner(&rep)
	for sc.Scan() {
		if l := strings.TrimSuffix(string(sc.Bytes()), "\n"); l != "" {
			res.status = append(res.status, l)
		}
	}
	return res
}

func (e *pushEnv) send(body io.Reader) pushResult {
	e.t.Helper()
	req := httptest.NewRequest("POST", "/git/work.git/git-receive-pack", body)
	req.SetBasicAuth(e.user, e.tok)
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, req)
	if rec.Code != 200 {
		e.t.Fatalf("receive-pack: %d %s", rec.Code, rec.Body.String())
	}
	return parsePush(e.t, rec.Body.Bytes())
}

func (e *pushEnv) push(old, new plumbing.Hash, pack []byte) pushResult {
	e.t.Helper()
	return e.send(bytes.NewReader(pushBody(old, new, hub.MainRef.String(), pack)))
}

func sig() object.Signature {
	return object.Signature{Name: "alice", Email: "alice@xchg", When: time.Now()}
}

// letter — коммит клиента с письмом alice → all поверх parent.
func letter(t *testing.T, cl *git.Repository, parent plumbing.Hash, slug string) plumbing.Hash {
	t.Helper()
	now := time.Now().UTC()
	name := "all/" + now.Format("20060102-150405") + "_alice_" + slug + ".md"
	content := hub.Render([][2]string{{"from", "alice"}, {"to", "all"}, {"kind", "task"}, {"date", now.Format(time.RFC3339)}}, "# "+slug+"\n")
	h, err := hub.BuildCommit(cl, parent, map[string][]byte{name: []byte(content)}, sig(), sig(), "письмо")
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// rawEnt — элемент дерева как есть: режим, имя, хеш.
type rawEnt struct {
	mode, name string
	hash       plumbing.Hash
}

func (r rawEnt) key() string {
	if r.mode == "40000" {
		return r.name + "/"
	}
	return r.name
}

func putObject(t *testing.T, cl *git.Repository, typ plumbing.ObjectType, data []byte) plumbing.Hash {
	t.Helper()
	mo := &plumbing.MemoryObject{}
	mo.SetType(typ)
	mo.Write(data)
	h, err := cl.Storer.SetEncodedObject(mo)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func rawTree(t *testing.T, cl *git.Repository, ents []rawEnt) plumbing.Hash {
	t.Helper()
	var b bytes.Buffer
	for _, e := range ents {
		b.WriteString(e.mode + " " + e.name + "\x00")
		b.Write(e.hash[:])
	}
	return putObject(t, cl, plumbing.TreeObject, b.Bytes())
}

// commitWith — коммит клиента поверх parent, в корне которого добавлены элементы extra (в порядке git).
func commitWith(t *testing.T, cl *git.Repository, parent plumbing.Hash, extra ...rawEnt) plumbing.Hash {
	t.Helper()
	pc, err := object.GetCommit(cl.Storer, parent)
	if err != nil {
		t.Fatal(err)
	}
	pt, err := pc.Tree()
	if err != nil {
		t.Fatal(err)
	}
	var ents []rawEnt
	for _, e := range pt.Entries {
		ents = append(ents, rawEnt{mode: fmt.Sprintf("%o", uint32(e.Mode)), name: e.Name, hash: e.Hash})
	}
	ents = append(ents, extra...)
	sort.Slice(ents, func(i, j int) bool { return ents[i].key() < ents[j].key() })
	c := &object.Commit{Author: sig(), Committer: sig(), Message: "push", TreeHash: rawTree(t, cl, ents), ParentHashes: []plumbing.Hash{parent}}
	obj := cl.Storer.NewEncodedObject()
	if err := c.Encode(obj); err != nil {
		t.Fatal(err)
	}
	h, err := cl.Storer.SetEncodedObject(obj)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// Корректный push принимается: ссылка переставлена, объекты в хабе, карантина не осталось.
func TestReceivePackAccepts(t *testing.T) {
	e := newPushEnv(t)
	old := e.tip()
	cl := e.clone()
	c := letter(t, cl, old, "hello")
	res := e.push(old, c, e.packOf(cl, e.fresh(cl)))
	if !res.ok() {
		t.Fatalf("корректный push отклонён: %v", res)
	}
	if e.tip() != c {
		t.Fatal("main не переставлен")
	}
	for p := range e.objects() {
		if strings.HasPrefix(p, "incoming-") {
			t.Errorf("карантин остался: %s", p)
		}
	}
	if err := e.hub().Storer.HasEncodedObject(c); err != nil {
		t.Errorf("коммит не перенесён в хаб: %v", err)
	}
}

// Симлинк, gitlink, висячие tree и blob, имя с «/», «.git» — отказ правил («aixchange: отказ — …»), ссылка на месте,
// в objects/ хаба ничего не прибавилось.
func TestReceivePackRefusesBadTrees(t *testing.T) {
	e := newPushEnv(t)
	ghost := plumbing.NewHash("0123456789abcdef0123456789abcdef01234567")
	cases := []struct {
		name string
		ent  func(cl *git.Repository) rawEnt
		want string
	}{
		{"symlink", func(cl *git.Repository) rawEnt {
			return rawEnt{"120000", "evil", putObject(t, cl, plumbing.BlobObject, []byte("/etc/passwd"))}
		}, "символическая ссылка"},
		{"gitlink", func(cl *git.Repository) rawEnt { return rawEnt{"160000", "sub", ghost} }, "gitlink"},
		{"висячий blob", func(cl *git.Repository) rawEnt { return rawEnt{"100644", "ghost.md", ghost} }, "нет ни в push, ни в хабе"},
		{"висячий tree", func(cl *git.Repository) rawEnt { return rawEnt{"40000", "ghostdir", ghost} }, "нет ни в push, ни в хабе"},
		{"имя с /", func(cl *git.Repository) rawEnt {
			return rawEnt{"100644", "all/x.md", putObject(t, cl, plumbing.BlobObject, []byte("slash"))}
		}, "«/»"},
		{".git", func(cl *git.Repository) rawEnt {
			sub := rawTree(t, cl, []rawEnt{{"100644", "config", putObject(t, cl, plumbing.BlobObject, []byte("[core]"))}})
			return rawEnt{"40000", ".GIT", sub}
		}, "имя .git"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			old := e.tip()
			before := e.objects()
			cl := e.clone()
			c := commitWith(t, cl, old, tc.ent(cl))
			fresh := e.fresh(cl)
			res := e.push(old, c, e.packOf(cl, fresh))
			if res.ok() || !res.refusedByHub() || !strings.Contains(strings.Join(res.say, "\n"), tc.want) {
				t.Fatalf("ждали отказ «%s»: %v", tc.want, res)
			}
			if e.tip() != old {
				t.Fatal("main переставлен")
			}
			if after := e.objects(); fmt.Sprint(after) != fmt.Sprint(before) {
				t.Errorf("в objects/ хаба остались следы push: было %d, стало %d", len(before), len(after))
			}
			main := e.hub()
			for _, h := range fresh {
				if main.Storer.HasEncodedObject(h) == nil {
					t.Errorf("объект %s отклонённого push в хабе", h)
				}
			}
		})
	}
}

// rawObj — объект собранного вручную pack: заявленный размер может не совпадать с данными.
type rawObj struct {
	typ  plumbing.ObjectType
	size int64
	data []byte
	ref  plumbing.Hash // база REF-дельты
}

func rawPack(count uint32, objs ...rawObj) []byte {
	var buf bytes.Buffer
	buf.WriteString("PACK")
	_ = binary.Write(&buf, binary.BigEndian, uint32(2))
	_ = binary.Write(&buf, binary.BigEndian, count)
	for _, o := range objs {
		sz := o.size
		b := byte(o.typ)<<4 | byte(sz&0x0f)
		for sz >>= 4; sz > 0; sz >>= 7 {
			buf.WriteByte(b | 0x80)
			b = byte(sz & 0x7f)
		}
		buf.WriteByte(b)
		if o.typ == plumbing.REFDeltaObject {
			buf.Write(o.ref[:])
		}
		zw := zlib.NewWriter(&buf)
		zw.Write(o.data)
		zw.Close()
	}
	sum := sha1.Sum(buf.Bytes())
	buf.Write(sum[:])
	return buf.Bytes()
}

func leb(n uint64) []byte {
	var out []byte
	for {
		b := byte(n & 0x7f)
		if n >>= 7; n > 0 {
			out = append(out, b|0x80)
			continue
		}
		return append(out, b)
	}
}

// Пределы распаковки: заявленный размер, число объектов, размер результата дельты, настоящий большой
// файл — отказ до разбора, в хабе ничего не остаётся.
func TestReceivePackLimits(t *testing.T) {
	e := newPushEnv(t)
	old := e.tip()
	zeros := make([]byte, 1<<20)
	base := plumbing.ComputeHash(plumbing.BlobObject, zeros)
	grow := append(leb(1<<20), leb(5<<20)...) // дельта: 1 МБ базы ×5 = файл 5 МБ
	for i := 0; i < 5; i++ {
		grow = append(grow, 0xc0, 0x10)
	}
	bomb := append(leb(1), leb(1<<30)...)

	cl := e.clone()
	bigFile, err := hub.BuildCommit(cl, old, map[string][]byte{"all/big.bin": make([]byte, hub.MaxBlobBytes+1)}, sig(), sig(), "big")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		new  plumbing.Hash
		pack []byte
		want string
	}{
		{"файл больше предела", bigFile, e.packOf(cl, e.fresh(cl)), "файл в push"},
		{"заявлен blob 1 ГБ", old, rawPack(1, rawObj{plumbing.BlobObject, 1 << 30, []byte("x"), plumbing.ZeroHash}), "файл в push: 1073741824 байт"},
		{"заявлено дерево 9 МБ", old, rawPack(1, rawObj{plumbing.TreeObject, 9 << 20, nil, plumbing.ZeroHash}), "дерево в push"},
		{"слишком много объектов", old, rawPack(maxPushObjects + 1), "объектов, предел"},
		{"дельта на 1 ГБ", old, rawPack(1, rawObj{plumbing.REFDeltaObject, int64(len(bomb)), bomb, base}), "предел 8 МБ"},
		{"дельта даёт файл 5 МБ", old, rawPack(2,
			rawObj{plumbing.BlobObject, 1 << 20, zeros, plumbing.ZeroHash},
			rawObj{plumbing.REFDeltaObject, int64(len(grow)), grow, base}), "файл в push: 5242880 байт"},
		{"данных больше заявленного", old, rawPack(1, rawObj{plumbing.BlobObject, 10, zeros, plumbing.ZeroHash}), "pack повреждён"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := e.objects()
			res := e.push(old, tc.new, tc.pack)
			if res.ok() || len(res.status) == 0 || res.status[0] == "unpack ok" || !res.refusedByHub() ||
				!strings.Contains(strings.Join(res.say, "\n"), tc.want) {
				t.Fatalf("ждали отказ «%s»: %v", tc.want, res)
			}
			if after := e.objects(); fmt.Sprint(after) != fmt.Sprint(before) {
				t.Errorf("в objects/ хаба остались следы push: было %d, стало %d", len(before), len(after))
			}
			if e.tip() != old {
				t.Fatal("main переставлен")
			}
		})
	}
}

func TestCapReader(t *testing.T) {
	r := &capReader{r: strings.NewReader(strings.Repeat("x", 100)), max: 10}
	_, err := io.ReadAll(r)
	if _, ok := err.(*limitError); !ok {
		t.Fatalf("ждали limitError, получили %v", err)
	}
	r = &capReader{r: strings.NewReader("short"), max: 10}
	if b, err := io.ReadAll(r); err != nil || string(b) != "short" {
		t.Fatalf("%q %v", b, err)
	}
}

// Гонка: ветка ушла вперёд, пока push шёл, — обычный отказ git без причины сервера (клиент сделает pull --rebase и
// повторит), а не отказ правил.
func TestReceivePackRace(t *testing.T) {
	e := newPushEnv(t)
	old := e.tip()
	cl := e.clone()
	c := letter(t, cl, old, "late")
	unlock := e.svc.Lock("work")
	_, err := e.svc.Send(context.Background(), "work", e.hub(), hub.Identity{Handle: "bob", Kind: "device", Role: "member"},
		hub.SendRequest{To: "alice", Kind: "task", Slug: "first", Title: "x", Body: "y"})
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	moved := e.tip()
	res := e.push(old, c, e.packOf(cl, e.fresh(cl)))
	if res.ok() || res.refusedByHub() || len(res.status) < 2 || res.status[1] != "ng refs/heads/main non-fast-forward" {
		t.Fatalf("гонка должна быть non-fast-forward без отказа правил: %v", res)
	}
	if e.tip() != moved {
		t.Fatal("main сдвинут")
	}
}

// Pack читается из сети без замка хаба: пока клиент тянет с телом, записи в хаб идут.
func TestReceivePackNoLockWhileReading(t *testing.T) {
	e := newPushEnv(t)
	old := e.tip()
	cl := e.clone()
	c := letter(t, cl, old, "slow")
	body := pushBody(old, c, hub.MainRef.String(), e.packOf(cl, e.fresh(cl)))
	pr, pw := io.Pipe()
	done := make(chan pushResult, 1)
	go func() { done <- e.send(pr) }()
	half := len(body) - 30
	if _, err := pw.Write(body[:half]); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	got := make(chan struct{})
	go func() {
		unlock := e.svc.Lock("work")
		unlock()
		close(got)
	}()
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("замок хаба занят, пока тело push читается из сети")
	}
	if _, err := pw.Write(body[half:]); err != nil {
		t.Fatal(err)
	}
	pw.Close()
	if res := <-done; !res.ok() {
		t.Fatalf("push не принят: %v", res)
	}
	if e.tip() != c {
		t.Fatal("main не переставлен")
	}
}

// attCommit — коммит вложения xchg у клиента: без родителей, в дереве ровно файлы files (имя → содержимое).
func attCommit(t *testing.T, cl *git.Repository, parents []plumbing.Hash, msg string, files ...[2]string) (commit, blob plumbing.Hash) {
	t.Helper()
	var ents []rawEnt
	for _, f := range files {
		blob = putObject(t, cl, plumbing.BlobObject, []byte(f[1]))
		ents = append(ents, rawEnt{"100644", f[0], blob})
	}
	sort.Slice(ents, func(i, j int) bool { return ents[i].key() < ents[j].key() })
	c := &object.Commit{Author: sig(), Committer: sig(), Message: msg, TreeHash: rawTree(t, cl, ents), ParentHashes: parents}
	obj := cl.Storer.NewEncodedObject()
	if err := c.Encode(obj); err != nil {
		t.Fatal(err)
	}
	commit, err := cl.Storer.SetEncodedObject(obj)
	if err != nil {
		t.Fatal(err)
	}
	return commit, blob
}

// pushCmds — push из нескольких команд {old, new, ссылка} одним запросом.
func (e *pushEnv) pushCmds(pack []byte, cmds ...[3]string) pushResult {
	e.t.Helper()
	var b bytes.Buffer
	for i, c := range cmds {
		line := c[0] + " " + c[1] + " " + c[2]
		if i == 0 {
			line += "\x00report-status side-band-64k agent=test"
		}
		b.WriteString(pkt(line + "\n"))
	}
	b.WriteString("0000")
	b.Write(pack)
	return e.send(&b)
}

func attRef(blob plumbing.Hash) string { return hub.AttRefPrefix + blob.String() }

// Вложения xchg (refs/xchg/att/<хеш blob>): создание принимается и объявляется для fetch, повтор того же файла —
// успех без изменений; подмена хеша, два файла, коммит с родителем, больше лимита, удаление — отказ правил
// без следов в хабе; ссылка вложения и письмо с attachments: в одном push.
func TestReceivePackAttachments(t *testing.T) {
	e := newPushEnv(t)
	zero := plumbing.ZeroHash.String()

	cl := e.clone()
	c, blob := attCommit(t, cl, nil, "attachment report.txt", [2]string{"report.txt", "отчёт"})
	res := e.pushCmds(e.packOf(cl, e.fresh(cl)), [3]string{zero, c.String(), attRef(blob)})
	if !res.ok() {
		t.Fatalf("вложение не принято: %v", res)
	}
	name, size, read, err := hub.AttBlob(e.hub(), blob.String())
	if err != nil || name != "report.txt" || size != int64(len("отчёт")) {
		t.Fatalf("AttBlob: %q %d %v", name, size, err)
	}
	rc, _ := read()
	data, _ := io.ReadAll(rc)
	rc.Close()
	if string(data) != "отчёт" {
		t.Fatalf("содержимое вложения: %q", data)
	}
	// объявлено в info/refs и отдаётся по want (xchg get — fetch одной ссылки)
	req := httptest.NewRequest("GET", "/git/work.git/info/refs?service=git-upload-pack", nil)
	req.SetBasicAuth("alice", e.tok)
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), c.String()+" "+attRef(blob)) {
		t.Errorf("ссылка вложения не объявлена:\n%s", rec.Body.String())
	}
	req = httptest.NewRequest("POST", "/git/work.git/git-upload-pack", strings.NewReader(pkt("want "+c.String()+" ofs-delta\n")+"0000"+pkt("done\n")))
	req.SetBasicAuth("alice", e.tok)
	rec = httptest.NewRecorder()
	e.mux.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "PACK") {
		t.Errorf("fetch вложения: %d %.200q", rec.Code, rec.Body.String())
	}

	// тот же файл повторно (другой коммит) — успех, ссылка прежняя
	cl = e.clone()
	c2, _ := attCommit(t, cl, nil, "again", [2]string{"report.txt", "отчёт"})
	res = e.pushCmds(e.packOf(cl, e.fresh(cl)), [3]string{zero, c2.String(), attRef(blob)})
	if !res.ok() || !strings.Contains(strings.Join(res.say, "\n"), "уже в хабе") {
		t.Fatalf("повтор вложения: %v", res)
	}
	if ref, _ := e.hub().Reference(plumbing.ReferenceName(attRef(blob)), false); ref.Hash() != c {
		t.Fatal("ссылка вложения переписана")
	}
	// удаление: участнику — отказ, админу (alice — владелец) — можно
	bobTok, err := e.svc.Store.CreateToken(context.Background(), "bob", "t", "device", "")
	if err != nil {
		t.Fatal(err)
	}
	aliceTok := e.tok
	e.user, e.tok = "bob", bobTok
	res = e.pushCmds(nil, [3]string{c.String(), zero, attRef(blob)})
	e.user, e.tok = "alice", aliceTok
	if res.ok() || !res.refusedByHub() || !strings.Contains(strings.Join(res.say, "\n"), "только админ") {
		t.Fatalf("удаление вложения участником: %v", res)
	}
	if res = e.pushCmds(nil, [3]string{c.String(), zero, attRef(blob)}); !res.ok() {
		t.Fatalf("удаление вложения админом: %v", res)
	}
	if _, _, _, err := hub.AttBlob(e.hub(), blob.String()); !errors.Is(err, hub.ErrNoAtt) {
		t.Fatalf("удалённое вложение: %v", err)
	}

	tip := e.tip()
	big := strings.Repeat("x", hub.MaxAttachment+1)
	cases := []struct {
		name  string
		build func(cl *git.Repository) (plumbing.Hash, string)
		want  string
	}{
		{"хеш не совпадает", func(cl *git.Repository) (plumbing.Hash, string) {
			c, _ := attCommit(t, cl, nil, "x", [2]string{"a.txt", "настоящее"})
			return c, attRef(plumbing.ComputeHash(plumbing.BlobObject, []byte("другое")))
		}, "с другим содержимым"},
		{"два файла", func(cl *git.Repository) (plumbing.Hash, string) {
			c, b := attCommit(t, cl, nil, "x", [2]string{"a.txt", "раз"}, [2]string{"b.txt", "два"})
			return c, attRef(b)
		}, "должен быть один файл"},
		{"коммит с родителем", func(cl *git.Repository) (plumbing.Hash, string) {
			c, b := attCommit(t, cl, []plumbing.Hash{tip}, "x", [2]string{"a.txt", "с родителем"})
			return c, attRef(b)
		}, "без родителей"},
		{"больше лимита", func(cl *git.Repository) (plumbing.Hash, string) {
			c, b := attCommit(t, cl, nil, "x", [2]string{"big.bin", big})
			return c, attRef(b)
		}, "лимит 2 МБ"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := e.objects()
			cl := e.clone()
			c, ref := tc.build(cl)
			res := e.pushCmds(e.packOf(cl, e.fresh(cl)), [3]string{zero, c.String(), ref})
			if res.ok() || !res.refusedByHub() || !strings.Contains(strings.Join(res.say, "\n"), tc.want) {
				t.Fatalf("ждали отказ «%s»: %v", tc.want, res)
			}
			if after := e.objects(); fmt.Sprint(after) != fmt.Sprint(before) {
				t.Errorf("в objects/ хаба остались следы push: было %d, стало %d", len(before), len(after))
			}
			if _, err := e.hub().Reference(plumbing.ReferenceName(ref), false); err == nil {
				t.Error("ссылка отклонённого вложения создана")
			}
		})
	}

	// вложение и письмо со ссылкой на него — одним push; строку attachments: правила пропускают
	cl = e.clone()
	ac, ablob := attCommit(t, cl, nil, "attachment plan.md", [2]string{"plan.md", "# план"})
	now := time.Now().UTC()
	content := hub.Render([][2]string{{"from", "alice"}, {"to", "all"}, {"kind", "task"}, {"date", now.Format(time.RFC3339)},
		{"attachments", "att:" + ablob.String() + "/plan.md"}}, "# с вложением\n")
	lc, err := hub.BuildCommit(cl, tip, map[string][]byte{"all/" + now.Format("20060102-150405") + "_alice_att.md": []byte(content)}, sig(), sig(), "письмо")
	if err != nil {
		t.Fatal(err)
	}
	res = e.pushCmds(e.packOf(cl, e.fresh(cl)), [3]string{zero, ac.String(), attRef(ablob)}, [3]string{tip.String(), lc.String(), hub.MainRef.String()})
	if len(res.status) != 3 || res.status[0] != "unpack ok" || !strings.HasPrefix(res.status[1], "ok ") || !strings.HasPrefix(res.status[2], "ok ") {
		t.Fatalf("вложение и письмо одним push: %v", res)
	}
	if e.tip() != lc {
		t.Fatal("main не переставлен")
	}
	if refs := hub.ParseAttRefs(content[strings.Index(content, "att:"):]); len(refs) != 1 || refs[0].Hash != ablob.String() || refs[0].Name != "plan.md" {
		t.Errorf("ParseAttRefs: %+v", refs)
	}
}
