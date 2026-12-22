// Package redact вычищает секреты из текстов, которые уходят наружу: в журнал, в чат, в поле «последняя
// ошибка». Два источника: значения, названные при запуске (токен Telegram-бота, пароль SMTP, токен метрик),
// и собственные форматы сервиса — адрес Bot API с токеном, токены устройств и ботов, ссылки входа,
// логин и пароль в URL.
package redact

import (
	"io"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// Mask — что остаётся на месте секрета.
const Mask = "<скрыто>"

// minSecret — значения короче не регистрируются: это уже слово, оно вычистило бы пол-журнала.
const minSecret = 8

var (
	mu     sync.RWMutex
	values []string // названные секреты, длинные раньше коротких
)

// Register называет значение, которое нельзя показывать. Пустые и короткие (меньше 8 байт) пропускаются.
func Register(secret string) {
	if len(secret) < minSecret {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	for _, v := range values {
		if v == secret {
			return
		}
	}
	values = append(values, secret)
	sort.SliceStable(values, func(i, j int) bool { return len(values[i]) > len(values[j]) })
}

// patterns — форматы, которые узнаются без регистрации. Несекретное начало остаётся: по нему видно, что это было.
var patterns = []struct {
	re   *regexp.Regexp
	repl string
}{
	{regexp.MustCompile(`bot\d+:[A-Za-z0-9_-]{30,}`), "bot" + Mask},             // https://api.telegram.org/bot<токен>/<метод>
	{regexp.MustCompile(`ax[db]_[a-z2-7]{16,}`), Mask},                          // токены устройств и ботов
	{regexp.MustCompile(`/mcp/k/[A-Za-z0-9_-]+`), "/mcp/k/" + Mask},             // ссылка MCP: ключ в адресе
	{regexp.MustCompile(`/login/(k|tg)/[A-Za-z0-9_-]+`), "/login/${1}/" + Mask}, // одноразовые ссылки входа
	{regexp.MustCompile(`(https?://)[^/\s]*:[^@\s]*@`), "${1}" + Mask + "@"},    // логин:пароль в адресе
}

// Secrets заменяет только названные значения. Для текста, где свои форматы законны: ссылка входа в чате
// владельца должна дойти целой, а токен бота не должен попасть туда никогда.
func Secrets(s string) string {
	mu.RLock()
	defer mu.RUnlock()
	for _, v := range values {
		if strings.Contains(s, v) {
			s = strings.ReplaceAll(s, v, Mask)
		}
	}
	return s
}

// String заменяет названные значения и узнаваемые форматы на «<скрыто>».
func String(s string) string {
	s = Secrets(s)
	for _, p := range patterns {
		s = p.re.ReplaceAllString(s, p.repl)
	}
	return s
}

// cleaned — ошибка с вычищенным текстом; исходная остаётся под Unwrap, чтобы работали errors.Is и errors.As.
type cleaned struct {
	msg string
	err error
}

func (e *cleaned) Error() string { return e.msg }
func (e *cleaned) Unwrap() error { return e.err }

// Err — та же ошибка с текстом без секретов (nil остаётся nil; чистая ошибка возвращается как есть).
func Err(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	clean := String(msg)
	if clean == msg {
		return err
	}
	return &cleaned{msg: clean, err: err}
}

type writer struct{ w io.Writer }

// Write чистит одну запись целиком и сообщает исходную длину: вызывающий не должен видеть «короткую запись».
func (rw writer) Write(p []byte) (int, error) {
	if _, err := io.WriteString(rw.w, String(string(p))); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Writer — обёртка для log.SetOutput: каждая запись журнала проходит через String. Журнал пишет запись
// одним вызовом Write, поэтому секрет не окажется разрезанным между двумя вызовами.
func Writer(w io.Writer) io.Writer { return writer{w: w} }
