// Package reqlog — журнал запросов: одна строка на запрос с кодом ответа, размером, адресом клиента и тем,
// кто пришёл (аккаунт, устройство). По журналу должно быть видно, кто, что и с каким результатом делал.
package reqlog

import (
	"bufio"
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"time"
)

// Info — кто делает запрос; заполняют обработчики, когда узнают токен.
type Info struct {
	Handle, Device, Kind, Agent, IP string
}

type ctxKey struct{}

// Set запоминает, чей это запрос (если журнал подключён).
func Set(r *http.Request, handle, device, kind, agent string) {
	if in, ok := r.Context().Value(ctxKey{}).(*Info); ok && in != nil {
		in.Handle, in.Device, in.Kind, in.Agent = handle, device, kind, agent
	}
}

// From — кто делает запрос; false — контекст не от запроса HTTP.
func From(ctx context.Context) (Info, bool) {
	in, ok := ctx.Value(ctxKey{}).(*Info)
	if !ok || in == nil {
		return Info{}, false
	}
	return *in, true
}

// recorder — код ответа и число байт; не ломает long-poll (Flush) и перехват соединения (Hijack).
type recorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *recorder) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *recorder) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

func (w *recorder) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *recorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := w.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, fmt.Errorf("соединение не перехватывается")
}

func (w *recorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// clean — значение для журнала: без пробелов, кавычек и переводов строк, не длиннее n.
func clean(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r <= ' ' || r == '"' || r == 0x7f {
			return '_'
		}
		return r
	}, s)
	if len(s) > n {
		s = s[:n]
	}
	if s == "" {
		return "-"
	}
	return s
}

// Middleware пишет строку журнала на каждый запрос. clientIP — как узнать адрес клиента (за своим прокси),
// path — как показать путь (одноразовые коды из адреса в журнал не попадают). Проверки живости и статика
// не журналируются.
func Middleware(next http.Handler, clientIP func(*http.Request) string, path func(string) string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || strings.HasPrefix(r.URL.Path, "/static/") {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		in := &Info{IP: clientIP(r)}
		rec := &recorder{ResponseWriter: w}
		next.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), ctxKey{}, in)))
		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		line := fmt.Sprintf("http m=%s p=%s s=%d d=%s b=%d ip=%s", r.Method, clean(path(r.URL.Path), 200), status,
			time.Since(start).Round(time.Millisecond), rec.bytes, clean(in.IP, 45))
		if in.Handle != "" {
			line += " acc=" + clean(in.Handle, 64) + " dev=" + clean(in.Device, 64) + " kind=" + clean(in.Kind, 16)
			if in.Agent != "" {
				line += " agent=" + clean(in.Agent, 64)
			}
		}
		if ua := r.Header.Get("User-Agent"); ua != "" {
			line += " ua=" + clean(ua, 60)
		}
		log.Print(line)
	})
}
