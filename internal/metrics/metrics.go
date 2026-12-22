// Package metrics — счётчики запросов и сводка сервиса в формате Prometheus (text exposition).
package metrics

import (
	"crypto/subtle"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/mail"
	"github.com/greevex/aixchange/internal/redact"
)

// Metrics — счётчики в памяти процесса.
type Metrics struct {
	mu      sync.Mutex
	reqs    map[string]int64 // class|status
	started time.Time

	// Mail — счётчики почты (*mail.Sender); nil — почта не настроена, строк о ней в /metrics нет.
	Mail interface{ Stats() mail.Stats }
}

// New создаёт счётчики.
func New() *Metrics { return &Metrics{reqs: map[string]int64{}, started: time.Now()} }

// StatusWriter — обёртка ответа, которая запоминает код ответа и число записанных байт тела. Flush
// и Unwrap пробрасываются: long-poll и git-стримы отдаются частями как раньше, а http.ResponseController
// (дедлайны записи, Hijack) находит исходный ответ.
type StatusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

// NewStatusWriter оборачивает ответ.
func NewStatusWriter(w http.ResponseWriter) *StatusWriter { return &StatusWriter{ResponseWriter: w} }

// WriteHeader запоминает первый окончательный код: 1xx — промежуточные, повторный вызов net/http не отправит.
func (w *StatusWriter) WriteHeader(code int) {
	if w.status == 0 && code >= 200 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *StatusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

// Flush пробрасывает потоковую отдачу (long-poll, git).
func (w *StatusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap — исходный ответ для http.ResponseController.
func (w *StatusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Status — код ответа; обработчик ничего не написал — 200, как ответит net/http.
func (w *StatusWriter) Status() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

// Bytes — сколько байт тела записано.
func (w *StatusWriter) Bytes() int64 { return w.bytes }

func classOf(path string) string {
	switch {
	case strings.HasPrefix(path, "/git/"):
		return "git"
	case strings.HasPrefix(path, "/v1/"):
		return "api"
	case path == "/mcp", strings.HasPrefix(path, "/mcp/"):
		return "mcp"
	case strings.HasPrefix(path, "/static/"), path == "/axc", path == "/skill":
		return "static"
	case path == "/metrics", path == "/healthz":
		return "ops"
	}
	return "web"
}

// Middleware считает запросы по классу пути и классу статуса.
func (m *Metrics) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := NewStatusWriter(w)
		next.ServeHTTP(sw, r)
		key := classOf(r.URL.Path) + "|" + fmt.Sprintf("%dxx", sw.Status()/100)
		m.mu.Lock()
		m.reqs[key]++
		m.mu.Unlock()
	})
}

// proxyHeaders — запрос пришёл через прокси: значит, «с этой машины» его прислал прокси, а не человек рядом.
var proxyHeaders = []string{"X-Forwarded-For", "X-Real-IP", "Forwarded"}

// access — можно ли отдать метрики: 0 — можно, иначе код отказа и текст. С токеном — только по нему
// (сравнение за постоянное время); без токена — только прямому запросу с этой же машины: loopback
// в RemoteAddr и ни одного заголовка прокси.
func access(r *http.Request, token string) (int, string) {
	if token != "" {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			return http.StatusUnauthorized, "aixchange: нужен токен метрик (Authorization: Bearer <AIXCHANGE_METRICS_TOKEN>)"
		}
		return 0, ""
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
		return http.StatusForbidden, "aixchange: /metrics без токена доступен только с этой машины — задай AIXCHANGE_METRICS_TOKEN"
	}
	for _, h := range proxyHeaders {
		if len(r.Header.Values(h)) > 0 {
			return http.StatusForbidden, "aixchange: /metrics через прокси — только с токеном, задай AIXCHANGE_METRICS_TOKEN"
		}
	}
	return 0, ""
}

// Handler отдаёт метрики. Доступ — см. access; токен называется пакету redact и в журнал не попадёт.
func (m *Metrics) Handler(svc *hub.Service, token string) http.HandlerFunc {
	redact.Register(token)
	return func(w http.ResponseWriter, r *http.Request) {
		if code, why := access(r, token); code != 0 {
			http.Error(w, why, code)
			return
		}
		st, err := svc.Store.Stats(r.Context())
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		var b strings.Builder
		fmt.Fprintf(&b, "# HELP aixchange_uptime_seconds Секунд с запуска процесса.\n# TYPE aixchange_uptime_seconds gauge\naixchange_uptime_seconds %d\n", int(time.Since(m.started).Seconds()))
		b.WriteString("# HELP aixchange_http_requests_total Запросов по классу пути и статуса.\n# TYPE aixchange_http_requests_total counter\n")
		m.mu.Lock()
		keys := make([]string, 0, len(m.reqs))
		for k := range m.reqs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			class, status, _ := strings.Cut(k, "|")
			fmt.Fprintf(&b, "aixchange_http_requests_total{class=%q,status=%q} %d\n", class, status, m.reqs[k])
		}
		m.mu.Unlock()
		if m.Mail != nil {
			ms := m.Mail.Stats()
			fmt.Fprintf(&b, "# HELP aixchange_mail_sent_total Писем отправлено с запуска.\n# TYPE aixchange_mail_sent_total counter\naixchange_mail_sent_total %d\n", ms.Sent)
			fmt.Fprintf(&b, "# HELP aixchange_mail_failed_total Писем не отправлено (сбой SMTP) с запуска.\n# TYPE aixchange_mail_failed_total counter\naixchange_mail_failed_total %d\n", ms.Failed)
		}
		for _, g := range []struct {
			name, help string
			v          int
		}{
			{"aixchange_hubs", "Хабов.", st.Hubs}, {"aixchange_accounts", "Активных аккаунтов.", st.Accounts},
			{"aixchange_messages_total", "Писем в индексе.", st.Messages}, {"aixchange_tasks_open", "Открытых задач.", st.OpenTasks},
			{"aixchange_memberships", "Участий в хабах.", st.Members}, {"aixchange_secrets_live", "Живых секретов vault.", st.Secrets},
			{"aixchange_telegram_chats", "Привязанных Telegram-чатов.", st.TelegramChats}, {"aixchange_waits_active", "Агентов в ожидании (wait) сейчас.", svc.Presence.WaitingTotal()},
			{"aixchange_webhooks", "Входящих вебхуков.", st.Webhooks}, {"aixchange_outhooks", "Исходящих вебхуков.", st.Outhooks},
			{"aixchange_outhooks_disabled", "Исходящих вебхуков, выключенных после неудач.", st.OuthooksDisabled}, {"aixchange_threads_frozen", "Замороженных тредов.", st.FrozenThreads},
		} {
			fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n%s %d\n", g.name, g.help, g.name, g.name, g.v)
		}
		_, _ = w.Write([]byte(b.String()))
	}
}
