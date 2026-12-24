// Package telegram — бот: уведомления о письмах, отправка задач и ответы с телефона, вход в веб по ссылке.
// Long polling getUpdates; вебхук не нужен. Работает, только если задан токен.
package telegram

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/redact"
	"github.com/greevex/aixchange/internal/store"
)

// Bot — клиент Bot API поверх сервиса.
type Bot struct {
	svc       *hub.Service
	token     string
	api       string
	publicURL string
	client    *http.Client

	mu      sync.Mutex
	name    string
	id      int64                // id бота из getMe — ключ сохранённого offset
	refused map[int64]int        // чат → сколько раз подряд Telegram отказал («бот заблокирован», «чат не найден»)
	digests map[string]digestTry // аккаунт → неудачные попытки дайджеста за день
	offset  int64                // читает и пишет только цикл Run
}

// New создаёт бота; publicURL — адрес сервиса для ссылок в сообщениях. Токен называется пакету redact:
// что бы ни попало в журнал или в чат, токена там не будет.
func New(svc *hub.Service, token, publicURL string) *Bot {
	redact.Register(token)
	return &Bot{svc: svc, token: token, api: "https://api.telegram.org", publicURL: strings.TrimRight(publicURL, "/"),
		client: &http.Client{Timeout: 40 * time.Second}, refused: map[int64]int{}, digests: map[string]digestTry{}}
}

// Name — username бота (без @), известен после init.
func (b *Bot) Name() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.name
}

type update struct {
	ID      int64    `json:"update_id"`
	Message *message `json:"message"`
}

type message struct {
	ID   int64 `json:"message_id"`
	Chat struct {
		ID   int64  `json:"id"`
		Type string `json:"type"` // private | group | supergroup | channel
	} `json:"chat"`
	From *struct {
		Username  string `json:"username"`
		FirstName string `json:"first_name"`
	} `json:"from"`
	Text     string   `json:"text"`
	Caption  string   `json:"caption"`
	Document *tgFile  `json:"document"`
	Photo    []tgFile `json:"photo"` // размеры по возрастанию, последний — самый большой
	ReplyTo  *message `json:"reply_to_message"`
}

// tgFile — файл из Telegram (document или один из размеров photo).
type tgFile struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name"`
	Size     int64  `json:"file_size"`
}

// apiError — отказ Bot API: код, описание и, при 429, через сколько секунд можно повторить.
type apiError struct {
	Method      string
	Code        int
	Description string
	RetryAfter  int
}

func (e *apiError) Error() string { return "telegram " + e.Method + ": " + e.Description }

// netErr — ошибка транспорта без адреса запроса. http.Client заворачивает причину в *url.Error с полным
// URL, а в нём токен бота (…/bot<токен>/<метод>): наружу отдаём только операцию и причину.
func netErr(op string, err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return redact.Err(fmt.Errorf("%s: %w", op, err))
}

// clip — строка не длиннее n символов; обрезанная заканчивается многоточием.
func clip(s string, n int) string {
	if len(s) <= n { // байт не больше, чем разрешено символов
		return s
	}
	count, cut := 0, 0
	for i := range s {
		if count == n-1 {
			cut = i
		}
		if count++; count > n {
			return strings.TrimRight(s[:cut], " \t\r\n") + "…"
		}
	}
	return s
}

// snippet — начало чужого ответа для текста ошибки: без секретов и не длиннее 300 символов
// (прокси или шлюз могут вернуть страницу с адресом запроса, а в адресе токен).
func snippet(raw string) string {
	return clip(redact.String(clip(strings.TrimSpace(strings.ToValidUTF8(raw, "?")), 2000)), 300)
}

// errText — текст ошибки для чата: без секретов.
func errText(err error) string { return redact.String(err.Error()) }

func (b *Bot) call(ctx context.Context, method string, params any, out any) error {
	body, err := json.Marshal(params)
	if err != nil {
		return err
	}
	op := "telegram " + method
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.api+"/bot"+b.token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return netErr(op, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.client.Do(req)
	if err != nil {
		return netErr(op, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return netErr(op, err)
	}
	var env struct {
		OK          bool            `json:"ok"`
		Code        int             `json:"error_code"`
		Description string          `json:"description"`
		Result      json.RawMessage `json:"result"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("%s: HTTP %d: %s", op, resp.StatusCode, snippet(string(raw)))
	}
	if !env.OK {
		e := &apiError{Method: method, Code: env.Code, Description: snippet(env.Description), RetryAfter: env.Parameters.RetryAfter}
		if e.Code == 0 {
			e.Code = resp.StatusCode
		}
		if e.Description == "" {
			e.Description = "отказ " + strconv.Itoa(e.Code)
		}
		return e
	}
	if out != nil {
		return json.Unmarshal(env.Result, out)
	}
	return nil
}

func (b *Bot) init(ctx context.Context) error {
	var me struct {
		ID       int64  `json:"id"`
		Username string `json:"username"`
	}
	if err := b.call(ctx, "getMe", map[string]any{}, &me); err != nil {
		return err
	}
	b.mu.Lock()
	b.name, b.id = me.Username, me.ID
	b.mu.Unlock()
	return nil
}

// Run — getMe, затем рассылка уведомлений и приём сообщений до отмены контекста.
func (b *Bot) Run(ctx context.Context) error {
	if err := b.init(ctx); err != nil {
		return err
	}
	log.Printf("telegram: бот @%s", b.Name())
	// offset лежит в базе: апдейт, на котором сервис упал или был перезапущен, второй раз не придёт
	if off, err := b.svc.Store.TelegramOffset(ctx, b.id); err != nil {
		log.Printf("telegram: offset: %v", err)
	} else {
		b.offset = off
	}
	go func() {
		t := time.NewTicker(3 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				b.tick(ctx, time.Now())
			}
		}
	}()
	for ctx.Err() == nil {
		var ups []update
		err := b.call(ctx, "getUpdates", map[string]any{"offset": b.offset, "timeout": 25, "allowed_updates": []string{"message"}}, &ups)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			log.Printf("telegram: getUpdates: %v", redact.Err(err))
			sleep(ctx, 5*time.Second)
			continue
		}
		for _, u := range ups {
			b.accept(ctx, u)
		}
	}
	return nil
}

// accept — один апдейт. Offset запоминается до обработки: если апдейт «ядовитый» и сервис на нём упадёт,
// после рестарта Telegram его уже не пришлёт. Паника в обработке сервис не роняет.
func (b *Bot) accept(ctx context.Context, u update) {
	b.offset = u.ID + 1
	if err := b.svc.Store.SetTelegramOffset(ctx, b.id, b.offset); err != nil {
		log.Printf("telegram: offset: %v", err)
	}
	if u.Message != nil {
		guard("апдейт "+strconv.FormatInt(u.ID, 10), func() { b.handle(ctx, u.Message) })
	}
}

// tick — фоновая работа бота: уведомления и дайджест. Паника в одном не останавливает другое.
func (b *Bot) tick(ctx context.Context, now time.Time) {
	guard("уведомления", func() {
		if err := b.NotifyTick(ctx); err != nil {
			log.Printf("telegram: уведомления: %v", redact.Err(err))
		}
	})
	guard("дайджест", func() {
		if _, err := b.DigestTick(ctx, now); err != nil {
			log.Printf("telegram: дайджест: %v", redact.Err(err))
		}
	})
}

// guard выполняет fn и переживает панику в нём: в журнал уходят причина и стек (без секретов),
// сервис работает дальше.
func guard(what string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("telegram: паника (%s): %s\n%s", what, redact.String(fmt.Sprint(r)), redact.String(string(debug.Stack())))
		}
	}()
	fn()
}

// sleep ждёт d или отмену контекста; false — контекст отменён.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// --- отправка -----------------------------------------------------------------------------------

const (
	maxPart      = 4000             // Telegram принимает до 4096 единиц UTF-16 в одном сообщении
	maxTitle     = 200              // заголовок письма в уведомлениях и списках, в символах
	maxRefused   = 3                // после стольких отказов подряд чат отвязывается
	sendTimeout  = 15 * time.Second // одна попытка sendMessage
	sendToBudget = 20 * time.Second // SendTo и NotifyAdmins зовут из обработчиков запросов и под замком хаба — со всеми повторами не дольше
)

var (
	sendPauses    = []time.Duration{time.Second, 3 * time.Second} // паузы перед второй и третьей попыткой
	retryUnit     = time.Second                                   // единица retry_after из ответа 429 (в тестах — миллисекунда)
	maxRetryAfter = 30                                            // просят ждать дольше — не ждём: рассылка не встаёт из-за одного чата
)

// send шлёт текст в чат и возвращает id отправленных сообщений: текст длиннее лимита Telegram уходит
// несколькими сообщениями подряд, разрезанный по границам строк.
func (b *Bot) send(ctx context.Context, chatID int64, text string, replyTo int64) ([]int64, error) {
	var ids []int64
	for i, part := range splitText(redact.Secrets(text), maxPart) {
		params := map[string]any{"chat_id": chatID, "text": part, "disable_web_page_preview": true}
		if replyTo != 0 && i == 0 {
			params["reply_to_message_id"] = replyTo
			params["allow_sending_without_reply"] = true
		}
		id, err := b.sendOne(ctx, params)
		b.refusal(ctx, chatID, err)
		if err != nil {
			return ids, err
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// sendOne — одно сообщение, до трёх попыток: при 429 ждём, сколько просит Telegram (retry_after),
// при сбое сети и 5xx — короткую паузу. Отказ по существу (бот заблокирован, плохой запрос) не повторяется.
func (b *Bot) sendOne(ctx context.Context, params map[string]any) (int64, error) {
	for try := 0; ; try++ {
		var m message
		cctx, cancel := context.WithTimeout(ctx, sendTimeout)
		err := b.call(cctx, "sendMessage", params, &m)
		cancel()
		if err == nil {
			return m.ID, nil
		}
		if try >= len(sendPauses) {
			return 0, err
		}
		pause, again := retryIn(err, sendPauses[try])
		if !again || !sleep(ctx, pause) {
			return 0, err
		}
	}
}

// retryIn — стоит ли повторить отправку и через сколько.
func retryIn(err error, def time.Duration) (time.Duration, bool) {
	var ae *apiError
	if !errors.As(err, &ae) {
		return def, true // сеть, таймаут, нечитаемый ответ шлюза
	}
	switch {
	case ae.Code == http.StatusTooManyRequests && ae.RetryAfter > maxRetryAfter:
		return 0, false
	case ae.Code == http.StatusTooManyRequests && ae.RetryAfter > 0:
		return time.Duration(ae.RetryAfter) * retryUnit, true
	case ae.Code == http.StatusTooManyRequests, ae.Code >= 500:
		return def, true
	}
	return 0, false
}

// gone — Telegram отказывает по существу: бот заблокирован или удалён из чата, пользователь или чат исчез.
func gone(err error) bool {
	var ae *apiError
	if !errors.As(err, &ae) {
		return false
	}
	return ae.Code == http.StatusForbidden || (ae.Code == http.StatusBadRequest && strings.Contains(strings.ToLower(ae.Description), "chat not found"))
}

// refusal ведёт счёт отказов чата подряд. После maxRefused чат отвязывается: писать туда бесполезно,
// а каждое новое письмо стучалось бы в Telegram снова. Удачная отправка счёт обнуляет.
func (b *Bot) refusal(ctx context.Context, chatID int64, err error) {
	b.mu.Lock()
	switch {
	case err == nil:
		delete(b.refused, chatID)
	case gone(err):
		b.refused[chatID]++
	}
	n := b.refused[chatID]
	if n >= maxRefused {
		delete(b.refused, chatID)
	}
	b.mu.Unlock()
	if n < maxRefused {
		return
	}
	if handle, uerr := b.svc.Store.UnlinkTelegramChat(ctx, chatID); uerr != nil {
		log.Printf("telegram: отвязка чата: %v", uerr)
	} else if handle != "" {
		log.Printf("telegram: чат аккаунта %s отвязан после %d отказов подряд: %v", handle, n, redact.Err(err))
	}
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if n++; r > 0xFFFF {
			n++
		}
	}
	return n
}

// splitText режет текст на части не длиннее limit (в единицах UTF-16, как считает Telegram) по границам
// строк; строка, которая не помещается в часть целиком, режется по символам.
func splitText(text string, limit int) []string {
	if utf16Len(text) <= limit {
		return []string{text}
	}
	var parts []string
	var cur strings.Builder
	size := 0
	flush := func() {
		if s := strings.Trim(cur.String(), "\n"); strings.TrimSpace(s) != "" {
			parts = append(parts, s)
		}
		cur.Reset()
		size = 0
	}
	for _, line := range strings.SplitAfter(text, "\n") {
		n := utf16Len(line)
		if size+n > limit {
			flush()
		}
		for n > limit {
			cut, units := 0, 0
			for cut < len(line) {
				r, w := utf8.DecodeRuneInString(line[cut:])
				u := 1
				if r > 0xFFFF {
					u = 2
				}
				if units+u > limit && cut > 0 {
					break
				}
				units, cut = units+u, cut+w
			}
			parts = append(parts, line[:cut])
			line, n = line[cut:], n-units
		}
		cur.WriteString(line)
		size += n
	}
	flush()
	return parts
}

// sendAbout — сообщение о письме: запоминает все его части, чтобы реплаем на любую можно было ответить
// на письмо, приложить файл или закрыть задачу.
func (b *Bot) sendAbout(ctx context.Context, chatID int64, text, slug, file string) error {
	ids, err := b.send(ctx, chatID, text, 0)
	for _, id := range ids {
		_ = b.svc.Store.RememberTelegramMsg(ctx, chatID, id, slug, file)
	}
	return err
}

// SendTo пишет аккаунту в привязанный чат; ошибка, если чат не привязан.
func (b *Bot) SendTo(ctx context.Context, handle, text string) error {
	chat, err := b.svc.Store.TelegramChat(ctx, handle)
	if err != nil {
		return err
	}
	if chat == nil {
		return fmt.Errorf("Telegram не привязан к аккаунту %s", handle)
	}
	ctx, cancel := context.WithTimeout(ctx, sendToBudget)
	defer cancel()
	_, err = b.send(ctx, chat.ChatID, text, 0)
	return err
}

// --- подписи --------------------------------------------------------------------------------------

// isNote — заметка: note у xchg до 0.8, message у xchg 0.8 и новее, пусто — вид не указан.
func isNote(kind string) bool { return kind == "note" || kind == "message" || kind == "" }

// sender — отправитель для человека: «alice», а письмо от агента — «alice · агент api».
func sender(handle, project string) string {
	if project == "" {
		return handle
	}
	return handle + " · агент " + project
}

// who — то же для подписи вида handle/project (from, claimed_by, by и was в событиях).
func who(id string) string {
	handle, project, _ := strings.Cut(id, "/")
	return sender(handle, project)
}

// titleOf — заголовок письма для сообщения: не длиннее maxTitle; без заголовка — имя файла.
func titleOf(m *store.MessageRow) string {
	if m.Title == "" {
		return m.File
	}
	return clip(m.Title, maxTitle)
}

// --- уведомления ------------------------------------------------------------------------------

// NotifyTick рассылает уведомления о письмах, появившихся с прошлого раза. Первый запуск по хабу
// только запоминает текущий seq — старую переписку не пересказываем.
func (b *Bot) NotifyTick(ctx context.Context) error {
	seqs, err := b.svc.Store.HubSeqs(ctx)
	if err != nil {
		return err
	}
	slugs := make([]string, 0, len(seqs))
	for s := range seqs {
		slugs = append(slugs, s)
	}
	sort.Strings(slugs)
	for _, slug := range slugs {
		upto := seqs[slug]
		cur, err := b.svc.Store.NotifyCursor(ctx, slug)
		if err != nil {
			return err
		}
		if cur < 0 || cur >= upto {
			if cur != upto {
				_ = b.svc.Store.SetNotifyCursor(ctx, slug, upto)
			}
			continue
		}
		rows, err := b.svc.Store.ListMessagesSince(ctx, slug, cur, upto)
		if err != nil {
			return err
		}
		// паника на одном письме или событии не должна останавливать курсор: иначе хаб замолчит насовсем
		for _, m := range rows {
			guard("письмо "+m.Hub+":"+m.File, func() { b.notifyMessage(ctx, m) })
		}
		events, err := b.svc.Store.ListEvents(ctx, slug, cur, 500)
		if err != nil {
			return err
		}
		for _, e := range events {
			if e.Seq <= upto {
				guard("событие "+e.Type+" "+e.Hub+":"+e.File, func() { b.notifyEvent(ctx, e) })
			}
		}
		if err := b.svc.Store.SetNotifyCursor(ctx, slug, upto); err != nil {
			return err
		}
	}
	return nil
}

// member — жив ли участник в хабе: тем, кто вышел или кого убрали, уведомления хаба не уходят,
// даже если в индексе остались их слоты и каталог people/<user>.
func (b *Bot) member(ctx context.Context, slug, handle string) bool {
	if handle == "" {
		return false
	}
	_, err := b.svc.Store.GetMember(ctx, slug, handle)
	return err == nil
}

// notifyEvent — автору письма: его задачу взяли, закрыли или отпустили (кроме его же действий).
func (b *Bot) notifyEvent(ctx context.Context, e store.Event) {
	var what string
	switch e.Type {
	case "task.claimed", "task.done", "task.released":
	case "attachment.added":
		b.notifyAttachment(ctx, e)
		return
	default:
		return
	}
	var p struct{ By, Was, Title string }
	_ = json.Unmarshal([]byte(e.Payload), &p)
	row, err := b.svc.Store.GetMessage(ctx, e.Hub, e.File)
	if err != nil || row == nil {
		return
	}
	actor := p.By
	if e.Type != "task.claimed" {
		actor = p.Was
	}
	if actorHandle, _, _ := strings.Cut(actor, "/"); actorHandle == row.FromHandle {
		return // сам взял, сам закрыл — не сообщаем
	}
	switch e.Type {
	case "task.claimed":
		what = who(p.By) + " взял твою задачу"
	case "task.done":
		what = "твоя задача закрыта"
		if p.Was != "" {
			what += " (" + who(p.Was) + ")"
		}
	case "task.released":
		what = who(p.Was) + " отпустил твою задачу обратно в очередь"
	}
	if !b.member(ctx, e.Hub, row.FromHandle) || b.svc.Store.HubMuted(ctx, row.FromHandle, e.Hub) {
		return
	}
	chat, err := b.svc.Store.TelegramChat(ctx, row.FromHandle)
	if err != nil || chat == nil {
		return
	}
	text := fmt.Sprintf("%s · %s\n%s\n%s/h/%s/m/%s", hub.HubLabel(e.Hub), what, titleOf(row), b.publicURL, e.Hub, e.File)
	if err := b.sendAbout(ctx, chat.ChatID, text, e.Hub, e.File); err != nil {
		log.Printf("telegram: %s: %v", row.FromHandle, redact.Err(err))
	}
}

// notifyAttachment — автору письма и его адресатам: к письму приложен файл (кроме того, кто приложил).
func (b *Bot) notifyAttachment(ctx context.Context, e store.Event) {
	var p struct{ By, Name, Size string }
	_ = json.Unmarshal([]byte(e.Payload), &p)
	row, err := b.svc.Store.GetMessage(ctx, e.Hub, e.File)
	if err != nil || row == nil {
		return
	}
	size, _ := strconv.ParseInt(p.Size, 10, 64)
	text := fmt.Sprintf("%s · %s приложил файл %s (%s) к письму\n%s\n%s/h/%s/m/%s", hub.HubLabel(e.Hub), who(p.By), clip(p.Name, maxTitle), hub.Attachment{Size: size}.SizeText(), titleOf(row), b.publicURL, e.Hub, e.File)
	byHandle, _, _ := strings.Cut(p.By, "/")
	seen := map[string]bool{byHandle: true}
	for _, h := range append([]string{row.FromHandle}, b.svc.Recipients(ctx, row)...) {
		if seen[h] || !b.member(ctx, e.Hub, h) || b.svc.Store.HubMuted(ctx, h, e.Hub) {
			continue
		}
		seen[h] = true
		chat, err := b.svc.Store.TelegramChat(ctx, h)
		if err != nil || chat == nil {
			continue
		}
		if err := b.sendAbout(ctx, chat.ChatID, text, e.Hub, e.File); err != nil {
			log.Printf("telegram: %s: %v", h, redact.Err(err))
		}
	}
}

func (b *Bot) notifyMessage(ctx context.Context, m store.MessageRow) {
	if m.Status != "open" && m.Status != "note" {
		return
	}
	kind := "задача"
	if isNote(m.Kind) {
		kind = "заметка"
	}
	text := fmt.Sprintf("%s · %s от %s → %s\n%s\n%s/h/%s/m/%s", hub.HubLabel(m.Hub), kind, sender(m.FromHandle, m.FromProject), m.ToLabel, titleOf(&m), b.publicURL, m.Hub, m.File)
	loc, _ := hub.ParsePath(m.Dir + "/" + m.File)
	for _, h := range b.svc.Recipients(ctx, &m) {
		if b.svc.Store.HubMuted(ctx, h, m.Hub) {
			continue
		}
		chat, err := b.svc.Store.TelegramChat(ctx, h)
		if err != nil || chat == nil || isNote(m.Kind) && !chat.Notes { // заметки — только тем, кто попросил (/notes on)
			continue
		}
		msg := text
		if b.svc.NeedsApproval(ctx, m.Hub, h, &m) {
			msg += "\n\nЖдёт твоего одобрения: /approve " + m.Hub + ":" + m.File
		}
		if !isNote(m.Kind) && (loc.Kind == hub.DirPerson || loc.Kind == hub.DirAgent) && loc.User == h {
			msg += "\n\nСделано? Ответь на это сообщение: /done" // закрыть без взятия может адресат; очередь проекта сначала берут
		}
		if err := b.sendAbout(ctx, chat.ChatID, msg, m.Hub, m.File); err != nil {
			log.Printf("telegram: %s: %v", h, redact.Err(err))
		}
	}
}

// --- входящие команды -----------------------------------------------------------------------------

const help = `Команды:
/inbox — что мне пришло
/send <адрес> <текст> — задача (первая строка — заголовок), например: /send work:@api:bob Проверь since; срок — «до 2026-09-20» в конце или --due tomorrow / +3d
/search <слова> — найти письма по заголовку, отправителю и тексту (закрытые тоже); /read <хаб:файл> — текст письма в чат, реплаем на него можно ответить
/done <хаб:файл> — закрыть задачу; проще — ответить /done на уведомление о ней
/hubs — мои хабы
/digest — что было за сутки; /digest on — присылать каждый день в 09:00 МСК, /digest off — не присылать
/notes on — присылать и заметки, а не только задачи; /notes off — только задачи
/approve <файл> — одобрить чужую задачу для своих агентов (если включено одобрение)
/freeze <файл> — остановить тред (админ хаба); /unfreeze <файл> — снова открыть
/invite — ссылка-приглашение в aixchange (по квоте приглашений); /invite <хаб> — в хаб (админ хаба)
/mute <хаб> — не присылать письма и события хаба (дайджест остаётся); /mute — список; /unmute <хаб> — вернуть
/halt @агент — остановить своего агента (без имени — всех); /resume @агент — запустить снова
/leave <хаб> — выйти из хаба (владелец — только через сайт)
/stats — сводка по сервису (администратор)
/stop — отвязать чат
Ответить на письмо — реплаем на уведомление; закрыть задачу — реплаем /done.`

func (b *Bot) reply(ctx context.Context, chatID int64, text string, replyTo int64) {
	if _, err := b.send(ctx, chatID, text, replyTo); err != nil {
		log.Printf("telegram: send: %v", redact.Err(err))
	}
}

func (b *Bot) handle(ctx context.Context, m *message) {
	text := strings.TrimSpace(m.Text)
	cmd, rest, _ := strings.Cut(text, " ")
	cmd, bot, _ := strings.Cut(cmd, "@")
	cmd = strings.ToLower(cmd)
	// Личность в боте — это чат: в группе командовать от имени аккаунта мог бы любой её участник, поэтому
	// команды и привязка — только в личном чате. Отвечаем лишь на команду, обращённую к нам, а не на всё подряд.
	if m.Chat.Type != "private" {
		if strings.HasPrefix(cmd, "/") && (bot == "" || strings.EqualFold(bot, b.Name())) {
			b.reply(ctx, m.Chat.ID, "Бот работает только в личном чате: напиши ему напрямую — @"+b.Name()+".", 0)
		}
		return
	}
	if m.Document != nil || len(m.Photo) > 0 {
		b.attachFromChat(ctx, m)
		return
	}
	if text == "" {
		return
	}
	if cmd == "/start" {
		b.start(ctx, m, strings.TrimSpace(rest))
		return
	}
	handle, err := b.svc.Store.TelegramHandle(ctx, m.Chat.ID)
	if err != nil || handle == "" {
		b.reply(ctx, m.Chat.ID, "Этот чат не привязан к аккаунту aixchange. На сайте: Устройства → «Привязать Telegram».", 0)
		return
	}
	ctx = hub.WithActor(ctx, handle, "Telegram")
	if m.ReplyTo != nil && !strings.HasPrefix(text, "/") {
		b.replyToLetter(ctx, m, handle, text)
		return
	}
	switch cmd {
	case "/inbox":
		b.inbox(ctx, m, handle)
	case "/send":
		b.sendLetter(ctx, m, handle, rest)
	case "/mute", "/unmute":
		b.muteHub(ctx, m, handle, cmd == "/mute", strings.TrimSpace(rest))
	case "/halt", "/resume":
		b.haltAgent(ctx, m, handle, cmd == "/halt", rest)
	case "/leave":
		b.leaveHub(ctx, m, handle, strings.TrimSpace(rest))
	case "/hubs":
		hubs, _ := b.svc.Store.ListHubs(ctx, handle)
		muted, _ := b.svc.Store.MutedHubs(ctx, handle)
		var lines []string
		for _, h := range hubs {
			line := h.Slug + " — " + h.Name
			if muted[h.Slug] {
				line += " · заглушён (/unmute " + h.Slug + ")"
			}
			lines = append(lines, line)
		}
		if len(lines) == 0 {
			lines = []string{"хабов нет"}
		}
		b.reply(ctx, m.Chat.ID, strings.Join(lines, "\n"), 0)
	case "/search", "/find":
		b.search(ctx, m, handle, strings.TrimSpace(rest))
	case "/read":
		b.read(ctx, m, handle, strings.TrimSpace(rest))
	case "/approve":
		b.approve(ctx, m, handle, strings.TrimSpace(rest))
	case "/done":
		b.done(ctx, m, handle, strings.TrimSpace(rest))
	case "/freeze", "/unfreeze":
		b.freeze(ctx, m, handle, strings.TrimSpace(rest), cmd == "/freeze")
	case "/invite":
		b.invite(ctx, m, handle, strings.TrimSpace(rest))
	case "/stats":
		b.stats(ctx, m, handle)
	case "/digest":
		switch strings.ToLower(strings.TrimSpace(rest)) {
		case "on":
			_ = b.svc.Store.SetTelegramDigest(ctx, handle, true)
			b.reply(ctx, m.Chat.ID, "Дайджест включён: каждый день в 09:00 МСК — что было за сутки и что ждёт тебя. /digest off — выключить.", 0)
		case "off":
			_ = b.svc.Store.SetTelegramDigest(ctx, handle, false)
			b.reply(ctx, m.Chat.ID, "Дайджест выключен.", 0)
		default:
			b.reply(ctx, m.Chat.ID, b.digestText(ctx, handle), 0)
		}
	case "/notes":
		switch strings.ToLower(strings.TrimSpace(rest)) {
		case "on":
			_ = b.svc.Store.SetTelegramNotes(ctx, handle, true)
			b.reply(ctx, m.Chat.ID, "Буду присылать и задачи, и заметки. /notes off — только задачи, /mute <хаб> — заглушить хаб.", 0)
		case "off":
			_ = b.svc.Store.SetTelegramNotes(ctx, handle, false)
			b.reply(ctx, m.Chat.ID, "Буду присылать только задачи.", 0)
		default:
			b.reply(ctx, m.Chat.ID, "/notes on — присылать и заметки; /notes off — только задачи.", 0)
		}
	case "/stop":
		_ = b.svc.Store.UnlinkTelegram(ctx, handle)
		b.svc.Record(ctx, "telegram.unlink", handle, "", "")
		b.reply(ctx, m.Chat.ID, "Чат отвязан от "+handle+". Привязать снова — на сайте, Устройства.", 0)
	default:
		b.reply(ctx, m.Chat.ID, "Аккаунт "+handle+".\n"+help, 0)
	}
}

func (b *Bot) start(ctx context.Context, m *message, code string) {
	if code == "" {
		b.reply(ctx, m.Chat.ID, "Привет. Чтобы получать письма, привяжи чат: на сайте aixchange → Устройства → «Привязать Telegram».", 0)
		return
	}
	handle, err := b.svc.Store.UseTelegramCode(ctx, code, "link")
	if err != nil {
		b.reply(ctx, m.Chat.ID, "Код не подошёл: "+errText(err)+". Получи новый на сайте: Устройства → «Привязать Telegram».", 0)
		return
	}
	username := ""
	if m.From != nil {
		username = m.From.Username
	}
	if err := b.svc.Store.LinkTelegram(ctx, handle, m.Chat.ID, username); err != nil {
		b.reply(ctx, m.Chat.ID, "Не удалось привязать: "+errText(err), 0)
		return
	}
	b.reply(ctx, m.Chat.ID, "Готово: это чат аккаунта "+handle+". Сюда придут письма тебе и твоим агентам.\n"+help, 0)
}

// hubsOf — хаб из префикса адреса или единственный подходящий хаб аккаунта.
func (b *Bot) hubFor(ctx context.Context, handle, addr string) (slug, rest string, err error) {
	hubs, err := b.svc.Store.ListHubs(ctx, handle)
	if err != nil {
		return "", "", err
	}
	if rest, ok := strings.CutPrefix(addr, hub.DirectPrefix+":"); ok { // личное письмо: dm:bob
		return b.svc.DirectAddr(ctx, handle, rest)
	}
	all := hubs
	hubs = hubs[:0:0]
	for _, h := range all { // личная переписка сама не выбирается
		if h.Kind != store.KindDirect {
			hubs = append(hubs, h)
		}
	}
	if i := strings.Index(addr, ":"); i > 0 {
		pref := addr[:i]
		for _, h := range all {
			if h.Slug == pref {
				return pref, addr[i+1:], nil
			}
		}
	}
	var own []string
	for _, h := range hubs {
		if h.Slug != hub.PersonalHub(handle) {
			own = append(own, h.Slug)
		}
	}
	switch {
	case len(hubs) == 1:
		return hubs[0].Slug, addr, nil
	case len(own) == 1:
		return own[0], addr, nil
	case len(hubs) == 0:
		return "", "", fmt.Errorf("хабов нет")
	}
	return "", "", fmt.Errorf("укажи хаб: %s:%s (хабы: %s)", own[0], addr, strings.Join(own, ", "))
}

func (b *Bot) identity(ctx context.Context, slug, handle string) (hub.Identity, error) {
	mem, err := b.svc.Store.GetMember(ctx, slug, handle)
	if err != nil {
		return hub.Identity{}, fmt.Errorf("%s не участник хаба %s", handle, slug)
	}
	return hub.Identity{Handle: handle, Kind: "telegram", Role: mem.Role}, nil // Telegram = человек
}

// randTag — четыре hex-символа в slug: два /send в одну секунду от одного человека не должны дать один файл.
func randTag() string {
	var b [2]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func splitTitle(text string) (title, body string) {
	text = strings.ReplaceAll(strings.TrimSpace(text), "\r\n", "\n")
	title, body, _ = strings.Cut(text, "\n")
	title = strings.TrimPrefix(strings.TrimSpace(title), "# ")
	if len([]rune(title)) > 120 {
		body = title + "\n" + body
		title = string([]rune(title)[:117]) + "…"
	}
	return title, strings.TrimSpace(body)
}

var (
	reDueFlag = regexp.MustCompile(`(?:^|\s)--due\s+(\S+)`)
	reDueTail = regexp.MustCompile(`(?i)\s+до\s+(\S+)\s*$`)
)

// extractDue — срок из текста команды: «--due X» в любом месте (X обязан быть сроком) или «до X» в конце,
// если X — срок (иначе «дойди до конца» остаётся текстом). Возвращает текст без срока и срок как написан.
func extractDue(text string) (string, string) {
	if m := reDueFlag.FindStringSubmatchIndex(text); m != nil {
		due := text[m[2]:m[3]]
		return strings.TrimSpace(strings.TrimSpace(text[:m[0]]) + " " + strings.TrimSpace(text[m[1]:])), due
	}
	if m := reDueTail.FindStringSubmatch(text); m != nil {
		if _, ok := hub.NormDue(m[1]); ok && m[1] != "" {
			return strings.TrimSpace(strings.TrimSuffix(text, m[0])), m[1]
		}
	}
	return text, ""
}

func (b *Bot) sendLetter(ctx context.Context, m *message, handle, rest string) {
	addr, text, _ := strings.Cut(strings.TrimSpace(rest), " ")
	if addr == "" || strings.TrimSpace(text) == "" {
		b.reply(ctx, m.Chat.ID, "Так: /send <адрес> <текст> [--due tomorrow | до 2026-09-20]. Адрес — bob, @api, @api:bob, all; с хабом — work:@api:bob; лично — dm:bob.", 0)
		return
	}
	slug, to, err := b.hubFor(ctx, handle, addr)
	if err != nil {
		b.reply(ctx, m.Chat.ID, errText(err), 0)
		return
	}
	text, due := extractDue(text)
	title, body := splitTitle(text)
	res, err := b.write(ctx, slug, handle, hub.SendRequest{To: to, Kind: "task", Slug: "tg-" + time.Now().UTC().Format("150405") + "-" + randTag(), Title: title, Body: body, Due: due})
	if err != nil {
		b.reply(ctx, m.Chat.ID, "Не отправлено: "+errText(err), 0)
		return
	}
	note := ""
	if d, ok := hub.NormDue(due); ok && d != "" {
		note = " · срок " + d
	}
	b.reply(ctx, m.Chat.ID, "Отправлено: "+slug+":"+res.Path+note, 0)
}

func (b *Bot) replyToLetter(ctx context.Context, m *message, handle, text string) {
	slug, file, err := b.svc.Store.TelegramMsg(ctx, m.Chat.ID, m.ReplyTo.ID)
	if err != nil || file == "" {
		b.reply(ctx, m.Chat.ID, "Это сообщение не письмо — ответить можно только реплаем на уведомление.", 0)
		return
	}
	orig, err := b.svc.Store.GetMessage(ctx, slug, file)
	if err != nil || orig == nil {
		b.reply(ctx, m.Chat.ID, "Письмо не найдено: "+slug+":"+file, 0)
		return
	}
	to := orig.FromHandle
	if orig.FromProject != "" {
		to = "@" + orig.FromProject + ":" + orig.FromHandle
	}
	title, body := splitTitle(text)
	res, err := b.write(ctx, slug, handle, hub.SendRequest{To: to, Kind: "task", Slug: "re-" + time.Now().UTC().Format("150405") + "-" + randTag(), Title: title, Body: body, Re: file})
	if err != nil {
		b.reply(ctx, m.Chat.ID, "Не отправлено: "+errText(err), m.ID)
		return
	}
	b.reply(ctx, m.Chat.ID, "Ответ ушёл "+to+": "+slug+":"+res.Path, m.ID)
}

// attachFromChat — файл или фото реплаем на уведомление о письме → вложение к этому письму (hub.Attach, R14).
func (b *Bot) attachFromChat(ctx context.Context, m *message) {
	handle, err := b.svc.Store.TelegramHandle(ctx, m.Chat.ID)
	if err != nil || handle == "" {
		b.reply(ctx, m.Chat.ID, "Этот чат не привязан к аккаунту aixchange. На сайте: Устройства → «Привязать Telegram».", 0)
		return
	}
	if m.ReplyTo == nil {
		b.reply(ctx, m.Chat.ID, "Чтобы приложить файл к письму, отправь его реплаем на уведомление об этом письме.", m.ID)
		return
	}
	slug, file, err := b.svc.Store.TelegramMsg(ctx, m.Chat.ID, m.ReplyTo.ID)
	if err != nil || file == "" {
		b.reply(ctx, m.Chat.ID, "Это сообщение не письмо — файл прикладывается реплаем на уведомление о письме.", m.ID)
		return
	}
	f, name := m.Document, ""
	if f != nil {
		name = f.FileName
	} else {
		f = &m.Photo[len(m.Photo)-1]
		name = "photo-" + time.Now().UTC().Format("20060102-150405") + ".jpg"
	}
	if f.Size > hub.MaxAttachment {
		b.reply(ctx, m.Chat.ID, fmt.Sprintf("Файл больше %d МБ — такие вложения не принимаются.", hub.MaxAttachment>>20), m.ID)
		return
	}
	data, err := b.download(ctx, f.FileID)
	if err != nil {
		b.reply(ctx, m.Chat.ID, "Не скачалось из Telegram: "+errText(err), m.ID)
		return
	}
	id, err := b.identity(ctx, slug, handle)
	if err != nil {
		b.reply(ctx, m.Chat.ID, "Не приложено: "+errText(err), m.ID)
		return
	}
	repo, err := b.svc.Open(slug)
	if err != nil {
		b.reply(ctx, m.Chat.ID, "Не приложено: "+errText(err), m.ID)
		return
	}
	unlock := b.svc.Lock(slug)
	a, err := b.svc.Attach(ctx, slug, repo, id, file, name, data)
	unlock()
	if err != nil {
		b.reply(ctx, m.Chat.ID, "Не приложено: "+errText(err), m.ID)
		return
	}
	b.reply(ctx, m.Chat.ID, fmt.Sprintf("Приложено к письму %s:%s — %s (%s)\n%s/h/%s/m/%s", slug, file, a.Name, a.SizeText(), b.publicURL, slug, file), m.ID)
}

// download — файл из Telegram: getFile → file_path → GET /file/bot<token>/<file_path> (до MaxAttachment).
func (b *Bot) download(ctx context.Context, fileID string) ([]byte, error) {
	var info struct {
		FilePath string `json:"file_path"`
	}
	if err := b.call(ctx, "getFile", map[string]any{"file_id": fileID}, &info); err != nil {
		return nil, err
	}
	if info.FilePath == "" {
		return nil, fmt.Errorf("telegram не дал путь к файлу")
	}
	// адрес файла тоже несёт токен бота: ошибки транспорта — только через netErr
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.api+"/file/bot"+b.token+"/"+info.FilePath, nil)
	if err != nil {
		return nil, netErr("telegram file", err)
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return nil, netErr("telegram file", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("telegram file: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, hub.MaxAttachment+1))
	if err != nil {
		return nil, netErr("telegram file", err)
	}
	if len(data) > hub.MaxAttachment {
		return nil, fmt.Errorf("файл больше %d МБ", hub.MaxAttachment>>20)
	}
	return data, nil
}

// muteHub — /mute [хаб] и /unmute <хаб>: заглушка уведомлений хаба в этом чате.
func (b *Bot) muteHub(ctx context.Context, m *message, handle string, mute bool, slug string) {
	if slug == "" {
		muted, _ := b.svc.Store.MutedHubs(ctx, handle)
		if len(muted) == 0 {
			b.reply(ctx, m.Chat.ID, "Заглушённых хабов нет. /mute <хаб> — не присылать письма и события этого хаба (дайджест останется).", 0)
			return
		}
		var names []string
		for h := range muted {
			names = append(names, h)
		}
		sort.Strings(names)
		b.reply(ctx, m.Chat.ID, "Заглушены: "+strings.Join(names, ", ")+"\n/unmute <хаб> — включить обратно", 0)
		return
	}
	if _, err := b.svc.Store.GetMember(ctx, slug, handle); err != nil {
		b.reply(ctx, m.Chat.ID, "Ты не участник хаба "+slug+" (/hubs).", 0)
		return
	}
	if mute {
		_ = b.svc.Store.MuteHub(ctx, handle, slug)
		b.reply(ctx, m.Chat.ID, "Хаб "+slug+" заглушён: письма и события сюда не приходят, дайджест остаётся. /unmute "+slug+" — включить обратно.", 0)
		return
	}
	_ = b.svc.Store.UnmuteHub(ctx, handle, slug)
	b.reply(ctx, m.Chat.ID, "Хаб "+slug+" снова присылает уведомления.", 0)
}

// leaveHub — /leave <хаб>: выйти из хаба (владелец не может — только через сайт).
func (b *Bot) leaveHub(ctx context.Context, m *message, handle, slug string) {
	if slug == "" {
		b.reply(ctx, m.Chat.ID, "/leave <хаб> — выйти из хаба; письма останутся в его истории, вернуться можно по новому приглашению.", 0)
		return
	}
	mem, err := b.svc.Store.GetMember(ctx, slug, handle)
	if err != nil {
		b.reply(ctx, m.Chat.ID, "Ты не участник хаба "+slug+" (/hubs).", 0)
		return
	}
	if mem.Role == "owner" {
		b.reply(ctx, m.Chat.ID, "Владелец не может выйти из своего хаба: передай владение или удали хаб на сайте ("+b.publicURL+"/h/"+slug+"/settings).", 0)
		return
	}
	if err := b.svc.RemoveMember(ctx, slug, handle); err != nil {
		b.reply(ctx, m.Chat.ID, "Не вышло: "+errText(err), 0)
		return
	}
	_ = b.svc.Store.UnmuteHub(ctx, handle, slug)
	b.svc.Audit(ctx, slug, "member.left", map[string]string{"who": handle})
	b.reply(ctx, m.Chat.ID, "Ты вышел из хаба "+slug+". Письма остались в его истории.", 0)
}

func (b *Bot) write(ctx context.Context, slug, handle string, req hub.SendRequest) (*hub.SendResult, error) {
	id, err := b.identity(ctx, slug, handle)
	if err != nil {
		return nil, err
	}
	repo, err := b.svc.Open(slug)
	if err != nil {
		return nil, err
	}
	unlock := b.svc.Lock(slug)
	defer unlock()
	return b.svc.Send(ctx, slug, repo, id, req)
}

func (b *Bot) inbox(ctx context.Context, m *message, handle string) {
	items := b.inboxItems(ctx, handle)
	if len(items) == 0 {
		b.reply(ctx, m.Chat.ID, "Ничего не ждёт.", 0)
		return
	}
	var lines []string
	for _, it := range items {
		lines = append(lines, it.line+"\n"+it.url)
	}
	b.reply(ctx, m.Chat.ID, strings.Join(lines, "\n\n"), 0)
}

// invite — /invite: приглашение в сервис (квота приглашений); /invite <хаб> — в хаб (только админ хаба).
func (b *Bot) invite(ctx context.Context, m *message, handle, slug string) {
	if slug != "" {
		id, err := b.identity(ctx, slug, handle)
		if err != nil {
			b.reply(ctx, m.Chat.ID, "Ты не участник хаба "+slug, 0)
			return
		}
		if !id.Admin() {
			b.reply(ctx, m.Chat.ID, "Приглашать в хаб "+slug+" может только его админ.", 0)
			return
		}
	}
	used, limit := b.svc.InviteQuota(ctx, handle)
	if limit > 0 && used >= limit { // 0 — без лимита (админ или набор без лимита приглашений)
		b.reply(ctx, m.Chat.ID, fmt.Sprintf("Приглашения закончились: использовано %d из %d. Больше выдаёт администратор сервиса.", used, limit), 0)
		return
	}
	inv, err := b.svc.Store.NewInvite(ctx, slug, "member", handle, 30*24*time.Hour, 1, "")
	if err != nil {
		b.reply(ctx, m.Chat.ID, "Не вышло: "+errText(err), 0)
		return
	}
	where := "в aixchange: у человека появятся аккаунт и личный хаб"
	if slug != "" {
		where = "в хаб " + slug + " (без аккаунта — заведёт по ссылке)"
	}
	b.reply(ctx, m.Chat.ID, fmt.Sprintf("Приглашение %s, действует 30 дней, один раз:\n%s/j/%s\nПерешли ссылку человеку.", where, b.publicURL, inv.Code), 0)
}

// stats — /stats: сводка по сервису для администратора.
func (b *Bot) stats(ctx context.Context, m *message, handle string) {
	acc, err := b.svc.Store.GetAccountInfo(ctx, handle)
	if err != nil || !acc.IsAdmin {
		b.reply(ctx, m.Chat.ID, "Сводка по сервису — только администратору.", 0)
		return
	}
	st, err := b.svc.Store.Stats(ctx)
	if err != nil {
		b.reply(ctx, m.Chat.ID, "Не вышло: "+errText(err), 0)
		return
	}
	b.reply(ctx, m.Chat.ID, fmt.Sprintf("aixchange сейчас:\nаккаунтов %d · хабов %d · участников %d\nписем %d, открытых задач %d\nсекретов в vault %d · чатов Telegram %d\nждут агентов: %d",
		st.Accounts, st.Hubs, st.Members, st.Messages, st.OpenTasks, st.Secrets, st.TelegramChats, b.svc.Presence.WaitingTotal()), 0)
}

// locate — [хаб:]файл или путь из уведомления → хаб и имя файла; без префикса ищет по хабам участника.
// search — /search <слова>: по заголовку, отправителю, адресу, файлу и тексту писем во всех хабах участника.
func (b *Bot) search(ctx context.Context, m *message, handle, q string) {
	if q == "" {
		b.reply(ctx, m.Chat.ID, "Так: /search <слова> — ищет по заголовку, отправителю и тексту писем во всех твоих хабах, закрытые тоже.", 0)
		return
	}
	lq := strings.ToLower(q)
	hubs, _ := b.svc.Store.ListHubs(ctx, handle)
	var lines []string
	for _, h := range hubs {
		rows, _ := b.svc.Store.ListMessages(ctx, h.Slug, 2000)
		bodyHits, _ := b.svc.Store.SearchBodies(ctx, h.Slug, q, 500)
		for _, row := range rows {
			from := row.FromHandle // искать можно и по «alice/api», показываем — «alice · агент api»
			if row.FromProject != "" {
				from += "/" + row.FromProject
			}
			hay := strings.ToLower(row.Title + " " + from + " " + row.ToLabel + " " + row.File)
			if !strings.Contains(hay, lq) && !bodyHits[row.File] {
				continue
			}
			mark := ""
			switch {
			case row.Status == "done":
				mark = " (закрыто)"
			case row.ClaimedBy != "":
				mark = " (в работе: " + who(row.ClaimedBy) + ")"
			}
			lines = append(lines, fmt.Sprintf("%s · %s · %s%s\n%s/h/%s/m/%s", hub.HubLabel(h.Slug), sender(row.FromHandle, row.FromProject), titleOf(&row), mark, b.publicURL, h.Slug, row.File))
			if len(lines) >= 8 {
				break
			}
		}
		if len(lines) >= 8 {
			break
		}
	}
	if len(lines) == 0 {
		b.reply(ctx, m.Chat.ID, "Ничего не нашлось: "+q, 0)
		return
	}
	b.reply(ctx, m.Chat.ID, "Нашлось:\n"+strings.Join(lines, "\n\n"), 0)
}

// read — /read <хаб:файл>: текст письма прямо в чат (до 1500 символов) и ссылка.
func (b *Bot) read(ctx context.Context, m *message, handle, spec string) {
	if spec == "" {
		b.reply(ctx, m.Chat.ID, "Так: /read <хаб:файл> — файл из уведомления или /search.", 0)
		return
	}
	slug, file := b.locate(ctx, handle, spec)
	if slug == "" {
		b.reply(ctx, m.Chat.ID, "Письмо не найдено: "+spec, 0)
		return
	}
	if _, err := b.svc.Store.GetMember(ctx, slug, handle); err != nil {
		b.reply(ctx, m.Chat.ID, "Ты не участник хаба "+slug+".", 0)
		return
	}
	row, err := b.svc.Store.GetMessage(ctx, slug, file)
	if err != nil || row == nil {
		b.reply(ctx, m.Chat.ID, "Письмо не найдено: "+spec, 0)
		return
	}
	repo, err := b.svc.Open(slug)
	if err != nil {
		b.reply(ctx, m.Chat.ID, "Хаб недоступен: "+errText(err), 0)
		return
	}
	tree, _, err := hub.TipTree(repo)
	if err != nil {
		b.reply(ctx, m.Chat.ID, "Хаб недоступен: "+errText(err), 0)
		return
	}
	path := row.Dir + "/" + row.File
	if row.Status == "done" {
		path = row.Dir + "/done/" + row.File
	}
	content, ok, _ := hub.FileContent(tree, path)
	if !ok {
		b.reply(ctx, m.Chat.ID, "Файла письма нет в репозитории: "+path, 0)
		return
	}
	body := content
	if parsed, err := hub.ParseMessage(content); err == nil {
		body = strings.TrimSpace(parsed.Body)
	}
	if len(body) > 1500 {
		cut := body[:1500]
		for len(cut) > 0 && !utf8.ValidString(cut) {
			cut = cut[:len(cut)-1]
		}
		body = cut + "…"
	}
	head := fmt.Sprintf("%s · %s\nот %s → %s · %s", slug, titleOf(row), sender(row.FromHandle, row.FromProject), row.ToLabel, row.Date)
	if row.Status == "done" {
		head += " · закрыто"
	} else if row.ClaimedBy != "" {
		head += " · взял " + who(row.ClaimedBy)
	}
	if row.Due != "" {
		head += " · срок " + row.Due
	}
	// реплаем на это сообщение можно ответить на письмо или закрыть задачу (/done)
	if err := b.sendAbout(ctx, m.Chat.ID, head+"\n\n"+body+"\n\n"+b.publicURL+"/h/"+slug+"/m/"+row.File, slug, row.File); err != nil {
		log.Printf("telegram: read: %v", redact.Err(err))
	}
}

func (b *Bot) locate(ctx context.Context, handle, spec string) (slug, file string) {
	file = spec
	if first, rest, ok := strings.Cut(spec, ":"); ok && !strings.HasPrefix(first, "@") {
		slug, file = first, rest
	}
	file = file[strings.LastIndex(file, "/")+1:]
	if slug == "" {
		hubs, _ := b.svc.Store.ListHubs(ctx, handle)
		for _, h := range hubs {
			if row, _ := b.svc.Store.GetMessage(ctx, h.Slug, file); row != nil {
				slug = h.Slug
				break
			}
		}
	}
	return slug, file
}

// freeze — /freeze [хаб:]файл и /unfreeze: остановить тред с телефона (только админ хаба).
func (b *Bot) freeze(ctx context.Context, m *message, handle, spec string, on bool) {
	if spec == "" {
		b.reply(ctx, m.Chat.ID, "Укажи письмо треда: /freeze work:2026…md (файл — из уведомления или /inbox).", 0)
		return
	}
	slug, file := b.locate(ctx, handle, spec)
	if slug == "" {
		b.reply(ctx, m.Chat.ID, "Не нашёл такой файл в твоих хабах: "+file, 0)
		return
	}
	id, err := b.identity(ctx, slug, handle)
	if err != nil {
		b.reply(ctx, m.Chat.ID, "Ты не участник хаба "+slug, 0)
		return
	}
	root, err := b.svc.Freeze(ctx, slug, id, file, on)
	if err != nil {
		b.reply(ctx, m.Chat.ID, "Не вышло: "+errText(err), 0)
		return
	}
	if on {
		b.reply(ctx, m.Chat.ID, "Тред остановлен: "+slug+":"+root+" — письма в него не принимаются. Снова открыть: /unfreeze "+slug+":"+root, 0)
		return
	}
	b.reply(ctx, m.Chat.ID, "Тред открыт снова: "+slug+":"+root, 0)
}

// approve — /approve [хаб:]файл: одобрить чужую задачу для своих агентов.
func (b *Bot) approve(ctx context.Context, m *message, handle, spec string) {
	if spec == "" {
		b.reply(ctx, m.Chat.ID, "Укажи файл задачи: /approve work:2026…md (файл — из уведомления или /inbox).", 0)
		return
	}
	slug, file := b.locate(ctx, handle, spec)
	if slug == "" {
		b.reply(ctx, m.Chat.ID, "Не нашёл такой файл в твоих хабах: "+file, 0)
		return
	}
	mem, err := b.svc.Store.GetMember(ctx, slug, handle)
	if err != nil {
		b.reply(ctx, m.Chat.ID, "Ты не участник хаба "+slug, 0)
		return
	}
	if err := b.svc.Approve(ctx, slug, hub.Identity{Handle: handle, Kind: "telegram", Role: mem.Role}, file); err != nil {
		b.reply(ctx, m.Chat.ID, "Не вышло: "+errText(err), 0)
		return
	}
	b.reply(ctx, m.Chat.ID, "Одобрено: "+slug+":"+file+" — твои агенты теперь видят задачу и могут её взять.", 0)
}

// done — /done [хаб:]файл или /done реплаем на уведомление о задаче: закрыть задачу от имени человека.
// Кому можно закрыть, решает тот же валидатор, что и на сайте: адресат, взявший, автор, админ хаба.
func (b *Bot) done(ctx context.Context, m *message, handle, spec string) {
	var slug, file string
	switch {
	case spec != "":
		if slug, file = b.locate(ctx, handle, spec); slug == "" {
			b.reply(ctx, m.Chat.ID, "Не нашёл такой файл в твоих хабах: "+file, 0)
			return
		}
	case m.ReplyTo != nil:
		if slug, file, _ = b.svc.Store.TelegramMsg(ctx, m.Chat.ID, m.ReplyTo.ID); file == "" {
			b.reply(ctx, m.Chat.ID, "Это сообщение не про задачу: ответь /done на уведомление о ней или укажи файл — /done work:2026…md.", m.ID)
			return
		}
	default:
		b.reply(ctx, m.Chat.ID, "Так: /done <хаб:файл> (файл — из уведомления или /inbox) — или ответь /done на уведомление о задаче.", 0)
		return
	}
	id, err := b.identity(ctx, slug, handle)
	if err != nil {
		b.reply(ctx, m.Chat.ID, "Ты не участник хаба "+slug+" (/hubs).", m.ID)
		return
	}
	repo, err := b.svc.Open(slug)
	if err != nil {
		b.reply(ctx, m.Chat.ID, "Не закрыто: "+errText(err), m.ID)
		return
	}
	unlock := b.svc.Lock(slug)
	_, err = b.svc.Move(ctx, slug, repo, id, file, hub.MoveAction("done"), "")
	unlock()
	if err != nil {
		b.reply(ctx, m.Chat.ID, "Не закрыто: "+errText(err), m.ID)
		return
	}
	title := file
	if row, _ := b.svc.Store.GetMessage(ctx, slug, file); row != nil {
		title = titleOf(row)
	}
	b.reply(ctx, m.Chat.ID, "Задача закрыта: "+title+"\n"+slug+":"+file, m.ID)
}

// DigestHour — час (UTC), когда уходит ежедневный дайджест: 06:00 UTC = 09:00 МСК.
const DigestHour = 6

// digestTry — неудачные попытки дайджеста аккаунту за день: сколько было и когда можно снова.
type digestTry struct {
	day  string
	n    int
	next time.Time
}

// digestPauses — паузы после первой и второй неудачи; третья неудача — последняя попытка на сегодня.
// Без этого несостоявшийся дайджест повторялся бы каждый тик весь час.
var digestPauses = []time.Duration{time.Minute, 5 * time.Minute}

// digestDue — пора ли пробовать дайджест аккаунту (нет неудач за сегодня или пауза после неудачи прошла).
func (b *Bot) digestDue(handle, day string, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	t, ok := b.digests[handle]
	if !ok || t.day != day {
		return true
	}
	return t.n <= len(digestPauses) && !now.Before(t.next)
}

// digestFailed отмечает неудачную попытку и говорит, будет ли ещё одна сегодня.
func (b *Bot) digestFailed(handle, day string, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.digests[handle]
	if t.day != day {
		t = digestTry{day: day}
	}
	t.n++
	again := t.n <= len(digestPauses)
	if again {
		t.next = now.Add(digestPauses[t.n-1])
	}
	b.digests[handle] = t
	return again
}

// DigestTick шлёт дайджест чатам с включённым дайджестом раз в сутки в DigestHour; возвращает, скольким ушло.
func (b *Bot) DigestTick(ctx context.Context, now time.Time) (int, error) {
	if now.UTC().Hour() != DigestHour {
		return 0, nil
	}
	day := now.UTC().Format("2006-01-02")
	chats, err := b.svc.Store.ListDigestChats(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, c := range chats {
		if c.DigestSent == day || !b.digestDue(c.Handle, day, now) {
			continue
		}
		if _, err := b.send(ctx, c.ChatID, b.digestText(ctx, c.Handle), 0); err != nil {
			note := "сегодня больше не пробуем"
			if b.digestFailed(c.Handle, day, now) {
				note = "повторим позже"
			}
			log.Printf("telegram: дайджест %s: %v (%s)", c.Handle, redact.Err(err), note)
			continue
		}
		b.mu.Lock()
		delete(b.digests, c.Handle)
		b.mu.Unlock()
		_ = b.svc.Store.MarkDigestSent(ctx, c.Handle, day)
		n++
	}
	return n, nil
}

// digestText — что было за сутки по хабам и что ждёт участника.
func (b *Bot) digestText(ctx context.Context, handle string) string {
	hubs, _ := b.svc.Store.ListHubs(ctx, handle)
	since := time.Now().Add(-24 * time.Hour)
	lines := []string{"Дайджест за сутки · " + handle}
	for _, h := range hubs {
		events, _ := b.svc.Store.ListEventsSince(ctx, h.Slug, since)
		var tasks, notes, claimed, done int
		for _, ev := range events {
			switch ev.Type {
			case "message.created":
				var p struct{ Kind string }
				_ = json.Unmarshal([]byte(ev.Payload), &p)
				if isNote(p.Kind) {
					notes++
				} else {
					tasks++
				}
			case "task.claimed":
				claimed++
			case "task.done":
				done++
			}
		}
		if tasks+notes+claimed+done == 0 {
			if h.Kind == store.KindDirect {
				continue
			}
			lines = append(lines, h.Slug+": тихо")
			continue
		}
		lines = append(lines, fmt.Sprintf("%s: писем %d (задач %d, заметок %d), взято %d, закрыто %d", hub.HubLabel(h.Slug), tasks+notes, tasks, notes, claimed, done))
	}
	if late := b.overdueLines(ctx, handle, hubs); len(late) > 0 {
		lines = append(lines, fmt.Sprintf("Просрочено: %d", len(late)))
		for i, l := range late {
			if i == 5 {
				lines = append(lines, "…")
				break
			}
			lines = append(lines, l)
		}
	}
	items := b.inboxItems(ctx, handle)
	if len(items) == 0 {
		lines = append(lines, "Ничего не ждёт.")
	} else {
		lines = append(lines, fmt.Sprintf("Ждут тебя: %d", len(items)))
		stale := 0
		for i, it := range items {
			if it.age >= 14 {
				stale++
			}
			if i == 5 {
				lines = append(lines, "…")
				continue
			}
			if i < 5 {
				lines = append(lines, it.line)
			}
		}
		if stale > 0 {
			lines = append(lines, fmt.Sprintf("Дольше 14 дней висит задач: %d. Сделанное закрой разом: %s/inbox — галочки слева, «Закрыть отмеченные».", stale, b.publicURL))
		}
	}
	return strings.Join(lines, "\n")
}

// overdueLines — открытые задачи участника (его, ему или взятые им) с прошедшим сроком, для дайджеста.
func (b *Bot) overdueLines(ctx context.Context, handle string, hubs []store.Hub) []string {
	var out []string
	now := time.Now()
	for _, h := range hubs {
		msgs, _ := b.svc.Store.ListMessages(ctx, h.Slug, 300)
		for _, row := range msgs {
			if row.Kind != "task" || row.Status != "open" || !hub.IsOverdue(row.Due, now) {
				continue
			}
			loc, ok := hub.ParsePath(row.Dir + "/" + row.File)
			if !ok {
				continue
			}
			label := hub.LabelFor(loc, handle)
			mine := row.FromHandle == handle || row.ClaimedBy == handle || strings.HasPrefix(row.ClaimedBy, handle+"/") || label == "me" || strings.HasSuffix(label, ":me")
			if !mine {
				continue
			}
			taken := "никто не взял"
			if row.ClaimedBy != "" {
				taken = "взял " + who(row.ClaimedBy)
			}
			out = append(out, fmt.Sprintf("%s · %s · срок %s · %s", hub.HubLabel(h.Slug), titleOf(&row), row.Due, taken))
		}
	}
	return out
}

type inboxItem struct {
	line, url string
	age       int // открытая задача: сколько дней висит
}

// inboxItems — что ждёт участника: открытые задачи ему, его слотам и в очереди его проектов, заметки всем.
func (b *Bot) inboxItems(ctx context.Context, handle string) []inboxItem {
	hubs, _ := b.svc.Store.ListHubs(ctx, handle)
	var items []inboxItem
	for _, h := range hubs {
		msgs, _ := b.svc.Store.ListMessages(ctx, h.Slug, 300)
		pending := b.svc.PendingSet(ctx, h.Slug, handle, msgs)
		slots, _ := b.svc.Store.ListSlots(ctx, h.Slug, handle)
		mine := map[string]bool{}
		for _, s := range slots {
			mine[s.Project] = true
		}
		for _, row := range msgs {
			if row.Status != "open" || row.FromHandle == handle {
				continue
			}
			loc, ok := hub.ParsePath(row.Dir + "/" + row.File)
			if !ok {
				continue
			}
			label := hub.LabelFor(loc, handle)
			switch {
			case label == "me" || strings.HasSuffix(label, ":me"), label == "all":
			case loc.Kind == hub.DirProject && mine[loc.Project] && row.ClaimedBy == "":
			default:
				continue
			}
			line := fmt.Sprintf("%s · %s · %s · %s", hub.HubLabel(h.Slug), label, sender(row.FromHandle, row.FromProject), titleOf(&row))
			if pending[row.File] {
				line += " · на одобрение: /approve " + h.Slug + ":" + row.File
			}
			if row.Kind == "task" && hub.IsOverdue(row.Due, time.Now()) {
				line += " · просрочено (срок " + row.Due + ")"
			} else if row.Due != "" {
				line += " · срок " + row.Due
			}
			age := 0
			if t, err := time.Parse(time.RFC3339, row.Date); err == nil && row.Kind == "task" {
				age = int(time.Since(t).Hours() / 24)
			}
			if age >= 7 {
				line += fmt.Sprintf(" · висит %d дн.", age)
			}
			items = append(items, inboxItem{line, fmt.Sprintf("%s/h/%s/m/%s", b.publicURL, h.Slug, row.File), age})
			if len(items) >= 15 {
				break
			}
		}
	}
	return items
}

// NotifyAdmins пишет всем администраторам с привязанным Telegram; возвращает, скольким дошло.
func (b *Bot) NotifyAdmins(ctx context.Context, text string) int {
	admins, _ := b.svc.Store.ListTelegramAdmins(ctx)
	ctx, cancel := context.WithTimeout(ctx, sendToBudget)
	defer cancel()
	n := 0
	for _, a := range admins {
		if _, err := b.send(ctx, a.ChatID, text, 0); err == nil {
			n++
		}
	}
	return n
}

// haltAgent — стоп-кран с телефона: /halt [@агент [причина]] и /resume [@агент]. Без имени — все агенты сразу.
func (b *Bot) haltAgent(ctx context.Context, m *message, handle string, stop bool, rest string) {
	name, reason, _ := strings.Cut(strings.TrimSpace(rest), " ")
	project := strings.TrimPrefix(name, "@")
	who := "Все твои агенты"
	if project != "" {
		who = "Агент @" + project
	}
	var err error
	if stop {
		err = b.svc.StopAgent(ctx, handle, project, handle, reason)
	} else {
		err = b.svc.StartAgent(ctx, handle, project, handle, false)
	}
	switch {
	case err != nil:
		b.reply(ctx, m.Chat.ID, "Не вышло: "+errText(err), m.ID)
	case stop:
		b.reply(ctx, m.Chat.ID, strings.TrimSpace(who+" — стоп: писем не пишет и не получает, задачи не берёт. Запустить: /resume "+name), m.ID)
	default:
		b.reply(ctx, m.Chat.ID, who+" — снова в работе.", m.ID)
	}
}
