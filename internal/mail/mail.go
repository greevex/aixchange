// Package mail — письма сервиса людям: ссылка для входа, подтверждение почты.
// Транспорт — обычный SMTP (почтовый провайдер, свой релей, локальный MTA); для тестов и отладки —
// каталог, куда письма складываются файлами. Очереди нет: письмо уходит сразу или не уходит,
// человек просит ссылку заново.
package mail

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net"
	netmail "net/mail"
	"net/smtp"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/greevex/aixchange/internal/redact"
)

// Config — куда и от чьего имени слать. Host или Dir пусты оба — почта не настроена.
type Config struct {
	Host     string // сервер SMTP
	Port     int    // 587, если не задан; 465 — TLS с первого байта
	User     string // логин; пусто — без аутентификации (локальный релей)
	Password string
	From     string // «aixchange <noreply@example.org>» или просто адрес
	TLS      string // auto (по умолчанию; без STARTTLS — только localhost) | starttls | tls | none (открытым текстом куда угодно)
	Dir      string // вместо SMTP: складывать письма файлами (тесты, отладка)
	Helo     string // имя в EHLO; по умолчанию — хост адреса отправителя
}

// FromEnv читает настройки из окружения: AIXCHANGE_SMTP_HOST, _PORT, _USER, _PASSWORD, _FROM, _TLS
// и AIXCHANGE_MAIL_DIR. publicURL подсказывает отправителя по умолчанию: noreply@<хост сервиса>.
func FromEnv(publicURL string) Config {
	c := Config{
		Host: strings.TrimSpace(os.Getenv("AIXCHANGE_SMTP_HOST")), User: strings.TrimSpace(os.Getenv("AIXCHANGE_SMTP_USER")),
		Password: os.Getenv("AIXCHANGE_SMTP_PASSWORD"), From: strings.TrimSpace(os.Getenv("AIXCHANGE_SMTP_FROM")),
		TLS: strings.TrimSpace(os.Getenv("AIXCHANGE_SMTP_TLS")), Dir: strings.TrimSpace(os.Getenv("AIXCHANGE_MAIL_DIR")),
	}
	c.Port, _ = strconv.Atoi(strings.TrimSpace(os.Getenv("AIXCHANGE_SMTP_PORT")))
	if c.From == "" {
		if _, ok := ValidAddress(c.User); ok {
			c.From = c.User
		} else if u, err := url.Parse(publicURL); err == nil && strings.Contains(u.Hostname(), ".") && net.ParseIP(u.Hostname()) == nil {
			c.From = "noreply@" + u.Hostname()
		} else {
			c.From = "noreply@localhost.localdomain"
		}
	}
	return c
}

// ValidAddress — голый адрес почты (без имени), пригодный для письма: name@домен.зона.
func ValidAddress(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 254 || strings.ContainsAny(s, " \t\r\n<>\"(),;:\\") {
		return "", false
	}
	a, err := netmail.ParseAddress(s)
	if err != nil || a.Address != s {
		return "", false
	}
	at := strings.LastIndex(s, "@")
	local, domain := s[:at], s[at+1:]
	if local == "" || !strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") || strings.Contains(domain, "..") {
		return "", false
	}
	return s, true
}

// Status — как почта работает с момента запуска (для админки).
type Status struct {
	Sent, Failed      int
	LastOK, LastErrAt time.Time
	LastErr           string
}

// Stats — счётчики для /metrics: писем отправлено и не отправлено с запуска процесса.
type Stats struct{ Sent, Failed int64 }

// Sender отправляет письма; потокобезопасен.
type Sender struct {
	cfg  Config
	from *netmail.Address
	mode string // tls | starttls | none | auto

	// dial — соединение с сервером SMTP без TLS (nil — обычный TCP); тесты подставляют фальшивый сервер
	// под нелокальным именем хоста.
	dial func(ctx context.Context, addr string) (net.Conn, error)

	mu sync.Mutex
	st Status
}

// New собирает отправителя. (nil, nil) — почта не настроена; ошибка — настроена, но неправильно.
// Пароль SMTP называется пакету redact: в журнал и в тексты ошибок он не попадёт.
func New(cfg Config) (*Sender, error) {
	if cfg.Host == "" && cfg.Dir == "" {
		return nil, nil
	}
	redact.Register(cfg.Password)
	from, err := netmail.ParseAddress(cfg.From)
	if err != nil {
		return nil, fmt.Errorf("адрес отправителя «%s» не разобрать (AIXCHANGE_SMTP_FROM: «aixchange <noreply@example.org>»)", cfg.From)
	}
	if from.Name == "" {
		from.Name = "aixchange"
	}
	s := &Sender{cfg: cfg, from: from}
	if s.cfg.Port == 0 {
		s.cfg.Port = 587
	}
	switch strings.ToLower(cfg.TLS) {
	case "", "auto":
		s.mode = "auto"
		if s.cfg.Port == 465 {
			s.mode = "tls"
		}
	case "tls", "ssl", "smtps":
		s.mode = "tls"
	case "starttls":
		s.mode = "starttls"
	case "none", "off":
		s.mode = "none"
	default:
		return nil, fmt.Errorf("AIXCHANGE_SMTP_TLS=%s не понимаю: auto, starttls, tls или none", cfg.TLS)
	}
	if s.cfg.Helo == "" {
		s.cfg.Helo = from.Address[strings.LastIndex(from.Address, "@")+1:]
	}
	return s, nil
}

// Describe — одной строкой, куда уходят письма (без пароля).
func (s *Sender) Describe() string {
	if s.cfg.Dir != "" {
		return "файлами в " + s.cfg.Dir + " от " + s.from.Address
	}
	auth := "без аутентификации"
	if s.cfg.User != "" {
		auth = "логин " + s.cfg.User
	}
	tlsMode := map[string]string{"auto": "STARTTLS", "starttls": "STARTTLS", "tls": "TLS", "none": "без TLS"}[s.mode]
	if s.mode == "auto" && isLocal(s.cfg.Host) {
		tlsMode = "STARTTLS, если есть"
	}
	return fmt.Sprintf("%s:%d (%s, %s) от %s", s.cfg.Host, s.cfg.Port, tlsMode, auth, s.from.Address)
}

// Status — счётчики и последняя ошибка.
func (s *Sender) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st
}

// Stats — счётчики отправок и сбоев для /metrics; у ненастроенной почты (nil) — нули.
func (s *Sender) Stats() Stats {
	if s == nil {
		return Stats{}
	}
	st := s.Status()
	return Stats{Sent: int64(st.Sent), Failed: int64(st.Failed)}
}

// Send отправляет текстовое письмо одному адресату.
func (s *Sender) Send(ctx context.Context, to, subject, body string) error {
	return s.SendList(ctx, to, subject, body, "")
}

// SendList — письмо рассылки: unsubscribe — ссылка, по которой почтовая программа отписывает одним нажатием
// (RFC 8058); пусто — обычное письмо.
func (s *Sender) SendList(ctx context.Context, to, subject, body, unsubscribe string) error {
	addr, ok := ValidAddress(to)
	if !ok {
		return fmt.Errorf("адрес «%s» не похож на почту", to)
	}
	var err error
	if s.cfg.Dir != "" {
		err = s.toFile(addr, s.compose(addr, subject, body, unsubscribe, false))
	} else {
		err = s.smtp(ctx, addr, s.compose(addr, subject, body, unsubscribe, true))
	}
	s.mu.Lock()
	if err != nil {
		s.st.Failed++
		s.st.LastErr, s.st.LastErrAt = redact.String(err.Error()), time.Now() // показывается в админке
	} else {
		s.st.Sent++
		s.st.LastOK = time.Now()
	}
	s.mu.Unlock()
	return err
}

// compose собирает письмо: заголовки и тело (quoted-printable для SMTP, как есть — для файла).
func (s *Sender) compose(to, subject, body, unsubscribe string, qp bool) []byte {
	id := make([]byte, 12)
	_, _ = rand.Read(id)
	var b bytes.Buffer
	fmt.Fprintf(&b, "From: %s\r\n", s.from.String())
	fmt.Fprintf(&b, "To: <%s>\r\n", to)
	fmt.Fprintf(&b, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", subject))
	fmt.Fprintf(&b, "Date: %s\r\n", time.Now().Format(time.RFC1123Z))
	fmt.Fprintf(&b, "Message-ID: <%s@%s>\r\n", hex.EncodeToString(id), s.cfg.Helo)
	if unsubscribe != "" && !strings.ContainsAny(unsubscribe, "\r\n<>") {
		fmt.Fprintf(&b, "List-Unsubscribe: <%s>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n", unsubscribe)
	}
	b.WriteString("MIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nAuto-Submitted: auto-generated\r\nX-Auto-Response-Suppress: All\r\n")
	body = strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\n", "\r\n")
	if !qp {
		b.WriteString("Content-Transfer-Encoding: 8bit\r\n\r\n")
		b.WriteString(body)
		return b.Bytes()
	}
	b.WriteString("Content-Transfer-Encoding: quoted-printable\r\n\r\n")
	w := quotedprintable.NewWriter(&b)
	_, _ = w.Write([]byte(body))
	_ = w.Close()
	return b.Bytes()
}

func (s *Sender) toFile(to string, msg []byte) error {
	if err := os.MkdirAll(s.cfg.Dir, 0o700); err != nil {
		return err
	}
	name := time.Now().UTC().Format("20060102T150405.000000000") + "-" + strings.Map(func(r rune) rune {
		if r == '@' || r == '.' || r == '-' || r == '_' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			return r
		}
		return '_'
	}, to) + ".eml"
	return os.WriteFile(filepath.Join(s.cfg.Dir, name), msg, 0o600)
}

// isLocal — сервер SMTP на этой же машине: письмо до него не идёт по сети.
func isLocal(host string) bool {
	if strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *Sender) smtp(ctx context.Context, to string, msg []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	hostport := net.JoinHostPort(s.cfg.Host, strconv.Itoa(s.cfg.Port))
	tlsCfg := &tls.Config{ServerName: s.cfg.Host, MinVersion: tls.VersionTLS12}
	var conn net.Conn
	var err error
	switch {
	case s.mode == "tls":
		conn, err = (&tls.Dialer{Config: tlsCfg}).DialContext(ctx, "tcp", hostport)
	case s.dial != nil:
		conn, err = s.dial(ctx, hostport)
	default:
		conn, err = (&net.Dialer{}).DialContext(ctx, "tcp", hostport)
	}
	if err != nil {
		return fmt.Errorf("нет связи с почтовым сервером %s: %v", hostport, err)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	c, err := smtp.NewClient(conn, s.cfg.Host)
	if err != nil {
		conn.Close()
		return fmt.Errorf("почтовый сервер %s не поздоровался: %v", hostport, err)
	}
	defer c.Close()
	if err := c.Hello(s.cfg.Helo); err != nil {
		return fmt.Errorf("EHLO: %v", err)
	}
	// auto без STARTTLS допускает открытый текст только до localhost: письмо несёт ссылку входа, и по сети
	// открытым текстом оно уходит лишь по явному AIXCHANGE_SMTP_TLS=none
	if s.mode == "starttls" || s.mode == "auto" {
		if ok, _ := c.Extension("STARTTLS"); ok {
			if err := c.StartTLS(tlsCfg); err != nil {
				return fmt.Errorf("STARTTLS: %v", err)
			}
		} else if s.mode == "starttls" || !isLocal(s.cfg.Host) {
			return fmt.Errorf("почтовый сервер %s не предлагает STARTTLS, открытым текстом не отправляю: для порта 465 задай AIXCHANGE_SMTP_TLS=tls, для релея в своей сети — none", hostport)
		}
	}
	if s.cfg.User != "" {
		ok, mechs := c.Extension("AUTH")
		if !ok {
			return errors.New("сервер не принимает логин и пароль на этом порту (нет AUTH) — проверь порт и режим TLS")
		}
		var auth smtp.Auth
		switch up := " " + strings.ToUpper(mechs) + " "; {
		case strings.Contains(up, " PLAIN "):
			auth = smtp.PlainAuth("", s.cfg.User, s.cfg.Password, s.cfg.Host)
		case strings.Contains(up, " LOGIN "):
			auth = &loginAuth{user: s.cfg.User, pass: s.cfg.Password}
		default:
			return fmt.Errorf("сервер предлагает только %s — нужен PLAIN или LOGIN", mechs)
		}
		if err := c.Auth(auth); err != nil {
			return fmt.Errorf("почтовый сервер не принял логин и пароль: %v", err)
		}
	}
	if err := c.Mail(s.from.Address); err != nil {
		return fmt.Errorf("отправитель %s не принят: %v", s.from.Address, err)
	}
	if err := c.Rcpt(to); err != nil {
		return fmt.Errorf("адресат %s не принят: %v", to, err)
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("DATA: %v", err)
	}
	if _, err := w.Write(msg); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("письмо не принято: %v", err)
	}
	_ = c.Quit()
	return nil
}

// loginAuth — AUTH LOGIN для серверов, которые не предлагают PLAIN. Пароль уходит только по TLS или на localhost.
type loginAuth struct{ user, pass string }

func (a *loginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS && !isLocal(server.Name) {
		return "", nil, errors.New("соединение не зашифровано — пароль не отправляю")
	}
	return "LOGIN", nil, nil
}

func (a *loginAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	switch strings.ToLower(strings.TrimRight(string(fromServer), ": ")) {
	case "username":
		return []byte(a.user), nil
	case "password":
		return []byte(a.pass), nil
	}
	return nil, fmt.Errorf("неожиданный запрос сервера: %q", fromServer)
}
