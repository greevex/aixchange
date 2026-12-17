package metrics

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/mail"
	"github.com/greevex/aixchange/internal/redact"
	"github.com/greevex/aixchange/internal/store"
)

func newService(t *testing.T) *hub.Service {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return hub.NewService(st, dir, "https://x.test")
}

func get(h http.Handler, remote string, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	r.RemoteAddr = remote
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

type fakeMail struct{ s mail.Stats }

func (f fakeMail) Stats() mail.Stats { return f.s }

// Без токена — только loopback и без заголовков прокси; с токеном — только по токену.
func TestHandlerAccess(t *testing.T) {
	svc := newService(t)
	open := New().Handler(svc, "")
	for _, c := range []struct {
		remote  string
		headers map[string]string
		want    int
	}{
		{"127.0.0.1:5555", nil, 200},
		{"[::1]:5555", nil, 200},
		{"203.0.113.7:5555", nil, 403}, // напрямую снаружи: раньше пускало
		{"10.0.0.2:5555", nil, 403},    // соседняя машина
		{"127.0.0.1:5555", map[string]string{"X-Forwarded-For": "1.2.3.4"}, 403}, // локальный прокси
		{"127.0.0.1:5555", map[string]string{"X-Real-IP": "1.2.3.4"}, 403},
		{"127.0.0.1:5555", map[string]string{"Forwarded": "for=1.2.3.4"}, 403},
		{"127.0.0.1:5555", map[string]string{"X-Forwarded-For": ""}, 403}, // пустой заголовок — всё равно прокси
		{"не адрес", nil, 403},
	} {
		if got := get(open, c.remote, c.headers).Code; got != c.want {
			t.Errorf("без токена %s %v: %d, ждали %d", c.remote, c.headers, got, c.want)
		}
	}

	const token = "metrics-test-token-123"
	locked := New().Handler(svc, token)
	for _, c := range []struct {
		remote, auth string
		want         int
	}{
		{"127.0.0.1:5555", "", 401}, // с токеном loopback ничего не даёт
		{"203.0.113.7:5555", "Bearer " + token, 200},
		{"203.0.113.7:5555", "Bearer " + token + "x", 401},
		{"203.0.113.7:5555", "Bearer " + token[:len(token)-1], 401},
		{"203.0.113.7:5555", token, 401},
		{"203.0.113.7:5555", "Basic " + token, 401},
	} {
		w := get(locked, c.remote, map[string]string{"Authorization": c.auth})
		if w.Code != c.want {
			t.Errorf("с токеном %s %q: %d, ждали %d", c.remote, c.auth, w.Code, c.want)
		}
		if strings.Contains(w.Body.String(), token) {
			t.Errorf("ответ показывает токен: %q", w.Body.String())
		}
	}
	if got := redact.String("Authorization: Bearer " + token); strings.Contains(got, token) {
		t.Errorf("токен метрик не зарегистрирован в redact: %q", got)
	}
}

func TestHandlerOutput(t *testing.T) {
	svc := newService(t)
	m := New()
	h := m.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/missing" {
			http.NotFound(w, r)
			return
		}
		m.Handler(svc, "")(w, r)
	}))
	r := httptest.NewRequest(http.MethodGet, "/v1/missing", nil)
	h.ServeHTTP(httptest.NewRecorder(), r)
	body := get(h, "127.0.0.1:1", nil).Body.String()
	for _, want := range []string{"aixchange_uptime_seconds ", `aixchange_http_requests_total{class="api",status="4xx"} 1`, "aixchange_hubs 0", "aixchange_waits_active 0"} {
		if !strings.Contains(body, want) {
			t.Errorf("нет %q в\n%s", want, body)
		}
	}
	if strings.Contains(body, "aixchange_mail_") {
		t.Error("почта не настроена — её строк быть не должно")
	}
	m.Mail = fakeMail{mail.Stats{Sent: 7, Failed: 2}}
	body = get(h, "127.0.0.1:1", nil).Body.String()
	for _, want := range []string{"# TYPE aixchange_mail_sent_total counter\naixchange_mail_sent_total 7\n", "aixchange_mail_failed_total 2\n",
		`aixchange_http_requests_total{class="ops",status="2xx"} 1`} {
		if !strings.Contains(body, want) {
			t.Errorf("нет %q в\n%s", want, body)
		}
	}
}

// deadlineWriter — ответ, который умеет SetWriteDeadline (как настоящий у net/http); ResponseRecorder не умеет.
type deadlineWriter struct {
	*httptest.ResponseRecorder
	deadline time.Time
}

func (d *deadlineWriter) SetWriteDeadline(t time.Time) error { d.deadline = t; return nil }

// codeWriter — ответ, который только запоминает переданные коды.
type codeWriter struct{ codes []int }

func (c *codeWriter) Header() http.Header         { return http.Header{} }
func (c *codeWriter) Write(b []byte) (int, error) { return len(b), nil }
func (c *codeWriter) WriteHeader(code int)        { c.codes = append(c.codes, code) }

// StatusWriter: код, байты, Flush и Unwrap для http.ResponseController.
func TestStatusWriter(t *testing.T) {
	rec := httptest.NewRecorder()
	sw := NewStatusWriter(rec)
	if sw.Status() != 200 || sw.Bytes() != 0 {
		t.Fatalf("пустой ответ: %d %d", sw.Status(), sw.Bytes())
	}
	sw.WriteHeader(http.StatusAccepted)
	sw.WriteHeader(http.StatusInternalServerError) // лишний вызов: net/http его не отправит
	_, _ = io.WriteString(sw, "привет")
	_, _ = sw.Write([]byte("!"))
	if sw.Status() != http.StatusAccepted || sw.Bytes() != int64(len("привет!")) {
		t.Fatalf("код и байты: %d %d", sw.Status(), sw.Bytes())
	}
	sw.Flush()
	if !rec.Flushed {
		t.Fatal("Flush должен дойти до исходного ответа (long-poll, git)")
	}
	var _ http.Flusher = sw

	// 1xx — промежуточный ответ, окончательный код ещё впереди (ResponseRecorder 1xx не понимает)
	codes := &codeWriter{}
	sw = NewStatusWriter(codes)
	sw.WriteHeader(http.StatusEarlyHints)
	sw.WriteHeader(http.StatusCreated)
	if sw.Status() != http.StatusCreated || len(codes.codes) != 2 {
		t.Fatalf("1xx: %d, дошло %v", sw.Status(), codes.codes)
	}

	// дедлайн записи long-poll через ResponseController находит исходный ответ по Unwrap
	dw := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	sw = NewStatusWriter(dw)
	at := time.Now().Add(time.Minute)
	if err := http.NewResponseController(sw).SetWriteDeadline(at); err != nil || !dw.deadline.Equal(at) {
		t.Fatalf("SetWriteDeadline через обёртку: %v %v", err, dw.deadline)
	}
	if sw.Unwrap() != http.ResponseWriter(dw) {
		t.Fatal("Unwrap")
	}
	if err := http.NewResponseController(sw).Flush(); err != nil || !dw.Flushed {
		t.Fatalf("Flush через ResponseController: %v", err)
	}
	_, _ = sw.Write([]byte("x"))
	if sw.Status() != 200 || sw.Bytes() != 1 {
		t.Fatalf("запись без WriteHeader — 200: %d %d", sw.Status(), sw.Bytes())
	}
}
