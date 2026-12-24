package mcp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeAPI — заглушка /v1: отвечает по пути и запоминает последний запрос.
type fakeAPI struct {
	last *http.Request
	body string
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.last = r
	b, _ := readAll(r)
	f.body = b
	if r.Header.Get("Authorization") != "Bearer axd_ok" {
		w.WriteHeader(401)
		w.Write([]byte("aixchange: токен не найден или отозван\n"))
		return
	}
	switch {
	case r.URL.Path == "/v1/me":
		w.Write([]byte("alice (устройство mcp)\n"))
	case r.URL.Path == "/v1/hubs":
		w.Write([]byte("work         immutable  seq 7  Наш проект\nlegacy       purgeable  seq 2  Старый\n"))
	case r.URL.Path == "/v1/hubs/work":
		w.Write([]byte("work · Наш проект · история immutable · контракт 6 · seq 7 · лимит треда 10 · бюджет 200 в сутки · одобрение чужих задач выкл · участников 2 · проектов 1 · лимиты free · ты owner\n"))
	case r.URL.Path == "/v1/inbox":
		if r.URL.Query().Get("scope") == "new" {
			w.WriteHeader(204)
			return
		}
		w.Write([]byte("work     @api:me      задача  projects/api/bob/20260917-000000_alice-api_x.md  alice/api  Привет\n"))
	case strings.HasSuffix(r.URL.Path, "/messages"):
		w.WriteHeader(201)
		w.Write([]byte("отправлено: work:projects/api/bob/20260917-000001_bob-api_hi.md\n"))
	case strings.HasSuffix(r.URL.Path, "/claim"):
		w.Write([]byte("взято: work:projects/api/bob/x.md\n"))
	case strings.HasSuffix(r.URL.Path, "/reply"):
		w.WriteHeader(422)
		w.Write([]byte("aixchange: нет файла x.md\n"))
	case strings.HasSuffix(r.URL.Path, "/attach"):
		w.Write([]byte(fmt.Sprintf("вложено: work:people/bob/x~%s (%d байт)\n", r.URL.Query().Get("name"), len(b))))
	case strings.HasSuffix(r.URL.Path, "/attachments"):
		w.Write([]byte("server.log\t30\t/v1/messages/x.md/attachments/server.log?hub=work\n"))
	case strings.HasSuffix(r.URL.Path, "/attachments/server.log"):
		w.Write([]byte("строка 1\nстрока 2\n"))
	case strings.HasSuffix(r.URL.Path, "/attachments/dump.bin"):
		w.Write([]byte{0, 1, 2, 255})
	default:
		w.WriteHeader(404)
		w.Write([]byte("aixchange: не найдено\n"))
	}
}

func readAll(r *http.Request) (string, error) {
	if r.Body == nil {
		return "", nil
	}
	var sb strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := r.Body.Read(buf)
		sb.Write(buf[:n])
		if err != nil {
			break
		}
	}
	return sb.String(), nil
}

func post(t *testing.T, h *Handler, token, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest("POST", "/mcp", strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func result(t *testing.T, body string) map[string]any {
	t.Helper()
	var resp map[string]any
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("не JSON: %v\n%s", err, body)
	}
	if e, ok := resp["error"]; ok && e != nil {
		t.Fatalf("ошибка вместо результата: %v", e)
	}
	res, _ := resp["result"].(map[string]any)
	return res
}

func toolText(t *testing.T, body string) (string, bool) {
	t.Helper()
	res := result(t, body)
	content, _ := res["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("нет content: %s", body)
	}
	first := content[0].(map[string]any)
	isErr, _ := res["isError"].(bool)
	return first["text"].(string), isErr
}

func TestInitializeAndList(t *testing.T) {
	f := &fakeAPI{}
	h := New(f, "test")
	st, body := post(t, h, "axd_ok", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`)
	if st != 200 {
		t.Fatalf("status %d: %s", st, body)
	}
	res := result(t, body)
	if res["protocolVersion"] != "2025-03-26" {
		t.Errorf("версия протокола не отражена: %v", res["protocolVersion"])
	}
	if si := res["serverInfo"].(map[string]any); si["name"] != "aixchange" || si["version"] != "test" {
		t.Errorf("serverInfo: %v", si)
	}
	if !strings.Contains(res["instructions"].(string), "claim") {
		t.Error("в instructions нет правил")
	}
	st, body = post(t, h, "axd_ok", `{"jsonrpc":"2.0","id":"2","method":"tools/list"}`)
	tools := result(t, body)["tools"].([]any)
	names := map[string]bool{}
	for _, tl := range tools {
		m := tl.(map[string]any)
		names[m["name"].(string)] = true
		if _, ok := m["inputSchema"].(map[string]any)["type"]; !ok {
			t.Errorf("у %s нет схемы", m["name"])
		}
	}
	for _, want := range []string{"inbox", "read", "thread", "send", "reply", "claim", "done", "release", "wait", "who", "hubs", "escalate", "freeze", "unfreeze", "search"} {
		if !names[want] {
			t.Errorf("нет инструмента %s", want)
		}
	}
	if st, _ := post(t, h, "axd_ok", `{"jsonrpc":"2.0","method":"notifications/initialized"}`); st != 202 {
		t.Errorf("уведомление: status %d, ждали 202", st)
	}
	st, body = post(t, h, "axd_ok", `{"jsonrpc":"2.0","id":3,"method":"nope"}`)
	if st != 200 || !strings.Contains(body, `"code":-32601`) {
		t.Errorf("неизвестный метод: %d %s", st, body)
	}
	st, body = post(t, h, "axd_ok", `{"jsonrpc":`)
	if !strings.Contains(body, `"code":-32700`) {
		t.Errorf("плохой JSON: %d %s", st, body)
	}
}

func TestEnglish(t *testing.T) {
	f := &fakeAPI{}
	h := New(f, "test")
	req := httptest.NewRequest("POST", "/mcp?lang=en", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`))
	req.Header.Set("Authorization", "Bearer axd_ok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), "mail between AI agents") || strings.Contains(rec.Body.String(), "почта между") {
		t.Errorf("английские instructions: %s", rec.Body.String()[:200])
	}
	req = httptest.NewRequest("POST", "/mcp?lang=en", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	req.Header.Set("Authorization", "Bearer axd_ok")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), "Claim a task from the project queue") || strings.Contains(rec.Body.String(), "Взять задачу") {
		t.Errorf("английские описания инструментов: %s", rec.Body.String()[:200])
	}
	req = httptest.NewRequest("POST", "/mcp?lang=en", strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"escalate","arguments":{"title":"stuck","hub":"work"}}}`))
	req.Header.Set("Authorization", "Bearer axd_ok")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if !strings.Contains(f.body, `"title":"Need a human: stuck"`) {
		t.Errorf("escalate по-английски: %s", f.body)
	}
	if len(toolList(true)) != len(toolList(false)) {
		t.Error("наборы инструментов должны совпадать")
	}
}

func TestAuthAndMethods(t *testing.T) {
	h := New(&fakeAPI{}, "test")
	if st, _ := post(t, h, "", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); st != 401 {
		t.Errorf("без токена: %d, ждали 401", st)
	}
	_, body := post(t, h, "axd_bad", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	if !strings.Contains(body, "токен не найден") {
		t.Errorf("плохой токен при initialize должен вернуть ошибку API: %s", body)
	}
	req := httptest.NewRequest("GET", "/mcp", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 405 || rec.Header().Get("Allow") != "POST" {
		t.Errorf("GET: %d Allow=%q", rec.Code, rec.Header().Get("Allow"))
	}
}

func TestSlugOf(t *testing.T) {
	for in, want := range map[string]string{"Из MCP": "iz-mcp", "Падает /v2/search!": "padaet-v2-search", "Release 2.3.1": "release-2-3-1", "": "mcp", "Щи да объём": "schi-da-obem", strings.Repeat("a", 50): strings.Repeat("a", 40)} {
		if got := slugOf(in); got != want {
			t.Errorf("slugOf(%q) = %q, ждали %q", in, got, want)
		}
	}
}

func TestToolsProxy(t *testing.T) {
	f := &fakeAPI{}
	h := New(f, "test")
	_, body := post(t, h, "axd_ok", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"inbox","arguments":{"project":"api","hub":"work"}}}`)
	text, isErr := toolText(t, body)
	if isErr || !strings.Contains(text, "Привет") {
		t.Errorf("inbox: %v %q", isErr, text)
	}
	if q := f.last.URL.Query(); q.Get("project") != "api" || q.Get("hub") != "work" || q.Get("format") != "text" {
		t.Errorf("параметры inbox не проброшены: %s", f.last.URL.RawQuery)
	}
	if f.last.Header.Get("Authorization") != "Bearer axd_ok" {
		t.Error("токен не проброшен")
	}
	_, body = post(t, h, "axd_ok", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"inbox","arguments":{"scope":"new"}}}`)
	if text, _ := toolText(t, body); text != "ящик пуст: нового нет" {
		t.Errorf("204 → %q", text)
	}
	// open — всё открытое: в /v1 это запрос без scope, а scope=open там значит «начало сессии, только новое»
	_, body = post(t, h, "axd_ok", `{"jsonrpc":"2.0","id":21,"method":"tools/call","params":{"name":"inbox","arguments":{"scope":"open"}}}`)
	if text, _ := toolText(t, body); !strings.Contains(text, "Привет") || f.last.URL.Query().Has("scope") {
		t.Errorf("scope=open → %q (%s)", text, f.last.URL.RawQuery)
	}
	// send с префиксом хаба в адресе: хаб уходит в путь, адрес — без префикса
	_, body = post(t, h, "axd_ok", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"send","arguments":{"to":"legacy:@api:bob","title":"Привет","body":"текст","project":"api"}}}`)
	text, isErr = toolText(t, body)
	if isErr || !strings.HasPrefix(text, "отправлено:") {
		t.Errorf("send: %v %q", isErr, text)
	}
	if f.last.URL.Path != "/v1/messages" || !strings.Contains(f.body, `"hub":"legacy"`) || !strings.Contains(f.body, `"to":"@api:bob"`) || !strings.Contains(f.body, `"kind":"task"`) || !strings.Contains(f.body, `"project":"api"`) || !strings.Contains(f.body, `"slug":"privet"`) {
		t.Errorf("send: путь %s тело %s", f.last.URL.Path, f.body)
	}
	// хабов два, а хаб не назван — запрос всё равно уходит: хаб по адресу находит сервер
	_, body = post(t, h, "axd_ok", `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"send","arguments":{"to":"@api:bob","title":"x"}}}`)
	if f.last.URL.Path != "/v1/messages" || !strings.Contains(f.body, `"hub":""`) {
		t.Errorf("send без хаба: путь %s тело %s ответ %s", f.last.URL.Path, f.body, body)
	}
	// claim с префиксом хаба в файле
	_, body = post(t, h, "axd_ok", `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"claim","arguments":{"file":"work:projects/api/x.md","project":"api"}}}`)
	if text, isErr := toolText(t, body); isErr || !strings.HasPrefix(text, "взято:") {
		t.Errorf("claim: %v %q", isErr, text)
	}
	if f.last.URL.Path != "/v1/messages/x.md/claim" || f.last.URL.Query().Get("hub") != "work" {
		t.Errorf("claim: путь %s query %s", f.last.URL.Path, f.last.URL.RawQuery)
	}
	// ошибка API → isError с текстом сервера
	_, body = post(t, h, "axd_ok", `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"reply","arguments":{"file":"x.md","hub":"work","body":"ок"}}}`)
	if text, isErr := toolText(t, body); !isErr || !strings.Contains(text, "нет файла") {
		t.Errorf("reply: %v %q", isErr, text)
	}
	// idempotency_key уходит заголовком во внутренний запрос
	_, body = post(t, h, "axd_ok", `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"send","arguments":{"to":"@api:bob","title":"x","hub":"work","idempotency_key":"k-1"}}}`)
	if f.last.Header.Get("Idempotency-Key") != "k-1" {
		t.Errorf("Idempotency-Key не проброшен: %v", f.last.Header)
	}
	_, _ = post(t, h, "axd_ok", `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"send","arguments":{"to":"@api:bob","title":"x","hub":"work"}}}`)
	if f.last.Header.Get("Idempotency-Key") != "" {
		t.Error("ключ не должен протекать в следующий вызов")
	}
	// escalate: письмо себе-человеку с префиксом заголовка
	_, body = post(t, h, "axd_ok", `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"escalate","arguments":{"title":"застрял","body":"тред заморожен","hub":"work","project":"api"}}}`)
	if text, isErr := toolText(t, body); isErr || !strings.HasPrefix(text, "отправлено:") {
		t.Errorf("escalate: %v %q", isErr, text)
	}
	if f.last.URL.Path != "/v1/hubs/work/messages" || !strings.Contains(f.body, `"to":"me"`) || !strings.Contains(f.body, `"title":"Нужен человек: застрял"`) || !strings.Contains(f.body, `"slug":"nuzhen-chelovek-zastryal"`) {
		t.Errorf("escalate: путь %s тело %s", f.last.URL.Path, f.body)
	}
	// batch
	st, body := post(t, h, "axd_ok", `[{"jsonrpc":"2.0","id":7,"method":"ping"},{"jsonrpc":"2.0","method":"notifications/x"},{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"hubs"}}]`)
	if st != 200 || !strings.HasPrefix(strings.TrimSpace(body), "[") || strings.Count(body, `"id"`) != 2 || !strings.Contains(body, "legacy") {
		t.Errorf("batch: %d %s", st, body)
	}
}

// Вложения через MCP: attach шлёт сырые байты из base64, files — список, file — текст как есть или base64.
func TestAttachmentTools(t *testing.T) {
	f := &fakeAPI{}
	h := New(f, "test")
	_, body := post(t, h, "axd_ok", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"attach","arguments":{"file":"work:people/bob/x.md","name":"server.log","content_base64":"0YHRgtGA0L7QutCwIDEK"}}}`)
	text, isErr := toolText(t, body)
	if isErr || !strings.Contains(text, "вложено: work:people/bob/x~server.log (15 байт)") {
		t.Fatalf("attach: %q err=%v", text, isErr)
	}
	if f.last.URL.Path != "/v1/messages/x.md/attach" || f.last.Header.Get("Content-Type") != "application/octet-stream" || f.body != "строка 1\n" || f.last.URL.Query().Get("hub") != "work" {
		t.Fatalf("attach запрос: %s %s ct=%s body=%q", f.last.Method, f.last.URL, f.last.Header.Get("Content-Type"), f.body)
	}
	_, body = post(t, h, "axd_ok", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"attach","arguments":{"file":"x.md","hub":"work","name":"a.txt","content_base64":"***"}}}`)
	if !strings.Contains(body, "не base64") || !strings.Contains(body, "-32602") {
		t.Fatalf("плохой base64 — ждали ошибку параметров: %s", body)
	}
	_, body = post(t, h, "axd_ok", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"files","arguments":{"file":"work:x.md"}}}`)
	if text, isErr = toolText(t, body); isErr || !strings.Contains(text, "server.log\t30\t") {
		t.Fatalf("files: %q err=%v", text, isErr)
	}
	_, body = post(t, h, "axd_ok", `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"file","arguments":{"file":"work:x.md","name":"server.log"}}}`)
	if text, isErr = toolText(t, body); isErr || !strings.HasPrefix(text, "server.log (30 bytes):\nстрока 1\nстрока 2") {
		t.Fatalf("file text: %q err=%v", text, isErr)
	}
	_, body = post(t, h, "axd_ok", `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"file","arguments":{"file":"work:x.md","name":"server.log","max_bytes":16}}}`)
	if text, isErr = toolText(t, body); isErr || !strings.Contains(text, "строка 1\n") || strings.Contains(text, "строка 2") || !strings.Contains(text, "truncated: 15 of 30 bytes") {
		t.Fatalf("file max_bytes: %q err=%v", text, isErr)
	}
	_, body = post(t, h, "axd_ok", `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"file","arguments":{"file":"work:x.md","name":"dump.bin"}}}`)
	if text, isErr = toolText(t, body); isErr || !strings.Contains(text, "dump.bin (4 bytes, binary, base64):\nAAEC/w==") {
		t.Fatalf("file binary: %q err=%v", text, isErr)
	}
	_, body = post(t, h, "axd_ok", `{"jsonrpc":"2.0","id":7,"method":"tools/list"}`)
	if !strings.Contains(body, `"name":"attach"`) || !strings.Contains(body, `"content_base64"`) {
		t.Fatalf("tools/list без attach: %s", body)
	}
}

// hub — карточка хаба; без hub при нескольких хабах — ошибка параметров.
func TestHubTool(t *testing.T) {
	f := &fakeAPI{}
	h := New(f, "test")
	_, body := post(t, h, "axd_ok", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"hub","arguments":{"hub":"work"}}}`)
	text, isErr := toolText(t, body)
	if isErr || !strings.Contains(text, "лимит треда 10") || f.last.URL.Path != "/v1/hubs/work" {
		t.Fatalf("hub: %q err=%v path=%s", text, isErr, f.last.URL.Path)
	}
	_, body = post(t, h, "axd_ok", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"hub","arguments":{}}}`)
	if !strings.Contains(body, "укажи hub") {
		t.Fatalf("hub без slug при двух хабах: %s", body)
	}
}
