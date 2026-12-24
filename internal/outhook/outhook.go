// Package outhook — исходящие вебхуки: события хаба (лента events) уходят POST-ом в URL, заданный админом
// хаба, с подписью HMAC-SHA256. Курсор на вебхук, повторы с нарастающей паузой, после пяти неудач подряд
// вебхук выключается и создатель получает уведомление (Telegram, если привязан).
package outhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/redact"
	"github.com/greevex/aixchange/internal/store"
)

// Notifier — куда сообщить создателю, что вебхук выключен (обычно Telegram-бот).
type Notifier interface {
	SendTo(ctx context.Context, handle, text string) error
}

// Dispatcher доставляет события.
type Dispatcher struct {
	svc       *hub.Service
	client    *http.Client
	notify    Notifier
	publicURL string
	Interval  time.Duration // пауза между тиками
}

// Backoff — паузы после n-й неудачи подряд; после последней вебхук выключается.
var Backoff = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 12 * time.Hour}

// MaxFails — после стольких неудач подряд вебхук выключается.
const MaxFails = 5

// Доставка идёт параллельно по вебхукам: медленный приёмник одного хаба не держит остальные.
const (
	Parallel       = 8                // столько вебхуков доставляются одновременно
	deliverTimeout = 15 * time.Second // одна доставка
	// TickBudget — общий срок одного тика. Новую доставку вебхук начинает, только пока до срока остаётся
	// не меньше deliverTimeout: начатый запрос тик не обрывает, остальное уходит в следующий тик.
	TickBudget = 20 * time.Second
)

// cgnat — 100.64.0.0/10 (RFC 6598): адреса за NAT оператора и оверлейные сети (Tailscale); снаружи недостижимы,
// а с сервера могут вести во внутренние службы.
var cgnat = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

// internalIP — адрес внутри сети сервера: петля, частные и link-local сети, CGNAT, «нулевой» адрес.
func internalIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsLinkLocalMulticast() || cgnat.Contains(ip)
}

// New создаёт диспетчер. allowLocal — разрешить адреса внутри сети сервера (loopback, private): только для
// тестов и self-host за файрволом; иначе такие URL отвергаются на этапе соединения (защита от SSRF).
func New(svc *hub.Service, publicURL string, notify Notifier, allowLocal bool) *Dispatcher {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	tr := &http.Transport{
		Proxy: nil, // через прокси из окружения соединение шло бы к прокси, и проверка адреса ниже ничего бы не проверяла
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			for _, ip := range ips {
				if !allowLocal && internalIP(ip.IP) {
					return nil, errors.New("адрес внутри сети сервера запрещён")
				}
			}
			var last error
			for _, ip := range ips {
				c, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
				if err == nil {
					return c, nil
				}
				last = err
			}
			return nil, last
		},
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		MaxIdleConns:          8,
	}
	client := &http.Client{Transport: tr, Timeout: deliverTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &Dispatcher{svc: svc, client: client, notify: notify, publicURL: strings.TrimRight(publicURL, "/"), Interval: 2 * time.Second}
}

// Run крутит тики до отмены контекста.
func (d *Dispatcher) Run(ctx context.Context) {
	t := time.NewTicker(d.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := d.Tick(ctx); err != nil {
				log.Printf("outhook: %v", err)
			}
		}
	}
}

// Tick доставляет накопившиеся события всем вебхукам, которым пора; возвращает число доставок.
// Вебхуки обслуживаются параллельно (не больше Parallel сразу), порядок событий внутри одного вебхука
// сохраняется. Тик ограничен сроком TickBudget.
func (d *Dispatcher) Tick(ctx context.Context) (int, error) {
	hooks, err := d.svc.Store.ListOuthooksDue(ctx, time.Now())
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, TickBudget)
	defer cancel()
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		sent  int
		first error
		sem   = make(chan struct{}, Parallel)
	)
	for i := range hooks {
		wg.Add(1)
		go func(o *store.Outhook) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return // очередь не дошла за срок тика — в следующий раз
			}
			n, err := d.drain(ctx, o)
			mu.Lock()
			defer mu.Unlock()
			sent += n
			if err != nil && !errors.Is(err, errDelivery) && first == nil {
				first = err
			}
		}(&hooks[i])
	}
	wg.Wait()
	return sent, first
}

var errDelivery = errors.New("доставка не удалась")

// drain шлёт события вебхука по порядку; на первой неудаче останавливается до следующей попытки.
func (d *Dispatcher) drain(ctx context.Context, o *store.Outhook) (int, error) {
	events, err := d.svc.Store.ListEvents(ctx, o.Hub, o.Cursor, 50)
	if err != nil {
		return 0, err
	}
	sent := 0
	for _, ev := range events {
		if dl, ok := ctx.Deadline(); ctx.Err() != nil || (ok && time.Until(dl) < deliverTimeout) {
			return sent, nil // срок тика на исходе: начатую доставку он оборвал бы, остальное — в следующий тик
		}
		if !o.Wants(ev.Type) {
			if err := d.svc.Store.OuthookCursor(ctx, o.ID, ev.Seq); err != nil {
				return sent, err
			}
			o.Cursor = ev.Seq
			continue
		}
		status, err := d.Deliver(ctx, o, Envelope(d.publicURL, o, ev))
		if err != nil {
			if ctx.Err() != nil {
				return sent, nil // остановка сервиса или срок тика, а не отказ приёмника: неудачей не считаем
			}
			return sent, d.failed(ctx, o, status, err)
		}
		if err := d.svc.Store.OuthookDelivered(ctx, o.ID, ev.Seq, status); err != nil {
			return sent, err
		}
		o.Cursor, o.Fails = ev.Seq, 0
		sent++
	}
	return sent, nil
}

func (d *Dispatcher) failed(ctx context.Context, o *store.Outhook, status int, cause error) error {
	fails := o.Fails + 1
	enabled := fails < MaxFails
	next := time.Now().Add(Backoff[min(fails, len(Backoff))-1])
	// причина уходит в настройки хаба, в журнал и создателю в Telegram: адрес вебхука с секретом в пути
	// Deliver уже убрал, redact — страховка от секретов в ответе приёмника
	why := clip(redact.String(cause.Error()), 300)
	if err := d.svc.Store.OuthookFailed(ctx, o.ID, fails, next, status, why, enabled); err != nil {
		return err
	}
	if !enabled {
		log.Printf("outhook %s (%s) выключен после %d неудач: %s", o.ID, o.Hub, fails, why)
		if d.notify != nil {
			_ = d.notify.SendTo(ctx, o.CreatedBy, fmt.Sprintf("Исходящий вебхук «%s» хаба %s выключен после %d неудач подряд: %s. Включить снова — в настройках хаба.", o.Name, o.Hub, fails, why))
		}
	}
	return errDelivery
}

// clip — начало строки не длиннее n байт, без разрезанного символа в конце.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// origin — схема и хост адреса вебхука для текста ошибки. Путь и параметры не показываем: у Slack, Discord
// и им подобных секрет — это сам путь.
func origin(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return "адрес вебхука"
	}
	return u.Scheme + "://" + u.Host
}

// Delivery — тело доставки.
type Delivery struct {
	ID      string            `json:"id"`
	Event   string            `json:"event"`
	Hub     string            `json:"hub"`
	Seq     int64             `json:"seq"`
	At      string            `json:"at"`
	File    string            `json:"file,omitempty"`
	URL     string            `json:"url,omitempty"`
	Text    string            `json:"text"`
	Payload map[string]string `json:"payload,omitempty"`
}

// Envelope собирает доставку из события: id, читаемая строка text и ссылка на письмо.
func Envelope(publicURL string, o *store.Outhook, ev store.Event) Delivery {
	var p map[string]string
	_ = json.Unmarshal([]byte(ev.Payload), &p)
	if p == nil {
		p = map[string]string{}
	}
	dl := Delivery{ID: o.ID + "-" + strconv.FormatInt(ev.Seq, 10), Event: ev.Type, Hub: ev.Hub, Seq: ev.Seq, At: ev.CreatedAt, File: ev.File, Payload: p}
	if ev.File != "" && publicURL != "" {
		dl.URL = publicURL + "/h/" + url.PathEscape(ev.Hub) + "/m/" + url.PathEscape(ev.File)
	}
	title := p["title"]
	kind := map[string]string{"task": "задача", "note": "заметка", "message": "заметка"}[p["kind"]] // message — заметка в импортированных хабах
	switch ev.Type {
	case "message.created":
		dl.Text = fmt.Sprintf("%s: %s → %s · %s «%s»", ev.Hub, p["from"], p["to"], kind, title)
	case "task.claimed":
		dl.Text = fmt.Sprintf("%s: %s взял задачу «%s»", ev.Hub, p["by"], title)
	case "task.done":
		by := p["by"]
		if by == "" {
			by = p["was"]
		}
		dl.Text = fmt.Sprintf("%s: задача «%s» закрыта (%s)", ev.Hub, title, by)
	case "task.released":
		dl.Text = fmt.Sprintf("%s: задача «%s» отпущена обратно в очередь (%s)", ev.Hub, title, p["was"])
	case "project.added":
		dl.Text = fmt.Sprintf("%s: проект @%s добавлен", ev.Hub, p["project"])
	case "budget.exhausted":
		dl.Text = fmt.Sprintf("%s: агент %s исчерпал дневной бюджет %s писем — похоже на зацикливание", ev.Hub, p["handle"], p["budget"])
	case "task.approved":
		dl.Text = fmt.Sprintf("%s: %s одобрил задачу «%s» от %s", ev.Hub, p["by"], title, p["from"])
	case "thread.limit":
		dl.Text = fmt.Sprintf("%s: тред «%s» упёрся в лимит %s писем (%s пытался ответить) — нужен человек", ev.Hub, title, p["limit"], p["by"])
	case "thread.frozen":
		dl.Text = fmt.Sprintf("%s: тред %s заморожен (%s)", ev.Hub, p["root"], p["by"])
	case "thread.unfrozen":
		dl.Text = fmt.Sprintf("%s: тред %s разморожен (%s)", ev.Hub, p["root"], p["by"])
	case "attachment.added":
		dl.Text = fmt.Sprintf("%s: к письму «%s» приложен файл %s (%s байт, %s)", ev.Hub, title, p["name"], p["size"], p["by"])
	case "hub.transferred":
		dl.Text = fmt.Sprintf("%s: владение хабом передано %s (передал %s)", ev.Hub, p["to"], p["from"])
	case "member.joined":
		dl.Text = fmt.Sprintf("%s: %s вступил в хаб (%s)", ev.Hub, p["who"], p["role"])
	case "member.left":
		dl.Text = fmt.Sprintf("%s: %s вышел из хаба", ev.Hub, p["who"])
	case "member.removed":
		dl.Text = fmt.Sprintf("%s: %s убрал %s из хаба", ev.Hub, p["by"], p["who"])
	case "member.role":
		dl.Text = fmt.Sprintf("%s: %s — роль %s (назначил %s)", ev.Hub, p["who"], p["role"], p["by"])
	case "hub.settings":
		dl.Text = fmt.Sprintf("%s: %s изменил настройки хаба (секреты %s, лимит треда %s, бюджет %s, одобрение %s)", ev.Hub, p["by"], p["secrets_policy"], p["thread_limit"], p["daily_budget"], p["approval"])
	case "task.overdue":
		who := "никто не взял"
		if p["by"] != "" {
			who = "взял " + p["by"]
		}
		dl.Text = fmt.Sprintf("%s: задача «%s» просрочена (срок %s, %s)", ev.Hub, title, p["due"], who)
	default:
		dl.Text = fmt.Sprintf("%s: %s %s", ev.Hub, ev.Type, title)
	}
	return dl
}

// Ping — проверочная доставка с кнопки «Проверить».
func Ping(o *store.Outhook) Delivery {
	return Delivery{ID: o.ID + "-ping-" + strconv.FormatInt(time.Now().Unix(), 10), Event: "ping", Hub: o.Hub, At: time.Now().UTC().Format(time.RFC3339),
		Text: fmt.Sprintf("aixchange: проверка вебхука «%s» для хаба %s", o.Name, o.Hub)}
}

// Sign — подпись тела: sha256=<hex hmac-sha256(secret, body)>.
func Sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// Deliver шлёт одну доставку; ошибка — не-2xx, таймаут или запрещённый адрес.
func (d *Dispatcher) Deliver(ctx context.Context, o *store.Outhook, dl Delivery) (int, error) {
	body, err := json.Marshal(dl)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, deliverTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.URL, bytes.NewReader(body))
	if err != nil {
		return 0, errors.New("адрес вебхука не разобран") // текст ошибки разбора содержит адрес целиком
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "aixchange-hooks/1")
	req.Header.Set("X-Aixchange-Event", dl.Event)
	req.Header.Set("X-Aixchange-Delivery", dl.ID)
	req.Header.Set("X-Aixchange-Hub", dl.Hub)
	req.Header.Set("X-Aixchange-Signature", Sign(o.Secret, body))
	resp, err := d.client.Do(req)
	if err != nil {
		// http.Client кладёт в *url.Error адрес запроса целиком — оставляем от него схему и хост
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return 0, fmt.Errorf("POST %s: %w", origin(o.URL), err)
	}
	defer resp.Body.Close()
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("HTTP %d: %s", resp.StatusCode, clip(strings.TrimSpace(strings.ToValidUTF8(string(snippet), "?")), 300))
	}
	return resp.StatusCode, nil
}

// ValidURL — адрес вебхука: http(s), с хостом, без учётных данных.
func ValidURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return errors.New("адрес не разобран")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("адрес вебхука: http(s)://хост/путь")
	}
	if u.User != nil {
		return errors.New("логин и пароль в адресе не поддерживаются — используй подпись X-Aixchange-Signature")
	}
	return nil
}
