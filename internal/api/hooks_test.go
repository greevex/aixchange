package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/store"
)

// hookEnv — сервис с человеком alice и ботом ci-bot в её личном хабе.
type hookEnv struct {
	t   *testing.T
	st  *store.Store
	mux *http.ServeMux
}

func newHookEnv(t *testing.T) *hookEnv {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	svc := hub.NewService(st, dir, "http://x.test")
	if err := svc.Register(ctx, "alice", "Alice", ""); err != nil {
		t.Fatal(err)
	}
	if err := svc.CreateBot(ctx, "me-alice", "ci-bot", "CI", "alice"); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	New(svc).Register(mux)
	return &hookEnv{t: t, st: st, mux: mux}
}

func (e *hookEnv) hook(bot string) *store.Hook {
	e.t.Helper()
	hk, err := e.st.CreateHook(context.Background(), "me-alice", bot, "all", "note", "test", "alice")
	if err != nil {
		e.t.Fatal(err)
	}
	return hk
}

// call — вызов вебхука с адреса ip; hdr — пары «заголовок, значение».
func (e *hookEnv) call(path, ip, body string, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	r.RemoteAddr = ip + ":5000"
	r.Header.Set("Accept", "text/plain")
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, r)
	return w
}

func (e *hookEnv) letters() []store.MessageRow {
	rows, err := e.st.ListMessages(context.Background(), "me-alice", 100)
	if err != nil {
		e.t.Fatal(err)
	}
	return rows
}

func ghSign(secret, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// Вебхук, заведённый от имени человека, письма не пишет: 409 с понятным текстом и отметкой отказа.
func TestHookHumanSenderRefused(t *testing.T) {
	e := newHookEnv(t)
	hk := e.hook("alice")
	w := e.call("/v1/hooks/"+hk.ID, "203.0.113.10", "Деплой прошёл", "X-Hook-Secret", hk.Secret)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "не бот") {
		t.Fatalf("вебхук от человека: %d %s", w.Code, w.Body.String())
	}
	if n := len(e.letters()); n != 0 {
		t.Fatalf("писем быть не должно: %d", n)
	}
	if got, _ := e.st.GetHook(context.Background(), hk.ID); got == nil || !strings.Contains(got.LastError, "не бот") {
		t.Fatalf("отказ должен быть виден в настройках: %+v", got)
	}
	// от бота — письмо
	bot := e.hook("ci-bot")
	if w := e.call("/v1/hooks/"+bot.ID, "203.0.113.10", "Деплой прошёл", "X-Hook-Secret", bot.Secret); w.Code != http.StatusCreated {
		t.Fatalf("вебхук от бота: %d %s", w.Code, w.Body.String())
	}
	if rows := e.letters(); len(rows) != 1 || rows[0].FromHandle != "ci-bot" {
		t.Fatalf("письмо от бота: %+v", rows)
	}
}

// Подпись GitHub не покрывает адрес вызова: ?to=, ?kind=, ?title= тогда не действуют; повтор доставки
// с тем же X-GitHub-Delivery второго письма не пишет.
func TestHookGitHubSignedAndRedelivery(t *testing.T) {
	e := newHookEnv(t)
	hk := e.hook("ci-bot")
	body := `{"title":"Алерт","text":"CPU 95%"}`
	path := "/v1/hooks/" + hk.ID + "?to=alice&kind=task&title=" + "подмена"
	w := e.call(path, "203.0.113.11", body, "X-Hub-Signature-256", ghSign(hk.Secret, body), "X-GitHub-Delivery", "d-1", "Content-Type", "application/json")
	if w.Code != http.StatusCreated {
		t.Fatalf("подписанный вызов: %d %s", w.Code, w.Body.String())
	}
	rows := e.letters()
	if len(rows) != 1 || rows[0].Kind != "note" || rows[0].Title != "Алерт" || rows[0].ToLabel != "all" {
		t.Fatalf("параметры адреса должны игнорироваться: %+v", rows)
	}
	w = e.call(path, "203.0.113.11", body, "X-Hub-Signature-256", ghSign(hk.Secret, body), "X-GitHub-Delivery", "d-1", "Content-Type", "application/json")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "повтор доставки") || len(e.letters()) != 1 {
		t.Fatalf("повтор доставки: %d %s, писем %d", w.Code, w.Body.String(), len(e.letters()))
	}
	if w := e.call(path, "203.0.113.11", body, "X-Hub-Signature-256", ghSign(hk.Secret, body), "X-GitHub-Delivery", "d-2", "Content-Type", "application/json"); w.Code != http.StatusCreated || len(e.letters()) != 2 {
		t.Fatalf("новая доставка: %d, писем %d", w.Code, len(e.letters()))
	}
	// по секрету в заголовке параметры по-прежнему работают
	if w := e.call("/v1/hooks/"+hk.ID+"?kind=task&title=Задача", "203.0.113.11", "текст", "X-Hook-Secret", hk.Secret); w.Code != http.StatusCreated {
		t.Fatalf("вызов с секретом: %d %s", w.Code, w.Body.String())
	}
	found := false
	for _, m := range e.letters() {
		found = found || (m.Kind == "task" && m.Title == "Задача")
	}
	if !found {
		t.Fatal("с секретом в заголовке ?kind= и ?title= должны действовать")
	}
}

// Неверный секрет с чужого адреса не исчерпывает лимит вебхука: настоящий сервис продолжает писать.
// Сам перебирающий после исчерпания лимита получает 429 и с верным секретом.
func TestHookAuthFailuresLimitedByIP(t *testing.T) {
	e := newHookEnv(t)
	hk := e.hook("ci-bot")
	last := 0
	for i := 0; i < 30; i++ {
		last = e.call("/v1/hooks/"+hk.ID, "198.18.0.66", "x", "X-Hook-Secret", "wrong").Code
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("перебор секрета должен упереться в лимит: %d", last)
	}
	if w := e.call("/v1/hooks/"+hk.ID, "198.18.0.66", "x", "X-Hook-Secret", hk.Secret); w.Code != http.StatusTooManyRequests {
		t.Fatalf("пока лимит исчерпан, и верный секрет не проверяется: %d", w.Code)
	}
	if w := e.call("/v1/hooks/"+hk.ID, "198.18.0.77", "Сборка зелёная", "X-Hook-Secret", hk.Secret); w.Code != http.StatusCreated {
		t.Fatalf("настоящий сервис с другого адреса: %d %s", w.Code, w.Body.String())
	}
}

// Выдержка JSON обрезается по границе руны: письмо остаётся валидным UTF-8.
func TestHookLetterExcerptUTF8(t *testing.T) {
	raw := []byte(`{"title":"Длинное","text":"` + strings.Repeat("я", 2000) + `"}`)
	for pad := 0; pad < 4; pad++ { // сдвиг, чтобы граница 1500 байт попадала и внутрь буквы
		_, body := hookLetter("", "application/json", append([]byte(`{"p":"`+strings.Repeat("x", pad)+`",`), raw[1:]...), "x")
		if !utf8.ValidString(body) {
			t.Fatalf("сдвиг %d: выдержка — невалидный UTF-8", pad)
		}
		if !strings.Contains(body, "\n…\n```") {
			t.Fatalf("сдвиг %d: выдержка должна быть обрезана", pad)
		}
	}
}

func TestHookLetterGitHub(t *testing.T) {
	raw := []byte(`{"action":"opened","issue":{"title":"Падает /v2/search","html_url":"https://github.com/team/api/issues/7"},"repository":{"full_name":"team/api"},"sender":{"login":"octocat"}}`)
	title, body := hookLetter("issues", "application/json", raw, "GitHub")
	if title != "Issue: Падает /v2/search" {
		t.Fatalf("title = %q", title)
	}
	for _, want := range []string{"team/api · issue opened · octocat", "https://github.com/team/api/issues/7", "```json"} {
		if !strings.Contains(body, want) {
			t.Errorf("body без %q:\n%s", want, body)
		}
	}
	raw = []byte(`{"ref":"refs/heads/main","compare":"https://github.com/team/api/compare/a...b","head_commit":{"message":"fix: индексы\n\nподробности"},"pusher":{"name":"alice"},"repository":{"full_name":"team/api"}}`)
	title, body = hookLetter("push", "application/json", raw, "GitHub")
	if title != "fix: индексы" || !strings.Contains(body, "team/api · push main · alice") {
		t.Errorf("push: %q / %s", title, body)
	}
}

func TestHookLetterJiraAndGeneric(t *testing.T) {
	raw := []byte(`{"webhookEvent":"jira:issue_updated","issue":{"key":"API-12","self":"https://jira.example.com/rest/api/2/issue/10012","fields":{"summary":"Индексы","status":{"name":"In Progress"},"assignee":{"displayName":"Борис"}}},"user":{"displayName":"Alice"}}`)
	title, body := hookLetter("", "application/json", raw, "Jira")
	if title != "API-12 Индексы" {
		t.Fatalf("title = %q", title)
	}
	for _, want := range []string{"issue_updated", "статус: In Progress", "исполнитель: Борис", "кто: Alice", "https://jira.example.com/browse/API-12"} {
		if !strings.Contains(body, want) {
			t.Errorf("body без %q:\n%s", want, body)
		}
	}
	title, body = hookLetter("", "application/json", []byte(`{"title":"Алерт","text":"CPU 95%","url":"https://grafana/x"}`), "Grafana")
	if title != "Алерт" || !strings.HasPrefix(body, "CPU 95%\nhttps://grafana/x") {
		t.Errorf("generic: %q / %s", title, body)
	}
	title, body = hookLetter("", "text/plain", []byte("Деплой прошёл\nprod 12:40"), "cron")
	if title != "Деплой прошёл" || body != "prod 12:40" {
		t.Errorf("text: %q / %q", title, body)
	}
	title, _ = hookLetter("", "", []byte(""), "cron")
	if !strings.HasPrefix(title, "cron ") {
		t.Errorf("пустое тело: %q", title)
	}
	long := strings.Repeat("я", 200)
	title, body = hookLetter("", "", []byte(long), "x")
	if len([]rune(title)) != 118 || !strings.HasPrefix(body, long) {
		t.Errorf("длинный заголовок: %d рун, body %q", len([]rune(title)), body[:20])
	}
}

func TestHookAuthorized(t *testing.T) {
	body := []byte(`{"a":1}`)
	r := httptest.NewRequest("POST", "/v1/hooks/h_1", nil)
	if hookAuthorized(r, "s3cret", body) {
		t.Error("без секрета пропустило")
	}
	r.Header.Set("X-Hook-Secret", "s3cret")
	if !hookAuthorized(r, "s3cret", body) {
		t.Error("заголовок не сработал")
	}
	r = httptest.NewRequest("POST", "/v1/hooks/h_1?secret=s3cret", nil)
	if !hookAuthorized(r, "s3cret", body) {
		t.Error("параметр не сработал")
	}
	r = httptest.NewRequest("POST", "/v1/hooks/h_1?secret=s3cret", nil)
	r.Header.Set("X-Hub-Signature-256", "sha256=deadbeef")
	if hookAuthorized(r, "s3cret", body) {
		t.Error("плохая подпись с верным параметром пропущена — подпись должна быть главнее")
	}
	mac := hmac.New(sha256.New, []byte("s3cret"))
	mac.Write(body)
	r.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	if !hookAuthorized(r, "s3cret", body) {
		t.Error("верная подпись отклонена")
	}
}
