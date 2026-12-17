package mail

import (
	"bufio"
	"context"
	"encoding/base64"
	"io"
	"mime"
	"mime/quotedprintable"
	"net"
	netmail "net/mail"
	"net/smtp"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/greevex/aixchange/internal/redact"
)

// fakeSMTP — минимальный SMTP-сервер: EHLO, AUTH PLAIN/LOGIN, MAIL, RCPT, DATA, QUIT. Запоминает одно письмо.
type fakeSMTP struct {
	ln        net.Listener
	ext       []string // строки расширений после приветствия EHLO
	rejectRcp bool

	mu                   sync.Mutex
	auth, from, to, data string
	done                 chan struct{}
}

func newFakeSMTP(t *testing.T, ext ...string) *fakeSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSMTP{ln: ln, ext: ext, done: make(chan struct{})}
	t.Cleanup(func() { ln.Close() })
	go f.serve()
	return f
}

func (f *fakeSMTP) port() int { return f.ln.Addr().(*net.TCPAddr).Port }

func (f *fakeSMTP) serve() {
	conn, err := f.ln.Accept()
	if err != nil {
		return
	}
	defer conn.Close()
	defer close(f.done)
	r := bufio.NewReader(conn)
	say := func(s string) { _, _ = io.WriteString(conn, s+"\r\n") }
	say("220 fake ESMTP")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		up := strings.ToUpper(line)
		switch {
		case strings.HasPrefix(up, "EHLO"):
			lines := append([]string{"fake greets you"}, f.ext...) // первая строка — приветствие, дальше расширения
			for i, e := range lines {
				if i == len(lines)-1 {
					say("250 " + e)
				} else {
					say("250-" + e)
				}
			}
		case strings.HasPrefix(up, "AUTH PLAIN"):
			f.mu.Lock()
			f.auth = line
			f.mu.Unlock()
			say("235 ok")
		case up == "AUTH LOGIN":
			say("334 " + base64.StdEncoding.EncodeToString([]byte("Username:")))
			u, _ := r.ReadString('\n')
			say("334 " + base64.StdEncoding.EncodeToString([]byte("Password:")))
			p, _ := r.ReadString('\n')
			ub, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(u))
			pb, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(p))
			f.mu.Lock()
			f.auth = "LOGIN " + string(ub) + " " + string(pb)
			f.mu.Unlock()
			say("235 ok")
		case strings.HasPrefix(up, "MAIL FROM:"):
			f.mu.Lock()
			f.from = line[len("MAIL FROM:"):]
			f.mu.Unlock()
			say("250 ok")
		case strings.HasPrefix(up, "RCPT TO:"):
			if f.rejectRcp {
				say("550 no such user")
				continue
			}
			f.mu.Lock()
			f.to = line[len("RCPT TO:"):]
			f.mu.Unlock()
			say("250 ok")
		case up == "DATA":
			say("354 go")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(strings.TrimPrefix(l, "."))
			}
			f.mu.Lock()
			f.data = b.String()
			f.mu.Unlock()
			say("250 queued")
		case up == "QUIT":
			say("221 bye")
			return
		default:
			say("500 what")
		}
	}
}

func TestValidAddress(t *testing.T) {
	for _, ok := range []string{"bob@example.org", " bob.smith+tag@mail.example.co ", "n.p@sub.example.net"} {
		if got, valid := ValidAddress(ok); !valid || got != strings.TrimSpace(ok) {
			t.Errorf("%q должен подойти, вышло %q %v", ok, got, valid)
		}
	}
	for _, bad := range []string{"", "bob", "bob@", "@example.org", "bob@localhost", "Bob <bob@example.org>", "bob@example.org, eve@example.org",
		"bob@exa mple.org", "bob@example.org\r\nBcc: eve@example.org", "bob@.example.org", "bob@example..org", "bob@example.org."} {
		if _, valid := ValidAddress(bad); valid {
			t.Errorf("%q не должен подойти", bad)
		}
	}
}

func TestNewConfig(t *testing.T) {
	if s, err := New(Config{}); s != nil || err != nil {
		t.Fatalf("без настроек почты нет: %v, %v", s, err)
	}
	if _, err := New(Config{Host: "smtp.example.org", From: "не адрес"}); err == nil {
		t.Fatal("плохой отправитель — ошибка")
	}
	if _, err := New(Config{Host: "smtp.example.org", From: "a@example.org", TLS: "maybe"}); err == nil {
		t.Fatal("непонятный режим TLS — ошибка")
	}
	s, err := New(Config{Host: "smtp.example.org", Port: 465, User: "robot@example.org", Password: "s3cr3t-pass", From: "robot@example.org"})
	if err != nil || s.mode != "tls" || s.from.Name != "aixchange" {
		t.Fatalf("порт 465 — TLS с первого байта, имя отправителя по умолчанию: %+v, %v", s, err)
	}
	if d := s.Describe(); !strings.Contains(d, "smtp.example.org:465") || strings.Contains(d, "s3cr3t-pass") || !strings.Contains(d, "robot@example.org") {
		t.Fatalf("описание: %s", d)
	}
	if s, _ := New(Config{Host: "smtp.example.org", From: "a@example.org"}); s.cfg.Port != 587 || s.mode != "auto" {
		t.Fatalf("по умолчанию 587 и auto: %d %s", s.cfg.Port, s.mode)
	}
}

func TestFromEnv(t *testing.T) {
	for _, k := range []string{"AIXCHANGE_SMTP_HOST", "AIXCHANGE_SMTP_PORT", "AIXCHANGE_SMTP_USER", "AIXCHANGE_SMTP_PASSWORD", "AIXCHANGE_SMTP_FROM", "AIXCHANGE_SMTP_TLS", "AIXCHANGE_MAIL_DIR"} {
		t.Setenv(k, "")
	}
	if c := FromEnv("https://aix.example.org"); c.Host != "" || c.From != "noreply@aix.example.org" {
		t.Fatalf("без окружения: %+v", c)
	}
	if c := FromEnv("http://127.0.0.1:8080"); c.From != "noreply@localhost.localdomain" {
		t.Fatalf("адрес по IP не годится в отправители: %s", c.From)
	}
	t.Setenv("AIXCHANGE_SMTP_HOST", "smtp.example.org")
	t.Setenv("AIXCHANGE_SMTP_PORT", "465")
	t.Setenv("AIXCHANGE_SMTP_USER", "robot@example.org")
	t.Setenv("AIXCHANGE_SMTP_PASSWORD", "secret")
	c := FromEnv("https://aix.example.org")
	if c.Host != "smtp.example.org" || c.Port != 465 || c.From != "robot@example.org" || c.Password != "secret" {
		t.Fatalf("из окружения: %+v", c)
	}
	t.Setenv("AIXCHANGE_SMTP_FROM", "aixchange <hello@example.org>")
	if c := FromEnv("https://aix.example.org"); c.From != "aixchange <hello@example.org>" {
		t.Fatalf("явный отправитель: %s", c.From)
	}
}

// Письмо по SMTP: аутентификация, конверт, заголовки, русский текст и ссылка целиком после декодирования.
func TestSendSMTP(t *testing.T) {
	f := newFakeSMTP(t, "AUTH PLAIN LOGIN")
	s, err := New(Config{Host: "127.0.0.1", Port: f.port(), User: "robot", Password: "pw", From: "aixchange <noreply@aix.example.org>"})
	if err != nil {
		t.Fatal(err)
	}
	link := "https://aix.example.org/login/k/abcdefghijklmnopqrstuvwxyz234567"
	body := "Привет!\n\nЛогин bob:\n" + link + "\n\nСсылка одноразовая.\n.точка в начале строки\n"
	if err := s.Send(context.Background(), "bob@example.org", "Вход в aixchange", body); err != nil {
		t.Fatal(err)
	}
	<-f.done
	raw, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(f.auth, "AUTH PLAIN "))
	if string(raw) != "\x00robot\x00pw" {
		t.Fatalf("AUTH PLAIN: %q", raw)
	}
	if f.from != "<noreply@aix.example.org>" || f.to != "<bob@example.org>" {
		t.Fatalf("конверт: %s → %s", f.from, f.to)
	}
	m, err := netmail.ReadMessage(strings.NewReader(f.data))
	if err != nil {
		t.Fatal(err)
	}
	subj, _ := new(mime.WordDecoder).DecodeHeader(m.Header.Get("Subject"))
	if subj != "Вход в aixchange" {
		t.Fatalf("тема: %q", subj)
	}
	if from, _ := m.Header.AddressList("From"); len(from) != 1 || from[0].Address != "noreply@aix.example.org" || from[0].Name != "aixchange" {
		t.Fatalf("From: %v", from)
	}
	if m.Header.Get("To") != "<bob@example.org>" || m.Header.Get("Message-Id") == "" || m.Header.Get("Date") == "" || m.Header.Get("Auto-Submitted") != "auto-generated" {
		t.Fatalf("заголовки: %v", m.Header)
	}
	if m.Header.Get("Content-Transfer-Encoding") != "quoted-printable" || !strings.Contains(m.Header.Get("Content-Type"), "utf-8") {
		t.Fatalf("кодировка: %v", m.Header)
	}
	got, _ := io.ReadAll(quotedprintable.NewReader(m.Body))
	if strings.ReplaceAll(string(got), "\r\n", "\n") != body {
		t.Fatalf("тело после декодирования:\n%q\nждали:\n%q", got, body)
	}
	if st := s.Status(); st.Sent != 1 || st.Failed != 0 || st.LastOK.IsZero() {
		t.Fatalf("счётчики: %+v", st)
	}
}

// Сервер без PLAIN — уходим на LOGIN; отказ адресата — понятная ошибка и счётчик.
func TestSendLoginAuthAndReject(t *testing.T) {
	f := newFakeSMTP(t, "AUTH LOGIN")
	s, _ := New(Config{Host: "127.0.0.1", Port: f.port(), User: "robot", Password: "pw", From: "noreply@aix.example.org"})
	if err := s.Send(context.Background(), "bob@example.org", "x", "y"); err != nil {
		t.Fatal(err)
	}
	<-f.done
	if f.auth != "LOGIN robot pw" {
		t.Fatalf("AUTH LOGIN: %q", f.auth)
	}
	f2 := newFakeSMTP(t)
	f2.rejectRcp = true
	s2, _ := New(Config{Host: "127.0.0.1", Port: f2.port(), From: "noreply@aix.example.org"})
	err := s2.Send(context.Background(), "ghost@example.org", "x", "y")
	if err == nil || !strings.Contains(err.Error(), "адресат ghost@example.org не принят") {
		t.Fatalf("отказ адресата: %v", err)
	}
	if st := s2.Status(); st.Failed != 1 || st.LastErr == "" || st.LastErrAt.IsZero() {
		t.Fatalf("счётчики: %+v", st)
	}
	if err := s2.Send(context.Background(), "не почта", "x", "y"); err == nil {
		t.Fatal("плохой адрес — ошибка без соединения")
	}
}

// Пароль не уходит по открытому соединению на чужой хост; обязательный STARTTLS не обходится.
func TestSendRefusesPlaintextPassword(t *testing.T) {
	f := newFakeSMTP(t, "AUTH PLAIN")
	s, _ := New(Config{Host: "localhost", Port: f.port(), User: "robot", Password: "pw", From: "noreply@aix.example.org", TLS: "starttls"})
	if err := s.Send(context.Background(), "bob@example.org", "x", "y"); err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatalf("без STARTTLS письмо уходить не должно: %v", err)
	}
	a := &loginAuth{user: "u", pass: "p"}
	if _, _, err := a.Start(&smtp.ServerInfo{Name: "smtp.example.org"}); err == nil {
		t.Fatal("LOGIN без TLS на чужой хост — отказ")
	}
	if _, _, err := a.Start(&smtp.ServerInfo{Name: "smtp.example.org", TLS: true}); err != nil {
		t.Fatalf("LOGIN по TLS: %v", err)
	}
}

// Режим auto: чужой сервер без STARTTLS — письмо (а в нём ссылка входа) открытым текстом не уходит;
// явный none — уходит; localhost без STARTTLS — уходит и в auto (см. TestSendSMTP).
func TestAutoRequiresSTARTTLSForRemoteHost(t *testing.T) {
	to := func(f *fakeSMTP) func(context.Context, string) (net.Conn, error) {
		return func(ctx context.Context, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", f.ln.Addr().String())
		}
	}
	f := newFakeSMTP(t, "AUTH PLAIN")
	s, err := New(Config{Host: "smtp.example.org", From: "noreply@aix.example.org"})
	if err != nil {
		t.Fatal(err)
	}
	if d := s.Describe(); !strings.Contains(d, "(STARTTLS,") {
		t.Errorf("описание: %s", d)
	}
	s.dial = to(f)
	err = s.Send(context.Background(), "bob@example.org", "Вход", "https://aix.example.org/login/k/abc")
	if err == nil || !strings.Contains(err.Error(), "не предлагает STARTTLS") || !strings.Contains(err.Error(), "AIXCHANGE_SMTP_TLS") {
		t.Fatalf("без STARTTLS на чужой хост письмо уходить не должно: %v", err)
	}
	<-f.done
	if f.from != "" || f.data != "" {
		t.Fatalf("письмо ушло открытым текстом: from=%q data=%q", f.from, f.data)
	}
	if st := s.Stats(); st.Sent != 0 || st.Failed != 1 {
		t.Fatalf("счётчики: %+v", st)
	}

	f2 := newFakeSMTP(t)
	s2, _ := New(Config{Host: "smtp.example.org", From: "noreply@aix.example.org", TLS: "none"})
	s2.dial = to(f2)
	if err := s2.Send(context.Background(), "bob@example.org", "Вход", "текст"); err != nil {
		t.Fatalf("явный none: %v", err)
	}
	<-f2.done
	if f2.to != "<bob@example.org>" || f2.data == "" {
		t.Fatalf("письмо по none не дошло: %q %q", f2.to, f2.data)
	}
	if st := s2.Stats(); st.Sent != 1 || st.Failed != 0 {
		t.Fatalf("счётчики: %+v", st)
	}
	if d := s2.Describe(); !strings.Contains(d, "без TLS") {
		t.Errorf("описание: %s", d)
	}
}

func TestIsLocalAndStats(t *testing.T) {
	for host, want := range map[string]bool{"localhost": true, "LOCALHOST.": true, "127.0.0.1": true, "127.0.0.2": true, "::1": true,
		"smtp.example.org": false, "10.0.0.5": false, "localhost.example.org": false, "": false} {
		if isLocal(host) != want {
			t.Errorf("isLocal(%q) = %v", host, !want)
		}
	}
	var none *Sender
	if none.Stats() != (Stats{}) {
		t.Error("ненастроенная почта — нулевые счётчики")
	}
	if s, _ := New(Config{Host: "localhost", From: "a@example.org"}); !strings.Contains(s.Describe(), "STARTTLS, если есть") {
		t.Errorf("localhost: %s", s.Describe())
	}
	// пароль SMTP вычищается из журнала и текстов ошибок
	const pw = "mail-test-password-1"
	if _, err := New(Config{Host: "smtp.example.org", From: "a@example.org", User: "robot", Password: pw}); err != nil {
		t.Fatal(err)
	}
	if got := redact.String("auth failed: " + pw); strings.Contains(got, pw) {
		t.Errorf("пароль не зарегистрирован в redact: %q", got)
	}
}

// Каталог вместо SMTP: письмо лежит файлом, ссылка в нём не разорвана переносами.
func TestSendToDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "mail")
	s, err := New(Config{Dir: dir, From: "noreply@aix.example.org"})
	if err != nil {
		t.Fatal(err)
	}
	link := "https://aix.example.org/login/k/" + strings.Repeat("a", 32) + "/and/a/very/long/tail/that/would/not/fit/into/76/columns"
	if err := s.Send(context.Background(), "bob@example.org", "Вход в aixchange", "Логин bob:\n"+link+"\n"); err != nil {
		t.Fatal(err)
	}
	files, _ := os.ReadDir(dir)
	if len(files) != 1 || !strings.HasSuffix(files[0].Name(), "-bob@example.org.eml") {
		t.Fatalf("файлы: %v", files)
	}
	b, _ := os.ReadFile(filepath.Join(dir, files[0].Name()))
	if !strings.Contains(string(b), link) || !strings.Contains(string(b), "To: <bob@example.org>") || !strings.Contains(string(b), "Логин bob:") {
		t.Fatalf("письмо в файле:\n%s", b)
	}
	if !strings.Contains(s.Describe(), dir) {
		t.Fatalf("описание: %s", s.Describe())
	}
}
