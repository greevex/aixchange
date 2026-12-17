package outhook

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/store"
)

type receiver struct {
	mu     sync.Mutex
	got    []Delivery
	heads  []http.Header
	bodies [][]byte
	fail   bool
}

func (rc *receiver) handler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.fail {
		w.WriteHeader(500)
		w.Write([]byte("boom"))
		return
	}
	var d Delivery
	_ = json.Unmarshal(body, &d)
	rc.got = append(rc.got, d)
	rc.heads = append(rc.heads, r.Header.Clone())
	rc.bodies = append(rc.bodies, body)
	w.WriteHeader(204)
}

func (rc *receiver) count() int {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return len(rc.got)
}

type fakeNotify struct {
	mu   sync.Mutex
	msgs []string
}

func (f *fakeNotify) SendTo(_ context.Context, handle, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.msgs = append(f.msgs, handle+": "+text)
	return nil
}

func TestDispatcher(t *testing.T) {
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
	nsend := 0
	send := func(title string) {
		t.Helper()
		repo, err := svc.Open("work")
		must(err)
		nsend++
		unlock := svc.Lock("work")
		_, err = svc.Send(ctx, "work", repo, hub.Identity{Handle: "alice", Kind: "device", Role: "owner"}, hub.SendRequest{To: "bob", Kind: "task", Slug: "t" + strconv.Itoa(nsend), Title: title, Body: "текст"})
		unlock()
		must(err)
	}

	rc := &receiver{}
	srv := httptest.NewServer(http.HandlerFunc(rc.handler))
	defer srv.Close()
	notify := &fakeNotify{}
	d := New(svc, "https://x.test", notify, true)
	saved := Backoff
	Backoff = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond, time.Millisecond, time.Millisecond}
	defer func() { Backoff = saved }()

	hb, err := st.GetHub(ctx, "work")
	must(err)
	o, err := st.CreateOuthook(ctx, "work", srv.URL+"/hook", "*", "Slack", "alice", int64(hb.Seq))
	must(err)
	if n, err := d.Tick(ctx); err != nil || n != 0 {
		t.Fatalf("старые события не пересылаются: n=%d err=%v", n, err)
	}
	send("Привет")
	n, err := d.Tick(ctx)
	must(err)
	if n != 1 || rc.count() != 1 {
		t.Fatalf("ждали одну доставку: n=%d, получено %d", n, rc.count())
	}
	got, hd, body := rc.got[0], rc.heads[0], rc.bodies[0]
	if got.Event != "message.created" || got.Hub != "work" || !strings.Contains(got.Text, "«Привет»") || !strings.Contains(got.Text, "alice") || !strings.HasPrefix(got.URL, "https://x.test/h/work/m/") || got.Payload["title"] != "Привет" {
		t.Errorf("доставка: %+v", got)
	}
	if hd.Get("X-Aixchange-Event") != "message.created" || hd.Get("X-Aixchange-Hub") != "work" || hd.Get("X-Aixchange-Delivery") != got.ID || hd.Get("Content-Type") != "application/json" {
		t.Errorf("заголовки: %v", hd)
	}
	if hd.Get("X-Aixchange-Signature") != Sign(o.Secret, body) {
		t.Errorf("подпись не совпала: %s", hd.Get("X-Aixchange-Signature"))
	}
	o2, err := st.GetOuthook(ctx, o.ID)
	must(err)
	if o2.Cursor != got.Seq || o2.Sent != 1 || o2.LastStatus != 204 || o2.Fails != 0 {
		t.Errorf("после доставки: %+v", o2)
	}

	// фильтр: вебхук только на task.done письма не получает, но курсор двигает
	f, err := st.CreateOuthook(ctx, "work", srv.URL+"/done", "task.done", "Done", "alice", o2.Cursor)
	must(err)
	send("Второе")
	n, err = d.Tick(ctx)
	must(err)
	if n != 1 || rc.count() != 2 {
		t.Fatalf("второе письмо: n=%d получено %d", n, rc.count())
	}
	f2, _ := st.GetOuthook(ctx, f.ID)
	if f2.Sent != 0 || f2.Cursor != rc.got[1].Seq {
		t.Errorf("фильтр: %+v", f2)
	}
	must(st.DeleteOuthook(ctx, "work", f.ID))

	// неудачи: пауза, повтор, после пяти — выключен и уведомление создателю
	rc.mu.Lock()
	rc.fail = true
	rc.mu.Unlock()
	send("Третье")
	for i := 1; i <= MaxFails; i++ {
		if _, err := d.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		o3, _ := st.GetOuthook(ctx, o.ID)
		if o3.Fails != i || !strings.Contains(o3.LastError, "HTTP 500") {
			t.Fatalf("неудача %d: %+v", i, o3)
		}
		if i < MaxFails && !o3.Enabled {
			t.Fatalf("выключен раньше времени: %+v", o3)
		}
		time.Sleep(3 * time.Millisecond)
	}
	o4, _ := st.GetOuthook(ctx, o.ID)
	if o4.Enabled {
		t.Fatalf("после %d неудач должен быть выключен: %+v", MaxFails, o4)
	}
	notify.mu.Lock()
	if len(notify.msgs) != 1 || !strings.HasPrefix(notify.msgs[0], "alice: ") || !strings.Contains(notify.msgs[0], "выключен") {
		t.Errorf("уведомление: %v", notify.msgs)
	}
	notify.mu.Unlock()
	if n, _ := d.Tick(ctx); n != 0 {
		t.Error("выключенный вебхук не должен доставлять")
	}

	// включить снова: курсор на текущий seq, старое не досылается, новое идёт
	rc.mu.Lock()
	rc.fail = false
	rc.mu.Unlock()
	hb, _ = st.GetHub(ctx, "work")
	must(st.EnableOuthook(ctx, "work", o.ID, int64(hb.Seq)))
	if n, _ := d.Tick(ctx); n != 0 {
		t.Error("после включения старое не пересылается")
	}
	send("Четвёртое")
	if n, _ := d.Tick(ctx); n != 1 || !strings.Contains(rc.got[len(rc.got)-1].Text, "«Четвёртое»") {
		t.Errorf("после включения: n=%d %+v", n, rc.got)
	}

	// проверочная доставка
	o5, _ := st.GetOuthook(ctx, o.ID)
	if status, err := d.Deliver(ctx, o5, Ping(o5)); err != nil || status != 204 || rc.got[len(rc.got)-1].Event != "ping" {
		t.Errorf("ping: %d %v", status, err)
	}

	// защита от адресов внутри сети: без allowLocal доставка на 127.0.0.1 отвергается
	strict := New(svc, "https://x.test", nil, false)
	if _, err := strict.Deliver(ctx, o5, Ping(o5)); err == nil || !strings.Contains(err.Error(), "внутри сети") {
		t.Errorf("SSRF: %v", err)
	}
}

func TestValidURL(t *testing.T) {
	for raw, ok := range map[string]bool{"https://hooks.slack.com/x": true, "http://n8n.local/webhook": true, "ftp://x/y": false, "hooks.slack.com/x": false, "https://user:pw@x/y": false, "": false} {
		if err := ValidURL(raw); (err == nil) != ok {
			t.Errorf("ValidURL(%q) = %v, ждали ok=%v", raw, err, ok)
		}
	}
}

// Фильтр событий вебхука: точные типы и префиксы «member.*».
func TestWantsPatterns(t *testing.T) {
	o := &store.Outhook{Events: "member.*,hub.settings"}
	for typ, want := range map[string]bool{"member.joined": true, "member.role": true, "hub.settings": true, "hub.transferred": false, "message.created": false} {
		if got := o.Wants(typ); got != want {
			t.Errorf("Wants(%q) = %v, want %v", typ, got, want)
		}
	}
	if !(&store.Outhook{Events: "*"}).Wants("anything") || !(&store.Outhook{}).Wants("anything") {
		t.Error("«*» и пусто — все события")
	}
}

// world — хаб work с alice и bob и диспетчер, которому разрешены локальные адреса.
func world(t *testing.T) (context.Context, *store.Store, *hub.Service, func(title string)) {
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
		svc.Register(ctx, "alice", "Alice", "a@x"), svc.Register(ctx, "bob", "Bob", "b@x"),
		svc.CreateHub(ctx, "work", "Work", "immutable", "alice", false), svc.AddMember(ctx, "work", "bob", "member"),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	n := 0
	send := func(title string) {
		t.Helper()
		repo, err := svc.Open("work")
		if err != nil {
			t.Fatal(err)
		}
		n++
		unlock := svc.Lock("work")
		_, err = svc.Send(ctx, "work", repo, hub.Identity{Handle: "alice", Kind: "device", Role: "owner"}, hub.SendRequest{To: "bob", Kind: "task", Slug: "w" + strconv.Itoa(n), Title: title, Body: "текст"})
		unlock()
		if err != nil {
			t.Fatal(err)
		}
	}
	return ctx, st, svc, send
}

func hookAt(t *testing.T, ctx context.Context, st *store.Store, url, name string) *store.Outhook {
	t.Helper()
	hb, err := st.GetHub(ctx, "work")
	if err != nil {
		t.Fatal(err)
	}
	o, err := st.CreateOuthook(ctx, "work", url, "*", name, "alice", int64(hb.Seq))
	if err != nil {
		t.Fatal(err)
	}
	return o
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// T2: адрес вебхука с секретом в пути не попадает ни в last_error, ни в журнал, ни создателю в Telegram.
func TestFailureHidesWebhookPath(t *testing.T) {
	ctx, st, svc, send := world(t)
	logged := &lockedBuffer{}
	log.SetOutput(logged)
	defer log.SetOutput(os.Stderr)
	saved := Backoff
	Backoff = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond, time.Millisecond, time.Millisecond}
	defer func() { Backoff = saved }()

	closed := httptest.NewServer(http.NotFoundHandler())
	base := closed.URL
	closed.Close() // соединение не состоится: http.Client вернёт *url.Error с адресом целиком
	notify := &fakeNotify{}
	d := New(svc, "https://x.test", notify, true)
	o := hookAt(t, ctx, st, base+"/services/T000/B000/SECRET-PATH-TOKEN?key=SECRET-QUERY", "Slack")

	_, err := d.Deliver(ctx, o, Ping(o))
	if err == nil || !strings.HasPrefix(err.Error(), "POST "+base+": ") {
		t.Fatalf("в ошибке должны остаться схема, хост и причина: %v", err)
	}
	secret := func(what, s string) {
		t.Helper()
		if strings.Contains(s, "SECRET") || strings.Contains(s, "/services/") {
			t.Errorf("%s показывает путь вебхука: %q", what, s)
		}
	}
	secret("ошибка Deliver", err.Error())

	send("Привет")
	for i := 1; i <= MaxFails; i++ {
		if _, err := d.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		got, _ := st.GetOuthook(ctx, o.ID)
		if got.Fails != i || !strings.HasPrefix(got.LastError, "POST "+base+": ") {
			t.Fatalf("неудача %d: %+v", i, got)
		}
		secret("last_error", got.LastError)
		time.Sleep(3 * time.Millisecond)
	}
	notify.mu.Lock()
	if len(notify.msgs) != 1 || !strings.Contains(notify.msgs[0], "выключен после 5 неудач подряд: POST "+base+": ") {
		t.Errorf("уведомление создателю: %q", notify.msgs)
	}
	secret("уведомление создателю", strings.Join(notify.msgs, "\n"))
	notify.mu.Unlock()
	if !strings.Contains(logged.String(), "выключен после 5 неудач: POST "+base+": ") {
		t.Errorf("журнал: %q", logged.String())
	}
	secret("журнал", logged.String())

	// неразбираемый адрес: текст ошибки разбора тоже содержал бы его целиком
	bad := *o
	bad.URL = "http://x.test/SECRET-PATH\x7f"
	if _, err := d.Deliver(ctx, &bad, Ping(&bad)); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("неразбираемый адрес: %v", err)
	}
	// ответ приёмника обрезается и чистится от своих секретов
	leaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		_, _ = w.Write([]byte("upstream https://bob:hunter2@git.example.org failed " + strings.Repeat("ж", 3000)))
	}))
	defer leaky.Close()
	o2 := hookAt(t, ctx, st, leaky.URL+"/hook", "Leaky")
	send("Ещё")
	if _, err := d.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := st.GetOuthook(ctx, o2.ID)
	if !strings.HasPrefix(got.LastError, "HTTP 500: upstream https://<скрыто>@git.example.org failed") || len(got.LastError) > 300 || !utf8.ValidString(got.LastError) {
		t.Errorf("ответ приёмника в last_error (%d байт): %q", len(got.LastError), got.LastError)
	}
}

// T2: адреса внутри сети сервера, включая 100.64.0.0/10.
func TestInternalIP(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1": true, "10.1.2.3": true, "172.16.0.1": true, "192.168.1.1": true, "169.254.169.254": true, "0.0.0.0": true,
		"::1": true, "fe80::1": true, "fc00::1": true, "::": true,
		"100.64.0.1": true, "100.100.100.100": true, "100.127.255.255": true, "::ffff:100.64.0.1": true,
		"100.63.255.255": false, "100.128.0.1": false, "8.8.8.8": false, "2001:4860:4860::8888": false,
	} {
		if got := internalIP(net.ParseIP(addr)); got != want {
			t.Errorf("internalIP(%s) = %v, ждали %v", addr, got, want)
		}
	}
	if tr, ok := New(nil, "", nil, false).client.Transport.(*http.Transport); !ok || tr.Proxy != nil {
		t.Error("прокси из окружения обошёл бы проверку адреса: Proxy должен быть nil")
	}
}

// T2: вебхуки доставляются параллельно — медленный приёмник одного не держит остальные; не больше Parallel сразу.
func TestTickParallel(t *testing.T) {
	ctx, st, svc, send := world(t)
	d := New(svc, "https://x.test", nil, true)

	// четыре приёмника отвечают, только когда пришли запросы ко всем четырём: по очереди это не случилось бы
	const n = 4
	var mu sync.Mutex
	arrived, stuck := 0, 0
	all := make(chan struct{})
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if arrived++; arrived == n {
			close(all)
		}
		mu.Unlock()
		select {
		case <-all:
		case <-time.After(5 * time.Second):
			mu.Lock()
			stuck++
			mu.Unlock()
		}
		w.WriteHeader(204)
	}))
	defer gate.Close()
	var gated []*store.Outhook
	for i := 0; i < n; i++ {
		gated = append(gated, hookAt(t, ctx, st, gate.URL+"/h"+strconv.Itoa(i), "gate"+strconv.Itoa(i)))
	}
	send("Разом")
	got, err := d.Tick(ctx)
	mu.Lock()
	if err != nil || got != n || stuck != 0 {
		t.Fatalf("параллельная доставка: n=%d err=%v, не дождались остальных: %d", got, err, stuck)
	}
	mu.Unlock()
	for _, o := range gated {
		if err := st.DeleteOuthook(ctx, "work", o.ID); err != nil {
			t.Fatal(err)
		}
	}

	// двадцать вебхуков: одновременно в работе не больше Parallel
	cur, peak := 0, 0
	busy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if cur++; cur > peak {
			peak = cur
		}
		mu.Unlock()
		time.Sleep(40 * time.Millisecond)
		mu.Lock()
		cur--
		mu.Unlock()
		w.WriteHeader(204)
	}))
	defer busy.Close()
	for i := 0; i < 20; i++ {
		hookAt(t, ctx, st, busy.URL+"/h"+strconv.Itoa(i), "busy"+strconv.Itoa(i))
	}
	send("Всем сразу")
	if got, err := d.Tick(ctx); err != nil || got != 20 {
		t.Fatalf("двадцать вебхуков: n=%d err=%v", got, err)
	}
	mu.Lock()
	if peak > Parallel || peak < 2 {
		t.Errorf("одновременно доставлялось %d, ждали от 2 до %d", peak, Parallel)
	}
	mu.Unlock()
	// порядок событий внутри одного вебхука сохраняется
	rc := &receiver{}
	ordered := httptest.NewServer(http.HandlerFunc(rc.handler))
	defer ordered.Close()
	hookAt(t, ctx, st, ordered.URL, "ordered")
	for _, title := range []string{"Первое", "Второе", "Третье"} {
		send(title)
	}
	if _, err := d.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if rc.count() != 3 || !strings.Contains(rc.got[0].Text, "«Первое»") || !strings.Contains(rc.got[2].Text, "«Третье»") || rc.got[0].Seq >= rc.got[1].Seq || rc.got[1].Seq >= rc.got[2].Seq {
		t.Errorf("порядок доставок: %+v", rc.got)
	}
}

// T2: срок тика. Доставку, оборванную тиком или остановкой сервиса, неудачей не считаем — событие уйдёт позже.
func TestTickDeadlineIsNotAFailure(t *testing.T) {
	ctx, st, svc, send := world(t)
	d := New(svc, "https://x.test", nil, true)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var mu sync.Mutex
	hold := true
	delivered := 0
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		wait := hold
		mu.Unlock()
		if wait {
			started <- struct{}{}
			<-release
			return
		}
		mu.Lock()
		delivered++
		mu.Unlock()
		w.WriteHeader(204)
	}))
	defer slow.Close()
	defer close(release)
	o := hookAt(t, ctx, st, slow.URL+"/hook", "Slow")
	send("Привет")

	// до срока меньше одной доставки — новую не начинаем вовсе
	short, cancelShort := context.WithTimeout(ctx, deliverTimeout/2)
	if n, err := d.Tick(short); err != nil || n != 0 {
		t.Fatalf("тик на исходе срока: n=%d err=%v", n, err)
	}
	cancelShort()
	select {
	case <-started:
		t.Fatal("доставка началась, хотя срок тика был на исходе")
	default:
	}

	// приёмник завис, тик оборван посреди доставки
	cut, cancelCut := context.WithCancel(ctx)
	go func() {
		<-started
		cancelCut()
	}()
	if n, err := d.Tick(cut); err != nil || n != 0 {
		t.Fatalf("оборванный тик: n=%d err=%v", n, err)
	}
	got, _ := st.GetOuthook(ctx, o.ID)
	if got.Fails != 0 || !got.Enabled || got.LastError != "" || got.Sent != 0 {
		t.Fatalf("оборванная доставка засчитана как неудача: %+v", got)
	}

	// следующий тик доставляет то же событие
	mu.Lock()
	hold = false
	mu.Unlock()
	n, err := d.Tick(ctx)
	mu.Lock()
	defer mu.Unlock()
	if err != nil || n != 1 || delivered != 1 {
		t.Fatalf("следующий тик: n=%d err=%v доставлено %d", n, err, delivered)
	}
}
