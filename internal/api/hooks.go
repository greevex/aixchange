package api

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/ratelimit"
)

// hookAuthFails — неудачные вызовы вебхуков по адресу: неизвестный id или неверный секрет. Считаются до
// авторизации и по IP, а не по id: чужой с неверным секретом не исчерпает лимит настоящего сервиса. Пока лимит
// исчерпан, не проверяется и верный секрет — перебор не идёт сквозь отказы.
var hookAuthFails = ratelimit.New(0.2, 20)

// hookDeliveryKey — ключ повтора доставки GitHub (X-GitHub-Delivery) в таблице идемпотентности.
func hookDeliveryKey(hookID, delivery string) string {
	return "hook-delivery:" + hookID + ":" + delivery
}

// hook — входящий вебхук: без токена, по секрету (заголовок X-Hook-Secret, ?secret= или подпись GitHub
// X-Hub-Signature-256). Payload превращается в письмо от участника-бота по адресу вебхука. Отправитель —
// только бот: вебхук, заведённый когда-то от имени человека, писем не пишет. В режиме подписи GitHub
// параметры ?to=, ?kind=, ?title= не действуют (подпись их не покрывает), а повтор доставки с тем же
// X-GitHub-Delivery второго письма не пишет.
func (h *Handler) hook(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ip := ratelimit.ClientIP(r)
	if hookAuthFails.Blocked(ip) {
		fail(w, r, http.StatusTooManyRequests, "слишком много неудачных вызовов вебхуков с этого адреса, подожди пару минут", "")
		return
	}
	hk, err := h.svc.Store.GetHook(r.Context(), id)
	if err != nil {
		failErr(w, r, err)
		return
	}
	if hk == nil {
		hookAuthFails.Allow(ip)
		fail(w, r, http.StatusNotFound, "вебхука нет", "")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		fail(w, r, 400, "не прочитано тело", "")
		return
	}
	if !hookAuthorized(r, hk.Secret, raw) {
		hookAuthFails.Allow(ip)
		fail(w, r, http.StatusUnauthorized, "секрет вебхука не совпал", "X-Hook-Secret: … или X-Hub-Signature-256")
		return
	}
	if !h.hookRate.Allow("hook:" + id) {
		fail(w, r, http.StatusTooManyRequests, "слишком часто, подожди", "")
		return
	}
	ctx := r.Context()
	mem, err := h.svc.Store.GetMember(ctx, hk.Hub, hk.Bot)
	if err != nil {
		fail(w, r, http.StatusGone, "участник-бот "+hk.Bot+" больше не в хабе "+hk.Hub, "")
		return
	}
	if acc, err := h.svc.Store.GetAccount(ctx, hk.Bot); err != nil || acc.BotOwner == "" {
		msg := "отправитель вебхука " + hk.Bot + " — не бот: от имени человека вебхук не пишет"
		_ = h.svc.Store.HookFailed(ctx, id, msg)
		fail(w, r, http.StatusConflict, msg, "админ хаба заведёт новый вебхук с ботом-отправителем: «Настройки» хаба → «Вебхуки»")
		return
	}
	if h.svc.Store.AccountDisabled(ctx, hk.Bot) {
		msg := "бот " + hk.Bot + " отключён (или отключён его владелец)"
		_ = h.svc.Store.HookFailed(ctx, id, msg)
		fail(w, r, http.StatusGone, msg, "администратор сервиса передаст бота другому человеку: /admin")
		return
	}
	signed := r.Header.Get("X-Hub-Signature-256") != ""
	q := r.URL.Query()
	to, kind := hk.To, hk.Kind
	if !signed {
		to, kind = firstNonEmpty(q.Get("to"), hk.To), firstNonEmpty(q.Get("kind"), hk.Kind)
	}
	title, body := hookLetter(r.Header.Get("X-GitHub-Event"), r.Header.Get("Content-Type"), raw, hk.Name)
	if t := strings.TrimSpace(q.Get("title")); t != "" && !signed {
		title = t
	}
	delivery := strings.TrimSpace(r.Header.Get("X-GitHub-Delivery"))
	if len(delivery) > 100 {
		delivery = ""
	}
	repo, err := h.svc.Open(hk.Hub)
	if err != nil {
		failErr(w, r, err)
		return
	}
	idn := hub.Identity{Handle: hk.Bot, Kind: "bot", Role: mem.Role}
	var rb [2]byte
	_, _ = rand.Read(rb[:])
	slug := "hook-" + time.Now().UTC().Format("150405") + "-" + hex.EncodeToString(rb[:]) // два письма в одну секунду не совпадут
	unlock := h.svc.Lock(hk.Hub)
	if delivery != "" { // GitHub повторяет доставку при таймауте: письмо уже есть — отвечаем им же
		if prev, _ := h.svc.Store.GetIdem(ctx, hk.Bot, hookDeliveryKey(id, delivery)); prev != nil {
			unlock()
			if wantText(r) {
				text(w, 200, "повтор доставки — письмо уже есть: "+prev.Hub+":"+prev.Path)
				return
			}
			jsonOK(w, 200, map[string]any{"hub": prev.Hub, "path": prev.Path, "file": prev.File, "duplicate": true})
			return
		}
	}
	res, err := h.svc.Send(ctx, hk.Hub, repo, idn, hub.SendRequest{To: to, Kind: kind, Slug: slug, Title: title, Body: body})
	if err == nil && delivery != "" {
		_ = h.svc.Store.PutIdem(ctx, hk.Bot, hookDeliveryKey(id, delivery), hk.Hub, res.Path, res.File)
	}
	unlock()
	if err != nil {
		_ = h.svc.Store.HookFailed(ctx, id, err.Error())
		failErr(w, r, err)
		return
	}
	_ = h.svc.Store.TouchHook(ctx, id)
	if wantText(r) {
		text(w, 201, "принято: "+hk.Hub+":"+res.Path)
		return
	}
	jsonOK(w, 201, map[string]any{"hub": hk.Hub, "path": res.Path, "file": res.File})
}

func hookAuthorized(r *http.Request, secret string, body []byte) bool {
	if sig := r.Header.Get("X-Hub-Signature-256"); sig != "" { // GitHub
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(body)
		want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		return hmac.Equal([]byte(sig), []byte(want))
	}
	got := r.Header.Get("X-Hook-Secret")
	if got == "" {
		got = r.URL.Query().Get("secret")
	}
	return got != "" && hmac.Equal([]byte(got), []byte(secret))
}

// hookLetter превращает payload в заголовок и текст: GitHub и Jira узнаются по полям, остальное —
// title/text из JSON или простой текст; в конце — выдержка JSON для агента.
func hookLetter(ghEvent, ctype string, raw []byte, name string) (title, body string) {
	var v map[string]any
	isJSON := json.Unmarshal(raw, &v) == nil && v != nil
	if !isJSON {
		text := strings.TrimSpace(string(raw))
		title, rest, _ := strings.Cut(text, "\n")
		if len([]rune(title)) > 120 {
			rest = title + "\n" + rest
			title = string([]rune(title)[:117]) + "…"
		}
		if title == "" {
			title = name + " " + time.Now().UTC().Format("2006-01-02 15:04")
		}
		return title, strings.TrimSpace(rest)
	}
	get := func(path ...string) string {
		var cur any = v
		for _, p := range path {
			m, ok := cur.(map[string]any)
			if !ok {
				return ""
			}
			cur = m[p]
		}
		switch x := cur.(type) {
		case string:
			return x
		case float64:
			return fmt.Sprintf("%v", x)
		case bool:
			return fmt.Sprintf("%v", x)
		}
		return ""
	}
	var lines []string
	add := func(s string) {
		if s != "" {
			lines = append(lines, s)
		}
	}
	switch {
	case get("issue", "key") != "" && get("issue", "fields", "summary") != "": // Jira
		key := get("issue", "key")
		title = key + " " + get("issue", "fields", "summary")
		add(strings.TrimPrefix(get("webhookEvent"), "jira:"))
		add("статус: " + get("issue", "fields", "status", "name"))
		if a := get("issue", "fields", "assignee", "displayName"); a != "" {
			add("исполнитель: " + a)
		}
		if u := get("user", "displayName"); u != "" {
			add("кто: " + u)
		}
		if self := get("issue", "self"); self != "" {
			if i := strings.Index(self, "/rest/"); i > 0 {
				add(self[:i] + "/browse/" + key)
			}
		}
	case get("repository", "full_name") != "": // GitHub
		repo := get("repository", "full_name")
		action := get("action")
		who := get("sender", "login")
		switch {
		case get("pull_request", "title") != "":
			title = "PR: " + get("pull_request", "title")
			add(repo + " · pull request " + action + " · " + who)
			add(get("pull_request", "html_url"))
		case get("issue", "title") != "":
			title = "Issue: " + get("issue", "title")
			if get("comment", "body") != "" {
				title = "Комментарий: " + get("issue", "title")
				add(get("comment", "body"))
			}
			add(repo + " · issue " + action + " · " + who)
			add(get("issue", "html_url"))
		case get("head_commit", "message") != "":
			msg := get("head_commit", "message")
			title, _, _ = strings.Cut(msg, "\n")
			add(repo + " · push " + strings.TrimPrefix(get("ref"), "refs/heads/") + " · " + get("pusher", "name"))
			add(get("compare"))
		case get("release", "tag_name") != "":
			title = "Release " + get("release", "tag_name")
			add(repo + " · release " + action + " · " + who)
			add(get("release", "html_url"))
		default:
			title = repo + " · " + firstNonEmpty(ghEvent, "событие") + " " + action
			add(get("repository", "html_url"))
		}
	default:
		title = firstNonEmpty(get("title"), get("subject"), get("summary"), get("event"))
		add(firstNonEmpty(get("text"), get("message"), get("body"), get("description")))
		add(get("url"))
		if title == "" {
			title = name + " " + time.Now().UTC().Format("2006-01-02 15:04")
		}
	}
	if len([]rune(title)) > 120 {
		title = string([]rune(title)[:117]) + "…"
	}
	var out bytes.Buffer
	out.WriteString(strings.Join(lines, "\n"))
	if pretty, err := json.MarshalIndent(v, "", "  "); err == nil {
		s := string(pretty)
		if len(s) > 1500 { // по границе руны: обрезок посреди буквы — невалидный UTF-8, и письмо не прошло бы
			cut := 1500
			for cut > 0 && !utf8.RuneStart(s[cut]) {
				cut--
			}
			s = s[:cut] + "\n…"
		}
		if out.Len() > 0 {
			out.WriteString("\n\n")
		}
		out.WriteString("```json\n" + s + "\n```")
	}
	return title, out.String()
}
