package redact

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// Выдуманные значения: настоящих токенов в тестах нет.
const (
	fakeBot  = "123456:TEST-TOKEN-xxxxxxxxxxxxxxxxxxxxxxxxxxxx"
	fakeSMTP = "s3cr3t-smtp-pass"
)

func TestStringPatterns(t *testing.T) {
	cases := []struct{ in, want string }{
		{`Post "https://api.telegram.org/bot` + fakeBot + `/sendMessage": dial tcp: i/o timeout`, `Post "https://api.telegram.org/bot<скрыто>/sendMessage": dial tcp: i/o timeout`},
		{"Get https://api.telegram.org/file/bot" + fakeBot + "/documents/x.txt", "Get https://api.telegram.org/file/bot<скрыто>/documents/x.txt"},
		{"токен axd_abcdefghijklmnopqrstuvwxyz234567 и axb_abcdefghijklmnop", "токен <скрыто> и <скрыто>"},
		{"GET /login/k/AbC_def-123 200", "GET /login/k/<скрыто> 200"},
		{"https://aix.example.org/login/tg/qwertyuiop", "https://aix.example.org/login/tg/<скрыто>"},
		{"remote https://bob:hunter2@git.example.org/repo.git", "remote https://<скрыто>@git.example.org/repo.git"},
		{"http://user:pw@127.0.0.1:8080/hook?x=1", "http://<скрыто>@127.0.0.1:8080/hook?x=1"},
		// похожее, но не секрет: остаётся как есть
		{"bot @testbot, axd_… в примере, /login/recover, https://aix.example.org:8443/h/work", "bot @testbot, axd_… в примере, /login/recover, https://aix.example.org:8443/h/work"},
		{"robot1:short и axd_short", "robot1:short и axd_short"},
		{"", ""},
	}
	for _, c := range cases {
		if got := String(c.in); got != c.want {
			t.Errorf("String(%q)\n = %q\nждали %q", c.in, got, c.want)
		}
	}
}

func TestRegister(t *testing.T) {
	Register(fakeSMTP)
	Register(fakeSMTP) // повтор не плодит записи
	Register("pw")     // короткое не регистрируется: иначе «pw» исчезло бы из всех текстов
	Register("")
	if got := String("535 auth failed for robot with " + fakeSMTP + " (pw)"); got != "535 auth failed for robot with <скрыто> (pw)" {
		t.Errorf("названный секрет: %q", got)
	}
	// длинное значение, внутри которого лежит короткое, вычищается целиком
	Register(fakeSMTP + "-and-more")
	if got := String("x " + fakeSMTP + "-and-more y"); got != "x <скрыто> y" {
		t.Errorf("вложенные секреты: %q", got)
	}
	// Secrets не трогает свои форматы: ссылка входа должна дойти до чата владельца
	link := "Вход: https://aix.example.org/login/tg/qwertyuiop, пароль " + fakeSMTP
	if got := Secrets(link); got != "Вход: https://aix.example.org/login/tg/qwertyuiop, пароль <скрыто>" {
		t.Errorf("Secrets: %q", got)
	}
}

func TestErr(t *testing.T) {
	if Err(nil) != nil {
		t.Fatal("nil остаётся nil")
	}
	plain := errors.New("хаб недоступен")
	if Err(plain) != plain {
		t.Error("чистая ошибка возвращается как есть")
	}
	// настоящая ошибка http.Client: *url.Error с полным адресом
	raw := fmt.Errorf("getUpdates: %w", &url.Error{Op: "Post", URL: "https://api.telegram.org/bot" + fakeBot + "/getUpdates", Err: context.DeadlineExceeded})
	clean := Err(raw)
	if strings.Contains(clean.Error(), "TEST-TOKEN") || !strings.Contains(clean.Error(), "bot<скрыто>/getUpdates") {
		t.Errorf("Err: %v", clean)
	}
	if !errors.Is(clean, context.DeadlineExceeded) {
		t.Error("errors.Is должен видеть причину под вычищенной ошибкой")
	}
	if s := fmt.Sprintf("%v | %s | %+v", clean, clean, clean); strings.Contains(s, "TEST-TOKEN") {
		t.Errorf("форматирование показывает токен: %s", s)
	}
	if wrapped := fmt.Errorf("telegram: %w", clean); strings.Contains(wrapped.Error(), "TEST-TOKEN") {
		t.Errorf("обёртка показывает токен: %v", wrapped)
	}
}

func TestWriter(t *testing.T) {
	var buf bytes.Buffer
	w := Writer(&buf)
	line := "telegram: getUpdates: Post \"https://api.telegram.org/bot" + fakeBot + "/getUpdates\": EOF\n"
	n, err := w.Write([]byte(line))
	if err != nil || n != len(line) {
		t.Fatalf("Write должен вернуть исходную длину: n=%d (ждали %d), err=%v", n, len(line), err)
	}
	if got := buf.String(); strings.Contains(got, "TEST-TOKEN") || !strings.HasSuffix(got, "/getUpdates\": EOF\n") {
		t.Errorf("запись: %q", got)
	}

	// как в сервисе: журнал поверх Writer, записи из многих горутин
	buf.Reset()
	lg := log.New(Writer(&safeBuffer{b: &buf}), "", 0)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			Register(fmt.Sprintf("parallel-secret-%03d", i))
			lg.Printf("GET /login/k/code%d и токен axd_abcdefghijklmnopqrstuvwxyz", i)
		}(i)
	}
	wg.Wait()
	out := buf.String()
	if strings.Count(out, "\n") != 50 || strings.Contains(out, "code") || strings.Contains(out, "axd_") {
		t.Errorf("журнал: %q", out)
	}
}

type safeBuffer struct {
	mu sync.Mutex
	b  *bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("диск полон") }

func TestWriterError(t *testing.T) {
	if n, err := Writer(failWriter{}).Write([]byte("x")); err == nil || n != 0 {
		t.Fatalf("ошибка нижнего писателя должна дойти: n=%d err=%v", n, err)
	}
}
