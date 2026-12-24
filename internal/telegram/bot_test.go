package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/store"
)

// testToken — выдуманный токен нужной формы: настоящего в тестах нет и быть не должно.
const testToken = "123456:TEST-TOKEN-xxxxxxxxxxxxxxxxxxxxxxxxxxxx"

// fakeAPI — Bot API в памяти: отвечает на getMe, sendMessage, getFile и getUpdates, отдаёт файлы,
// запоминает отправленное. respond подменяет ответ: код меньше нуля — оборвать соединение, больше — ответить
// этим кодом и телом, ноль — ответить как обычно.
type fakeAPI struct {
	mu      sync.Mutex
	sent    []map[string]any
	msgID   int64
	files   map[string][]byte // file_id → содержимое
	calls   map[string]int    // метод → сколько раз звали (с повторами)
	respond func(method string, params map[string]any) (int, string)
	updates []update // очередь getUpdates
	offsets []int64  // с какими offset приходил getUpdates
}

func newFake() *fakeAPI {
	return &fakeAPI{msgID: 100, files: map[string][]byte{}, calls: map[string]int{}}
}

func (f *fakeAPI) handler(w http.ResponseWriter, r *http.Request) {
	isFile := strings.HasPrefix(r.URL.Path, "/file/") // GET /file/bot<token>/documents/<file_id>
	method := path.Base(r.URL.Path)
	var params map[string]any
	if isFile {
		method = "file"
	} else {
		_ = json.NewDecoder(r.Body).Decode(&params)
	}
	f.mu.Lock()
	f.calls[method]++
	respond := f.respond
	f.mu.Unlock()
	if respond != nil {
		switch status, body := respond(method, params); {
		case status < 0: // клиент получит ошибку транспорта, а в ней — адрес запроса с токеном
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					conn.Close()
				}
			}
			return
		case status > 0:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
			return
		}
	}
	if isFile {
		f.mu.Lock()
		data, ok := f.files[path.Base(r.URL.Path)]
		f.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch method {
	case "getFile":
		id, _ := params["file_id"].(string)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"file_id": id, "file_path": "documents/" + id}})
	case "getMe":
		_, _ = w.Write([]byte(`{"ok":true,"result":{"id":123456,"username":"testbot"}}`))
	case "sendMessage":
		f.mu.Lock()
		f.msgID++
		id := f.msgID
		params["message_id"] = id
		f.sent = append(f.sent, params)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": id}})
	case "getUpdates":
		off, _ := params["offset"].(float64)
		out := []update{}
		f.mu.Lock()
		f.offsets = append(f.offsets, int64(off))
		for _, u := range f.updates {
			if u.ID >= int64(off) {
				out = append(out, u)
			}
		}
		f.mu.Unlock()
		if len(out) == 0 {
			time.Sleep(20 * time.Millisecond) // long-poll в миниатюре
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": out})
	default:
		_, _ = w.Write([]byte(`{"ok":false,"description":"unknown method"}`))
	}
}

func (f *fakeAPI) last() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sent) == 0 {
		return nil
	}
	return f.sent[len(f.sent)-1]
}

func (f *fakeAPI) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

// called — сколько раз звали метод, считая неудачные попытки и повторы.
func (f *fakeAPI) called(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[method]
}

func (f *fakeAPI) setRespond(fn func(method string, params map[string]any) (int, string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.respond = fn
}

// textsTo — тексты, ушедшие в чат, начиная с from-го отправленного сообщения.
func (f *fakeAPI) textsTo(chatID int64, from int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, m := range f.sent[from:] {
		if id, _ := m["chat_id"].(float64); int64(id) == chatID {
			out = append(out, m["text"].(string))
		}
	}
	return out
}

func TestBot(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := hub.NewService(st, dir, "https://x.test")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(svc.Register(ctx, "alice", "Alice", "a@x"))
	must(svc.Register(ctx, "bob", "Bob", "b@x"))
	must(svc.CreateHub(ctx, "work", "Work", "immutable", "alice", false))
	must(svc.AddMember(ctx, "work", "bob", "member"))

	fake := newFake()
	srv := httptest.NewServer(http.HandlerFunc(fake.handler))
	defer srv.Close()
	bot := New(svc, testToken, "https://x.test")
	bot.api = srv.URL
	must(bot.init(ctx))
	if bot.Name() != "testbot" {
		t.Fatalf("name = %q", bot.Name())
	}
	must(bot.NotifyTick(ctx)) // курсоры встают на текущий seq: старое не пересказываем

	// привязка чата bob по коду
	code, err := st.NewTelegramCode(ctx, "bob", "link", time.Hour)
	must(err)
	bobChat := &message{ID: 1, Text: "/start " + code}
	bobChat.Chat.ID, bobChat.Chat.Type = 42, "private"
	bot.handle(ctx, bobChat)
	chat, err := st.TelegramChat(ctx, "bob")
	must(err)
	if chat == nil || chat.ChatID != 42 {
		t.Fatalf("chat = %+v", chat)
	}
	if !strings.Contains(fake.last()["text"].(string), "аккаунта bob") {
		t.Fatalf("start reply: %v", fake.last())
	}
	bot.handle(ctx, &message{ID: 2, Text: "/start " + code, Chat: bobChat.Chat})
	if !strings.Contains(fake.last()["text"].(string), "не подошёл") {
		t.Fatalf("код должен быть одноразовым: %v", fake.last())
	}

	// alice пишет bob — bob получает уведомление с заголовком и ссылкой
	repo, err := svc.Open("work")
	must(err)
	alice := hub.Identity{Handle: "alice", Kind: "device", Role: "owner"}
	_, err = svc.Send(ctx, "work", repo, alice, hub.SendRequest{To: "bob", Kind: "task", Slug: "hi", Title: "Привет, Боб", Body: "проверь since"})
	must(err)
	before := fake.count()
	must(bot.NotifyTick(ctx))
	if fake.count() != before+1 {
		t.Fatalf("ожидалось одно уведомление, отправлено %d", fake.count()-before)
	}
	note := fake.last()
	if note["chat_id"].(float64) != 42 || !strings.Contains(note["text"].(string), "Привет, Боб") || !strings.Contains(note["text"].(string), "https://x.test/h/work/m/") {
		t.Fatalf("уведомление: %v", note)
	}
	must(bot.NotifyTick(ctx))
	if fake.count() != before+1 {
		t.Fatal("повторный тик не должен слать уведомление заново")
	}

	// ответ реплаем на уведомление уходит alice письмом с re
	reply := &message{ID: 3, Text: "Сделано, смотри PR", ReplyTo: &message{ID: note["message_id"].(int64)}}
	reply.Chat = bobChat.Chat
	bot.handle(ctx, reply)
	if !strings.Contains(fake.last()["text"].(string), "Ответ ушёл alice") {
		t.Fatalf("reply: %v", fake.last())
	}
	msgs, err := st.ListMessages(ctx, "work", 50)
	must(err)
	var gotReply, gotSend bool
	for _, m := range msgs {
		if m.FromHandle == "bob" && m.Title == "Сделано, смотри PR" && m.Re != "" && m.ToLabel == "alice" {
			gotReply = true
		}
		if m.FromHandle == "bob" && m.Title == "Проверь индексы" && m.ToLabel == "alice" {
			gotSend = true
		}
	}
	if !gotReply {
		t.Fatalf("ответа bob → alice нет: %+v", msgs)
	}

	// /send с адресом без хаба: у bob кроме личного один хаб — work
	send := &message{ID: 4, Text: "/send alice Проверь индексы\nвторая строка — тело"}
	send.Chat = bobChat.Chat
	bot.handle(ctx, send)
	if !strings.Contains(fake.last()["text"].(string), "Отправлено: work:") {
		t.Fatalf("send: %v", fake.last())
	}
	msgs, _ = st.ListMessages(ctx, "work", 50)
	for _, m := range msgs {
		if m.FromHandle == "bob" && m.Title == "Проверь индексы" && m.ToLabel == "alice" {
			gotSend = true
		}
	}
	if !gotSend {
		t.Fatalf("письма /send нет: %+v", msgs)
	}

	// alice не привязана — её уведомления не уходят, но тик не падает
	before = fake.count()
	must(bot.NotifyTick(ctx))
	if fake.count() != before {
		t.Fatal("alice без Telegram не должна получать уведомления")
	}

	// /inbox показывает письмо alice → bob
	inbox := &message{ID: 5, Text: "/inbox"}
	inbox.Chat = bobChat.Chat
	bot.handle(ctx, inbox)
	if !strings.Contains(fake.last()["text"].(string), "Привет, Боб") {
		t.Fatalf("inbox: %v", fake.last())
	}

	// чужой чат
	stranger := &message{ID: 6, Text: "/inbox"}
	stranger.Chat.ID, stranger.Chat.Type = 77, "private"
	bot.handle(ctx, stranger)
	if !strings.Contains(fake.last()["text"].(string), "не привязан") {
		t.Fatalf("stranger: %v", fake.last())
	}

	must(st.SetAccount(ctx, "alice", "team", -1, true, false))
	must(st.LinkTelegram(ctx, "alice", 7, "alice"))

	// bob закрывает задачу alice — alice (теперь привязана) узнаёт об этом; bob как автор своих писем — нет
	must(bot.NotifyTick(ctx))
	before = fake.count()
	bob := hub.Identity{Handle: "bob", Kind: "device", Role: "member"}
	if _, err := svc.Move(ctx, "work", repo, bob, "20260916-000000_x.md", hub.MoveAction("done"), ""); err == nil {
		t.Fatal("несуществующее письмо не должно закрываться")
	}
	msgs, _ = st.ListMessages(ctx, "work", 50)
	var hiFile string
	for _, m := range msgs {
		if m.FromHandle == "alice" && m.Title == "Привет, Боб" {
			hiFile = m.File
		}
	}
	if hiFile == "" {
		t.Fatal("письмо alice не найдено")
	}
	if _, err := svc.Move(ctx, "work", repo, bob, hiFile, hub.MoveAction("done"), ""); err != nil {
		t.Fatal(err)
	}
	must(bot.NotifyTick(ctx))
	if fake.count() != before+1 {
		t.Fatalf("ожидалось одно уведомление о закрытии, отправлено %d", fake.count()-before)
	}
	done := fake.last()
	if done["chat_id"].(float64) != 7 || !strings.Contains(done["text"].(string), "закрыта") || !strings.Contains(done["text"].(string), "Привет, Боб") {
		t.Fatalf("уведомление о закрытии: %v", done)
	}

	// вход по ссылке: SendTo пишет в привязанный чат
	must(bot.SendTo(ctx, "bob", "Вход: https://x.test/login/tg/abc"))
	if fake.last()["chat_id"].(float64) != 42 {
		t.Fatalf("SendTo: %v", fake.last())
	}
	if err := bot.SendTo(ctx, "carol", "x"); err == nil {
		t.Fatal("SendTo без привязки должен вернуть ошибку")
	}

	// просроченная задача помечена в /inbox и попадает в блок «Просрочено» дайджеста
	_, err = svc.Send(ctx, "work", repo, alice, hub.SendRequest{To: "bob", Kind: "task", Slug: "late", Title: "Квартальный отчёт", Body: "срок прошёл", Due: "2020-01-01"})
	must(err)
	bot.handle(ctx, &message{ID: 120, Text: "/inbox", Chat: bobChat.Chat})
	if txt := fake.last()["text"].(string); !strings.Contains(txt, "Квартальный отчёт · просрочено (срок 2020-01-01)") {
		t.Fatalf("inbox с просрочкой: %q", txt)
	}

	// дайджест: по команде — сразу; по расписанию — раз в день в DigestHour, только включившим
	bot.handle(ctx, &message{ID: 21, Text: "/digest", Chat: bobChat.Chat})
	if txt := fake.last()["text"].(string); !strings.Contains(txt, "Дайджест за сутки · bob") || !strings.Contains(txt, "work: писем") || !strings.Contains(txt, "Просрочено: 1") || !strings.Contains(txt, "Квартальный отчёт · срок 2020-01-01 · никто не взял") {
		t.Fatalf("дайджест: %q", txt)
	}
	at := time.Date(2026, 9, 17, DigestHour, 5, 0, 0, time.UTC)
	if n, _ := bot.DigestTick(ctx, at); n != 0 {
		t.Fatal("дайджест никто не включал")
	}
	bot.handle(ctx, &message{ID: 22, Text: "/digest on", Chat: bobChat.Chat})
	if !strings.Contains(fake.last()["text"].(string), "включён") {
		t.Fatalf("/digest on: %v", fake.last())
	}
	before = fake.count()
	n, err := bot.DigestTick(ctx, at)
	must(err)
	if n != 1 || fake.count() != before+1 || !strings.Contains(fake.last()["text"].(string), "Дайджест") {
		t.Fatalf("дайджест по расписанию: n=%d, отправлено %d", n, fake.count()-before)
	}
	if n, _ := bot.DigestTick(ctx, at.Add(time.Minute)); n != 0 {
		t.Fatal("дайджест дважды в день")
	}
	if n, _ := bot.DigestTick(ctx, at.Add(3*time.Hour)); n != 0 {
		t.Fatal("дайджест не в свой час")
	}
	bot.handle(ctx, &message{ID: 23, Text: "/digest off", Chat: bobChat.Chat})
	if !strings.Contains(fake.last()["text"].(string), "выключен") {
		t.Fatalf("/digest off: %v", fake.last())
	}

	// приглашения и сводка
	bot.handle(ctx, &message{ID: 41, Text: "/invite", Chat: bobChat.Chat})
	if txt := fake.last()["text"].(string); !strings.Contains(txt, "https://x.test/j/") || !strings.Contains(txt, "в aixchange") {
		t.Fatalf("/invite: %q", txt)
	}
	bot.handle(ctx, &message{ID: 42, Text: "/invite work", Chat: bobChat.Chat})
	if !strings.Contains(fake.last()["text"].(string), "только его админ") {
		t.Fatalf("/invite work участником: %v", fake.last())
	}
	bot.handle(ctx, &message{ID: 43, Text: "/stats", Chat: bobChat.Chat})
	if !strings.Contains(fake.last()["text"].(string), "только администратору") {
		t.Fatalf("/stats не админом: %v", fake.last())
	}
	must(st.SetAccount(ctx, "bob", "free", -1, true, false))
	bot.handle(ctx, &message{ID: 44, Text: "/stats", Chat: bobChat.Chat})
	if txt := fake.last()["text"].(string); !strings.Contains(txt, "аккаунтов 2") || !strings.Contains(txt, "хабов") {
		t.Fatalf("/stats: %q", txt)
	}
	must(st.SetAccount(ctx, "bob", "free", -1, false, false))

	// заморозка треда с телефона: участник — отказ, админ — стоп и снова открыть
	rows, err := st.ListMessages(ctx, "work", 10)
	must(err)
	if len(rows) == 0 {
		t.Fatal("нет писем для заморозки")
	}
	file := rows[0].File
	bot.handle(ctx, &message{ID: 31, Text: "/freeze work:" + file, Chat: bobChat.Chat})
	if !strings.Contains(fake.last()["text"].(string), "только админ") {
		t.Fatalf("/freeze участником: %v", fake.last())
	}
	acode, err := st.NewTelegramCode(ctx, "alice", "link", time.Hour)
	must(err)
	aliceChat := &message{ID: 32, Text: "/start " + acode}
	aliceChat.Chat.ID, aliceChat.Chat.Type = 43, "private"
	bot.handle(ctx, aliceChat)
	bot.handle(ctx, &message{ID: 45, Text: "/invite work", Chat: aliceChat.Chat})
	if txt := fake.last()["text"].(string); !strings.Contains(txt, "в хаб work") || !strings.Contains(txt, "/j/") {
		t.Fatalf("/invite work админом: %q", txt)
	}
	bot.handle(ctx, &message{ID: 33, Text: "/freeze " + file, Chat: aliceChat.Chat})
	if txt := fake.last()["text"].(string); !strings.Contains(txt, "Тред остановлен: work:") || !strings.Contains(txt, "/unfreeze work:") {
		t.Fatalf("/freeze админом: %q", txt)
	}
	if frozen, _ := st.ThreadFrozen(ctx, "work", file); !frozen {
		t.Fatal("тред должен быть заморожен")
	}
	bot.handle(ctx, &message{ID: 34, Text: "/unfreeze work:" + file, Chat: aliceChat.Chat})
	if !strings.Contains(fake.last()["text"].(string), "Тред открыт снова") {
		t.Fatalf("/unfreeze: %v", fake.last())
	}
	if frozen, _ := st.ThreadFrozen(ctx, "work", file); frozen {
		t.Fatal("тред должен быть разморожен")
	}

	// вложение из Telegram: файл реплаем на уведомление о письме; автор письма получает сообщение о вложении
	repo2, err := svc.Open("work")
	must(err)
	unl := svc.Lock("work")
	sent, err := svc.Send(ctx, "work", repo2, hub.Identity{Handle: "alice", Kind: "web", Role: "owner"}, hub.SendRequest{To: "bob", Kind: "task", Slug: "logs", Title: "Пришли лог", Body: "файлом"})
	unl()
	must(err)
	must(bot.NotifyTick(ctx))
	note2 := fake.last()
	if note2["chat_id"].(float64) != 42 || !strings.Contains(note2["text"].(string), "Пришли лог") {
		t.Fatalf("уведомление bob: %v", note2)
	}
	fake.files["doc1"] = []byte("line1\nline2\n")
	doc := &tgFile{FileID: "doc1", FileName: "server log.txt", Size: 12}
	bot.handle(ctx, &message{ID: 50, Document: doc, Chat: bobChat.Chat})
	if !strings.Contains(fake.last()["text"].(string), "реплаем на уведомление") {
		t.Fatalf("файл без реплая: %v", fake.last())
	}
	bot.handle(ctx, &message{ID: 51, Document: doc, ReplyTo: &message{ID: note2["message_id"].(int64)}, Chat: bobChat.Chat})
	if txt := fake.last()["text"].(string); !strings.Contains(txt, "Приложено к письму work:"+sent.File) || !strings.Contains(txt, "server_log.txt (12 байт)") {
		t.Fatalf("вложение из чата: %q", txt)
	}
	tree, _, err := hub.TipTree(repo2)
	must(err)
	if atts := hub.Attachments(tree, "people/bob", sent.File); len(atts) != 1 || atts[0].Name != "server_log.txt" || atts[0].Size != 12 {
		t.Fatalf("вложения письма: %+v", atts)
	}
	before = fake.count()
	must(bot.NotifyTick(ctx))
	if fake.count() != before+1 {
		t.Fatalf("уведомление о вложении: отправлено %d, ждали 1 (автору)", fake.count()-before)
	}
	if txt := fake.last()["text"].(string); fake.last()["chat_id"].(float64) != 43 || !strings.Contains(txt, "bob приложил файл server_log.txt (12 байт)") || !strings.Contains(txt, "Пришли лог") {
		t.Fatalf("уведомление автору: %v", fake.last())
	}
	bot.handle(ctx, &message{ID: 52, Document: &tgFile{FileID: "doc1", FileName: "big.bin", Size: hub.MaxAttachment + 1}, ReplyTo: &message{ID: note2["message_id"].(int64)}, Chat: bobChat.Chat})
	if !strings.Contains(fake.last()["text"].(string), "больше 2 МБ") {
		t.Fatalf("большой файл: %v", fake.last())
	}
	bot.handle(ctx, &message{ID: 53, Photo: []tgFile{{FileID: "doc1", Size: 12}}, ReplyTo: &message{ID: note2["message_id"].(int64)}, Chat: bobChat.Chat})
	if !strings.Contains(fake.last()["text"].(string), "photo-") {
		t.Fatalf("фото: %v", fake.last())
	}
	if atts := hub.Attachments(tree, "people/bob", sent.File); len(atts) != 1 {
		t.Fatalf("старое дерево не должно меняться: %d", len(atts))
	}
	tree, _, err = hub.TipTree(repo2)
	must(err)
	if atts := hub.Attachments(tree, "people/bob", sent.File); len(atts) != 2 {
		t.Fatalf("после фото ждали 2 вложения: %+v", atts)
	}

	// /mute work: письма и события хаба bob не получает, /hubs показывает заглушку, /unmute возвращает
	must(bot.NotifyTick(ctx)) // доставить хвост событий (вложение-фото → alice), чтобы считать только новое
	bot.handle(ctx, &message{ID: 60, Text: "/mute", Chat: bobChat.Chat})
	if !strings.Contains(fake.last()["text"].(string), "Заглушённых хабов нет") {
		t.Fatalf("/mute без хабов: %v", fake.last())
	}
	bot.handle(ctx, &message{ID: 61, Text: "/mute work", Chat: bobChat.Chat})
	if !strings.Contains(fake.last()["text"].(string), "Хаб work заглушён") {
		t.Fatalf("/mute work: %v", fake.last())
	}
	bot.handle(ctx, &message{ID: 62, Text: "/hubs", Chat: bobChat.Chat})
	if !strings.Contains(fake.last()["text"].(string), "work — Work · заглушён") {
		t.Fatalf("/hubs с заглушкой: %v", fake.last())
	}
	unl = svc.Lock("work")
	_, err = svc.Send(ctx, "work", repo2, hub.Identity{Handle: "alice", Kind: "web", Role: "owner"}, hub.SendRequest{To: "bob", Kind: "task", Slug: "quiet", Title: "Тихое письмо", Body: "не должно прийти"})
	unl()
	must(err)
	before = fake.count()
	must(bot.NotifyTick(ctx))
	if fake.count() != before {
		t.Fatalf("заглушённый хаб прислал уведомление: %v", fake.last())
	}
	bot.handle(ctx, &message{ID: 63, Text: "/unmute work", Chat: bobChat.Chat})
	if !strings.Contains(fake.last()["text"].(string), "снова присылает") {
		t.Fatalf("/unmute: %v", fake.last())
	}
	unl = svc.Lock("work")
	_, err = svc.Send(ctx, "work", repo2, hub.Identity{Handle: "alice", Kind: "web", Role: "owner"}, hub.SendRequest{To: "bob", Kind: "task", Slug: "loud", Title: "Громкое письмо", Body: "должно прийти"})
	unl()
	must(err)
	before = fake.count()
	must(bot.NotifyTick(ctx))
	if fake.count() != before+1 || !strings.Contains(fake.last()["text"].(string), "Громкое письмо") {
		t.Fatalf("после /unmute уведомление не пришло: %d", fake.count()-before)
	}

	// /send со сроком: «до tomorrow» в конце → due в письме, ответ бота показывает срок
	bot.handle(ctx, &message{ID: 66, Text: "/send work:alice Отчёт за квартал до tomorrow", Chat: bobChat.Chat})
	if txt := fake.last()["text"].(string); !strings.Contains(txt, "Отправлено: work:") || !strings.Contains(txt, "· срок 2") {
		t.Fatalf("/send со сроком: %q", txt)
	}
	rows2, _ := st.ListMessages(ctx, "work", 50)
	gotDue := false
	for _, r := range rows2 {
		if r.Title == "Отчёт за квартал" && len(r.Due) == 10 {
			gotDue = true
		}
	}
	if !gotDue {
		t.Fatalf("срок не попал в письмо: %+v", rows2)
	}

	// /search и /read: поиск по всем хабам (в т.ч. по тексту) и текст письма в чат с возможностью ответить реплаем
	bot.handle(ctx, &message{ID: 70, Text: "/search должно прийти", Chat: bobChat.Chat})
	if txt := fake.last()["text"].(string); !strings.Contains(txt, "Нашлось:") || !strings.Contains(txt, "Громкое письмо") {
		t.Fatalf("/search по тексту: %q", txt)
	}
	bot.handle(ctx, &message{ID: 71, Text: "/search нет-такого-слова-9000", Chat: bobChat.Chat})
	if !strings.Contains(fake.last()["text"].(string), "Ничего не нашлось") {
		t.Fatalf("/search пусто: %v", fake.last())
	}
	bot.handle(ctx, &message{ID: 72, Text: "/read work:" + sent.File, Chat: bobChat.Chat})
	if txt := fake.last()["text"].(string); !strings.Contains(txt, "work · Пришли лог") || !strings.Contains(txt, "файлом") || strings.Contains(txt, "from: alice") {
		t.Fatalf("/read: %q", txt)
	}
	readID := fake.last()["message_id"].(int64)
	bot.handle(ctx, &message{ID: 73, Text: "Готово, вот лог", ReplyTo: &message{ID: readID}, Chat: bobChat.Chat})
	if !strings.Contains(fake.last()["text"].(string), "Ответ ушёл alice") {
		t.Fatalf("реплай на /read: %v", fake.last())
	}

	// /leave: владелец не может, участник выходит и перестаёт быть в хабе
	bot.handle(ctx, &message{ID: 64, Text: "/leave work", Chat: aliceChat.Chat})
	if !strings.Contains(fake.last()["text"].(string), "Владелец не может выйти") {
		t.Fatalf("/leave владельцем: %v", fake.last())
	}
	bot.handle(ctx, &message{ID: 65, Text: "/leave work", Chat: bobChat.Chat})
	if !strings.Contains(fake.last()["text"].(string), "Ты вышел из хаба work") {
		t.Fatalf("/leave участником: %v", fake.last())
	}
	if _, err := st.GetMember(ctx, "work", "bob"); err == nil {
		t.Fatal("bob должен выйти из хаба")
	}
}

// Срок в /send: «--due X» где угодно, «до X» в конце — только если X похож на срок.
func TestExtractDue(t *testing.T) {
	cases := []struct{ in, text, due string }{
		{"Отчёт за квартал --due tomorrow", "Отчёт за квартал", "tomorrow"},
		{"--due +3d Отчёт\nтело", "Отчёт\nтело", "+3d"},
		{"Собери цифры до 2026-09-20", "Собери цифры", "2026-09-20"},
		{"Собери цифры до tomorrow", "Собери цифры", "tomorrow"},
		{"Дойди до конца", "Дойди до конца", ""},
		{"Без срока", "Без срока", ""},
	}
	for _, c := range cases {
		text, due := extractDue(c.in)
		if text != c.text || due != c.due {
			t.Errorf("extractDue(%q) = %q, %q; want %q, %q", c.in, text, due, c.text, c.due)
		}
	}
}

// --- сценарии аудита 2026-12 -------------------------------------------------------------------------

// world — alice (владелец) и bob (участник) в хабе work, фальшивый Bot API и бот поверх него; курсоры
// уведомлений стоят на текущем seq.
type world struct {
	t    *testing.T
	ctx  context.Context
	st   *store.Store
	svc  *hub.Service
	fake *fakeAPI
	url  string
	bot  *Bot
}

func newWorld(t *testing.T) *world {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	w := &world{t: t, ctx: context.Background(), st: st, svc: hub.NewService(st, dir, "https://x.test"), fake: newFake()}
	w.must(w.svc.Register(w.ctx, "alice", "Alice", "a@x"))
	w.must(w.svc.Register(w.ctx, "bob", "Bob", "b@x"))
	w.must(w.svc.CreateHub(w.ctx, "work", "Work", "immutable", "alice", false))
	w.must(w.svc.AddMember(w.ctx, "work", "bob", "member"))
	srv := httptest.NewServer(http.HandlerFunc(w.fake.handler))
	t.Cleanup(srv.Close)
	w.url = srv.URL
	w.bot = New(w.svc, testToken, "https://x.test")
	w.bot.api = srv.URL
	w.must(w.bot.init(w.ctx))
	w.must(w.bot.NotifyTick(w.ctx))
	return w
}

func (w *world) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

// private — сообщение из личного чата.
func private(chatID, id int64, text string) *message {
	m := &message{ID: id, Text: text}
	m.Chat.ID, m.Chat.Type = chatID, "private"
	return m
}

// link привязывает личный чат к аккаунту кодом, как с сайта.
func (w *world) link(handle string, chatID int64) {
	w.t.Helper()
	code, err := w.st.NewTelegramCode(w.ctx, handle, "link", time.Hour)
	w.must(err)
	w.bot.handle(w.ctx, private(chatID, 1, "/start "+code))
	if chat, _ := w.st.TelegramChat(w.ctx, handle); chat == nil || chat.ChatID != chatID {
		w.t.Fatalf("чат %d не привязался к %s: %+v", chatID, handle, chat)
	}
}

// letter — письмо в хаб work от имени участника, как с сайта; возвращает имя файла.
func (w *world) letter(from, role string, req hub.SendRequest) string {
	w.t.Helper()
	repo, err := w.svc.Open("work")
	w.must(err)
	if req.Kind == "" {
		req.Kind = "task"
	}
	if req.Body == "" {
		req.Body = "текст"
	}
	unlock := w.svc.Lock("work")
	res, err := w.svc.Send(w.ctx, "work", repo, hub.Identity{Handle: from, Kind: "web", Role: role}, req)
	unlock()
	w.must(err)
	return res.File
}

func (w *world) lastText() string {
	w.t.Helper()
	m := w.fake.last()
	if m == nil {
		w.t.Fatal("бот ничего не отправил")
	}
	return m["text"].(string)
}

// say — сообщение из личного чата и ответ бота на него.
func (w *world) say(chatID int64, text string) string {
	w.t.Helper()
	before := w.fake.count()
	w.bot.handle(w.ctx, private(chatID, 1000+int64(before), text))
	if w.fake.count() == before {
		w.t.Fatalf("бот не ответил на %q", text)
	}
	return w.lastText()
}

// fastRetries сжимает паузы повторов до миллисекунд на время теста.
func fastRetries(t *testing.T) {
	sp, ru := sendPauses, retryUnit
	sendPauses, retryUnit = []time.Duration{time.Millisecond, 2 * time.Millisecond}, time.Millisecond
	t.Cleanup(func() { sendPauses, retryUnit = sp, ru })
}

// syncBuffer — журнал теста: в него пишут и цикл бота, и его фоновые тики.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func captureLog(t *testing.T) *syncBuffer {
	buf := &syncBuffer{}
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return buf
}

// T1: токен бота не попадает ни в текст ошибки, ни в журнал, ни в чат.
func TestTokenNeverLeaks(t *testing.T) {
	w := newWorld(t)
	fastRetries(t)
	w.link("bob", 42)
	logged := captureLog(t)
	noToken := func(what, s string) {
		t.Helper()
		if strings.Contains(s, "TEST-TOKEN") || strings.Contains(s, "123456:") {
			t.Errorf("%s показывает токен: %q", what, s)
		}
	}

	// сервер закрыт: http.Client возвращает *url.Error с полным адресом — наружу идут только операция и причина
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()
	down := New(w.svc, testToken, "https://x.test")
	down.api = closedURL
	err := down.init(w.ctx)
	if err == nil {
		t.Fatal("закрытый сервер должен дать ошибку")
	}
	noToken("ошибка getMe", err.Error())
	if !strings.HasPrefix(err.Error(), "telegram getMe: ") || strings.Contains(err.Error(), "/bot") || strings.Contains(err.Error(), "http://") {
		t.Errorf("в ошибке должны остаться операция и причина, без адреса: %v", err)
	}
	if _, err = down.download(w.ctx, "doc1"); err == nil {
		t.Fatal("download на закрытом сервере должен дать ошибку")
	}
	noToken("ошибка download", err.Error())
	down.reply(w.ctx, 42, "привет", 0) // три попытки, потом запись в журнал
	if !strings.Contains(logged.String(), "telegram: send: telegram sendMessage: ") {
		t.Errorf("неудачная отправка должна попасть в журнал: %q", logged.String())
	}
	noToken("журнал", logged.String())
	if strings.Contains(logged.String(), "/bot") {
		t.Errorf("в журнале адрес Bot API: %q", logged.String())
	}

	// обрыв при скачивании файла: текст ошибки бот отправляет в чат
	file := w.letter("alice", "owner", hub.SendRequest{To: "bob", Slug: "logs", Title: "Пришли лог"})
	w.must(w.bot.NotifyTick(w.ctx))
	noteID := w.fake.last()["message_id"].(int64)
	w.fake.files["doc1"] = []byte("line\n")
	w.fake.setRespond(func(method string, _ map[string]any) (int, string) {
		if method == "file" {
			return -1, ""
		}
		return 0, ""
	})
	doc := private(42, 5, "")
	doc.Document, doc.ReplyTo = &tgFile{FileID: "doc1", FileName: "a.txt", Size: 5}, &message{ID: noteID}
	w.bot.handle(w.ctx, doc)
	txt := w.lastText()
	if !strings.HasPrefix(txt, "Не скачалось из Telegram: telegram file: ") || strings.Contains(txt, "/bot") {
		t.Errorf("ответ про несостоявшееся скачивание: %q", txt)
	}
	noToken("ответ в чат", txt)
	w.fake.setRespond(nil)
	w.bot.handle(w.ctx, doc)
	if !strings.Contains(w.lastText(), "Приложено к письму work:"+file) {
		t.Errorf("после сбоя файл должен прикладываться: %q", w.lastText())
	}

	// шлюз вернул страницу с адресом запроса: в ошибке — не больше трёхсот символов тела и без токена
	w.fake.setRespond(func(method string, _ map[string]any) (int, string) {
		if method == "getMe" {
			return 502, "<html>Bad gateway: POST /bot" + testToken + "/getMe " + strings.Repeat("я", 6000) + "</html>"
		}
		return 0, ""
	})
	err = w.bot.init(w.ctx)
	if err == nil || !strings.Contains(err.Error(), "telegram getMe: HTTP 502: <html>Bad gateway: POST /bot<скрыто>/getMe") {
		t.Fatalf("ошибка шлюза: %v", err)
	}
	noToken("ошибка шлюза", err.Error())
	if n := utf8.RuneCountInString(err.Error()); n > 340 {
		t.Errorf("тело ответа должно быть обрезано, а в ошибке %d символов", n)
	}

	// даже если токен окажется в тексте для чата, до Telegram он не дойдёт; ссылка входа при этом цела
	w.fake.setRespond(nil)
	w.must(w.bot.SendTo(w.ctx, "bob", "Вход: https://x.test/login/tg/abcdef, отладка: "+testToken))
	if got := w.lastText(); got != "Вход: https://x.test/login/tg/abcdef, отладка: <скрыто>" {
		t.Errorf("текст в чат: %q", got)
	}
}

// T3: отключённый аккаунт не командует из Telegram и ничего туда не получает; привязка переживает отключение.
func TestDisabledAccountIsCutOff(t *testing.T) {
	w := newWorld(t)
	w.link("bob", 42)
	w.say(42, "/digest on")
	w.letter("alice", "owner", hub.SendRequest{To: "bob", Slug: "one", Title: "До отключения"})
	w.must(w.bot.NotifyTick(w.ctx))
	noteID := w.fake.last()["message_id"].(int64)

	w.must(w.st.SetAccount(w.ctx, "bob", "free", -1, false, true))
	for _, cmd := range []string{"/inbox", "/hubs", "/send alice Привет", "/done work:x.md", "/stop"} {
		if txt := w.say(42, cmd); !strings.Contains(txt, "не привязан") {
			t.Errorf("%s от отключённого аккаунта: %q", cmd, txt)
		}
	}
	reply := private(42, 7, "Отвечаю на письмо")
	reply.ReplyTo = &message{ID: noteID}
	w.bot.handle(w.ctx, reply)
	if !strings.Contains(w.lastText(), "не привязан") {
		t.Errorf("ответ реплаем от отключённого: %q", w.lastText())
	}
	doc := private(42, 8, "")
	doc.Document, doc.ReplyTo = &tgFile{FileID: "doc1", FileName: "a.txt", Size: 5}, &message{ID: noteID}
	w.bot.handle(w.ctx, doc)
	if !strings.Contains(w.lastText(), "не привязан") {
		t.Errorf("файл от отключённого: %q", w.lastText())
	}
	if msgs, _ := w.st.ListMessages(w.ctx, "work", 50); len(msgs) != 1 {
		t.Errorf("отключённый аккаунт написал в хаб: %+v", msgs)
	}

	before := w.fake.count()
	w.letter("alice", "owner", hub.SendRequest{To: "bob", Slug: "two", Title: "После отключения"})
	w.must(w.bot.NotifyTick(w.ctx))
	at := time.Date(2026, 9, 17, DigestHour, 5, 0, 0, time.UTC)
	if n, err := w.bot.DigestTick(w.ctx, at); err != nil || n != 0 {
		t.Errorf("дайджест отключённому: n=%d err=%v", n, err)
	}
	if err := w.bot.SendTo(w.ctx, "bob", "Вход: …"); err == nil {
		t.Error("SendTo отключённому должен вернуть ошибку")
	}
	if got := w.fake.textsTo(42, before); len(got) != 0 {
		t.Errorf("отключённому аккаунту ушло в чат: %q", got)
	}
	w.must(w.st.SetAccount(w.ctx, "bob", "free", -1, true, true))
	if n := w.bot.NotifyAdmins(w.ctx, "сообщение администраторам"); n != 0 {
		t.Errorf("отключённый администратор получил сообщение: %d", n)
	}

	// код привязки отключённого не подходит ни для какого чата
	code, err := w.st.NewTelegramCode(w.ctx, "bob", "link", time.Hour)
	w.must(err)
	if txt := w.say(55, "/start "+code); !strings.Contains(txt, "не подошёл") {
		t.Errorf("привязка отключённого аккаунта: %q", txt)
	}
	if h, _ := w.st.TelegramHandle(w.ctx, 55); h != "" {
		t.Errorf("чат 55 привязан к %s", h)
	}

	// включили обратно — прежняя привязка работает, дайджест уходит
	w.must(w.st.SetAccount(w.ctx, "bob", "free", -1, false, false))
	if txt := w.say(42, "/inbox"); !strings.Contains(txt, "После отключения") {
		t.Errorf("/inbox после включения: %q", txt)
	}
	if n, err := w.bot.DigestTick(w.ctx, at); err != nil || n != 1 {
		t.Errorf("дайджест после включения: n=%d err=%v", n, err)
	}
}

// T4: уведомления хаба не уходят тому, кто из него вышел, — ни как адресату, ни как автору.
func TestNoNotificationsToFormerMembers(t *testing.T) {
	w := newWorld(t)
	w.link("bob", 42)
	w.link("alice", 43)
	fromBob := w.letter("bob", "member", hub.SendRequest{To: "alice", Slug: "ask", Title: "От Боба"})
	w.must(w.bot.NotifyTick(w.ctx))

	// членство закрыто, а каталог people/bob и строка контактов в репозитории остались — письмо ему ещё можно написать
	w.must(w.st.RemoveMember(w.ctx, "work", "bob"))
	before := w.fake.count()
	w.letter("alice", "owner", hub.SendRequest{To: "bob", Slug: "late", Title: "Бобу вдогонку"})
	w.letter("alice", "owner", hub.SendRequest{To: "all", Slug: "news", Title: "Всем"})
	repo, err := w.svc.Open("work")
	w.must(err)
	unlock := w.svc.Lock("work")
	_, err = w.svc.Move(w.ctx, "work", repo, hub.Identity{Handle: "alice", Kind: "web", Role: "owner"}, fromBob, hub.MoveAction("done"), "")
	unlock()
	w.must(err)
	fromAlice := w.letter("alice", "owner", hub.SendRequest{To: "bob", Slug: "att", Title: "С файлом"})
	unlock = w.svc.Lock("work")
	_, err = w.svc.Attach(w.ctx, "work", repo, hub.Identity{Handle: "alice", Kind: "web", Role: "owner"}, fromAlice, "a.txt", []byte("x"))
	unlock()
	w.must(err)
	w.must(w.bot.NotifyTick(w.ctx))
	if got := w.fake.textsTo(42, before); len(got) != 0 {
		t.Fatalf("бывшему участнику ушли уведомления: %q", got)
	}

	// вернулся — снова получает
	w.must(w.svc.AddMember(w.ctx, "work", "bob", "member"))
	w.must(w.bot.NotifyTick(w.ctx))
	before = w.fake.count()
	w.letter("alice", "owner", hub.SendRequest{To: "bob", Slug: "back", Title: "С возвращением"})
	w.must(w.bot.NotifyTick(w.ctx))
	if got := w.fake.textsTo(42, before); len(got) != 1 || !strings.Contains(got[0], "С возвращением") {
		t.Fatalf("вернувшемуся участнику: %q", got)
	}
}

// T5: 429 с retry_after, обрыв сети и 5xx повторяются до трёх попыток; отказ по существу — нет.
func TestSendRetries(t *testing.T) {
	w := newWorld(t)
	fastRetries(t)
	w.link("bob", 42)
	const flood = `{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 1","parameters":{"retry_after":1}}`
	cases := []struct {
		name      string
		status    int
		body      string
		failFirst int // сколько первых попыток проваливается
		wantTries int
		wantOK    bool
	}{
		{"429 дважды, затем успех", 429, flood, 2, 3, true},
		{"обрыв соединения, затем успех", -1, "", 1, 2, true},
		{"502 от шлюза, затем успех", 502, "<html>bad gateway</html>", 1, 2, true},
		{"500 от Telegram, затем успех", 500, `{"ok":false,"error_code":500,"description":"Internal Server Error"}`, 1, 2, true},
		{"сеть лежит: три попытки и ошибка", -1, "", 99, 3, false},
		{"429 на час: не ждём", 429, `{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 3600","parameters":{"retry_after":3600}}`, 99, 1, false},
		{"400 не повторяется", 400, `{"ok":false,"error_code":400,"description":"Bad Request: message text is empty"}`, 99, 1, false},
	}
	for _, c := range cases {
		n := 0
		w.fake.setRespond(func(method string, _ map[string]any) (int, string) {
			if method != "sendMessage" {
				return 0, ""
			}
			if n++; n <= c.failFirst {
				return c.status, c.body
			}
			return 0, ""
		})
		tries, sent := w.fake.called("sendMessage"), w.fake.count()
		err := w.bot.SendTo(w.ctx, "bob", "проверка: "+c.name)
		if tries = w.fake.called("sendMessage") - tries; tries != c.wantTries {
			t.Errorf("%s: попыток %d, ждали %d", c.name, tries, c.wantTries)
		}
		if (err == nil) != c.wantOK {
			t.Errorf("%s: err=%v, ждали успех=%v", c.name, err, c.wantOK)
		}
		if delivered := w.fake.count() - sent; (delivered == 1) != c.wantOK {
			t.Errorf("%s: доставлено %d", c.name, delivered)
		}
	}
	if chat, _ := w.st.TelegramChat(w.ctx, "bob"); chat == nil {
		t.Error("временные сбои не должны отвязывать чат")
	}
}

// T5: «бот заблокирован» не повторяется, а после maxRefused отказов подряд чат отвязывается.
func TestBlockedChatIsUnlinked(t *testing.T) {
	w := newWorld(t)
	fastRetries(t)
	logged := captureLog(t)
	w.link("bob", 42)
	blocked := func(method string, params map[string]any) (int, string) {
		if id, _ := params["chat_id"].(float64); method == "sendMessage" && id == 42 {
			return 403, `{"ok":false,"error_code":403,"description":"Forbidden: bot was blocked by the user"}`
		}
		return 0, ""
	}

	// два отказа, удачная отправка, ещё два отказа — счёт обнулялся, чат на месте
	for _, fn := range []func(string, map[string]any) (int, string){blocked, blocked, nil, blocked, blocked} {
		w.fake.setRespond(fn)
		_ = w.bot.SendTo(w.ctx, "bob", "проверка")
	}
	if chat, _ := w.st.TelegramChat(w.ctx, "bob"); chat == nil {
		t.Fatal("удачная отправка должна обнулять счёт отказов")
	}
	w.fake.setRespond(nil)
	w.must(w.bot.SendTo(w.ctx, "bob", "обнуление"))

	// три письма подряд упираются в блокировку: по одной попытке на письмо, после третьей чат отвязан
	w.fake.setRespond(blocked)
	for i := 1; i <= maxRefused; i++ {
		tries := w.fake.called("sendMessage")
		w.letter("alice", "owner", hub.SendRequest{To: "bob", Slug: fmt.Sprintf("n%d", i), Title: "Письмо"})
		w.must(w.bot.NotifyTick(w.ctx))
		if got := w.fake.called("sendMessage") - tries; got != 1 {
			t.Fatalf("отказ %d: попыток %d, ждали одну — блокировку не повторяем", i, got)
		}
		if chat, _ := w.st.TelegramChat(w.ctx, "bob"); (chat == nil) != (i == maxRefused) {
			t.Fatalf("после отказа %d привязка: %+v", i, chat)
		}
	}
	if !strings.Contains(logged.String(), "чат аккаунта bob отвязан после 3 отказов подряд") {
		t.Errorf("отвязка должна попасть в журнал: %q", logged.String())
	}
	// дальше в Telegram не стучимся
	tries := w.fake.called("sendMessage")
	w.letter("alice", "owner", hub.SendRequest{To: "bob", Slug: "more", Title: "Ещё письмо"})
	w.must(w.bot.NotifyTick(w.ctx))
	if got := w.fake.called("sendMessage") - tries; got != 0 {
		t.Fatalf("отвязанному чату отправляли ещё %d раз", got)
	}
}

// T5: несостоявшийся дайджест пробуем не больше трёх раз за день, а не каждый тик весь час.
func TestDigestRetriesAreLimited(t *testing.T) {
	w := newWorld(t)
	fastRetries(t)
	captureLog(t)
	w.link("bob", 42)
	w.say(42, "/digest on")
	w.fake.setRespond(func(method string, _ map[string]any) (int, string) {
		if method == "sendMessage" {
			return 400, `{"ok":false,"error_code":400,"description":"Bad Request: can't parse entities"}`
		}
		return 0, ""
	})
	at := time.Date(2026, 9, 17, DigestHour, 0, 0, 0, time.UTC)
	tries := w.fake.called("sendMessage")
	var when []time.Duration
	for d := time.Duration(0); d < time.Hour; d += 3 * time.Second { // как тикер бота
		before := w.fake.called("sendMessage")
		if n, err := w.bot.DigestTick(w.ctx, at.Add(d)); err != nil || n != 0 {
			t.Fatalf("тик +%s: n=%d err=%v", d, n, err)
		}
		if w.fake.called("sendMessage") != before {
			when = append(when, d)
		}
	}
	if got := w.fake.called("sendMessage") - tries; got != 3 {
		t.Fatalf("попыток дайджеста за час: %d, ждали 3", got)
	}
	if len(when) != 3 || when[0] != 0 || when[1] != time.Minute || when[2] != 6*time.Minute {
		t.Errorf("попытки должны идти с растущей паузой (сразу, +1 мин, ещё +5 мин): %v", when)
	}
	// на следующий день — заново, и удачный дайджест отмечается
	w.fake.setRespond(nil)
	next := at.Add(24 * time.Hour)
	if n, err := w.bot.DigestTick(w.ctx, next); err != nil || n != 1 {
		t.Fatalf("дайджест на следующий день: n=%d err=%v", n, err)
	}
	if n, _ := w.bot.DigestTick(w.ctx, next.Add(time.Minute)); n != 0 {
		t.Fatal("дайджест дважды в день")
	}
}

// T6: текст режется по границам строк, длина считается в единицах UTF-16, как у Telegram.
func TestSplitText(t *testing.T) {
	if got := splitText("коротко\nи ясно", 100); len(got) != 1 || got[0] != "коротко\nи ясно" {
		t.Errorf("короткий текст — одной частью: %q", got)
	}
	var lines []string
	for i := 0; i < 50; i++ {
		lines = append(lines, fmt.Sprintf("строка %02d %s", i, strings.Repeat("ж", 80)))
	}
	text := strings.Join(lines, "\n")
	parts := splitText(text, 1000)
	if len(parts) < 5 || strings.Join(parts, "\n") != text {
		t.Fatalf("части должны собираться обратно по переводам строк: %d частей", len(parts))
	}
	for i, p := range parts {
		if utf16Len(p) > 1000 || !strings.HasPrefix(p, "строка ") || !strings.HasSuffix(p, "ж") {
			t.Errorf("часть %d: %d единиц, границы %q … %q", i, utf16Len(p), p[:20], p[len(p)-4:])
		}
	}
	// строка длиннее части режется по символам, а не посреди символа
	long := strings.Repeat("я", 2500)
	parts = splitText("шапка\n"+long+"\nхвост", 1000)
	if len(parts) != 4 || parts[0] != "шапка" || parts[1] != strings.Repeat("я", 1000) || parts[1]+parts[2]+parts[3] != long+"\nхвост" {
		t.Fatalf("длинная строка: %d частей", len(parts))
	}
	for i, p := range parts {
		if !utf8.ValidString(p) || utf16Len(p) > 1000 {
			t.Errorf("часть %d: %d единиц, valid=%v", i, utf16Len(p), utf8.ValidString(p))
		}
	}
	// эмодзи — две единицы UTF-16: в часть из 1000 единиц входит 500
	parts = splitText(strings.Repeat("😀", 1200), 1000)
	if len(parts) != 3 || parts[0] != strings.Repeat("😀", 500) || parts[2] != strings.Repeat("😀", 200) {
		t.Fatalf("эмодзи: %d частей", len(parts))
	}
	// пустые строки между абзацами не превращаются в пустые сообщения
	for _, p := range splitText(strings.Repeat("а", 900)+"\n\n\n\n"+strings.Repeat("б", 900), 1000) {
		if strings.TrimSpace(p) == "" {
			t.Error("пустая часть")
		}
	}
	if got := clip("Привет, мир", 6); got != "Приве…" || utf8.RuneCountInString(got) != 6 {
		t.Errorf("clip: %q", got)
	}
	if got := clip("Привет", 6); got != "Привет" {
		t.Errorf("clip ровно по длине: %q", got)
	}
}

// T6: сообщение длиннее лимита уходит несколькими подряд; заголовок письма в уведомлении обрезается.
func TestLongMessageGoesInParts(t *testing.T) {
	w := newWorld(t)
	w.link("bob", 42)
	var lines []string
	for i := 0; i < 150; i++ {
		lines = append(lines, fmt.Sprintf("%03d %s", i, strings.Repeat("щ", 76)))
	}
	text := strings.Join(lines, "\n") // 12 000 символов
	before := w.fake.count()
	w.must(w.bot.SendTo(w.ctx, "bob", text))
	parts := w.fake.textsTo(42, before)
	if len(parts) != 4 || strings.Join(parts, "\n") != text {
		t.Fatalf("длинное сообщение: %d частей", len(parts))
	}
	for i, p := range parts {
		if utf16Len(p) > 4096 {
			t.Errorf("часть %d длиннее лимита Telegram: %d", i, utf16Len(p))
		}
	}

	// реплай на любую часть сообщения о письме находит письмо
	title := strings.TrimSpace(strings.Repeat("Очень длинный заголовок ", 30)) // 719 символов
	file := w.letter("alice", "owner", hub.SendRequest{To: "bob", Slug: "long", Title: title})
	before = w.fake.count()
	w.must(w.bot.sendAbout(w.ctx, 42, text, "work", file))
	w.fake.mu.Lock()
	sent := append([]map[string]any(nil), w.fake.sent[before:]...)
	w.fake.mu.Unlock()
	if len(sent) != 4 {
		t.Fatalf("sendAbout: %d частей", len(sent))
	}
	for _, m := range sent {
		if slug, f, _ := w.st.TelegramMsg(w.ctx, 42, m["message_id"].(int64)); slug != "work" || f != file {
			t.Errorf("часть %v не привязана к письму: %s:%s", m["message_id"], slug, f)
		}
	}

	// уведомление: заголовок не длиннее maxTitle и с многоточием, ссылка цела
	w.must(w.bot.NotifyTick(w.ctx))
	note := strings.Split(w.lastText(), "\n")
	if len(note) < 3 || utf8.RuneCountInString(note[1]) != maxTitle || !strings.HasSuffix(note[1], "…") || !strings.HasPrefix(note[1], "Очень длинный заголовок Очень") {
		t.Errorf("заголовок в уведомлении: %q", note)
	}
	if note[2] != "https://x.test/h/work/m/"+file {
		t.Errorf("ссылка в уведомлении: %q", note[2])
	}
	if txt := w.say(42, "/inbox"); utf8.RuneCountInString(strings.Split(txt, "\n")[0]) > maxTitle+60 {
		t.Errorf("/inbox с длинным заголовком: %q", txt)
	}
}

// T7: паника в обработке апдейта не роняет цикл, offset лежит в базе и переживает рестарт.
func TestRunSurvivesPanicAndKeepsOffset(t *testing.T) {
	w := newWorld(t)
	logged := captureLog(t)
	w.link("bob", 42)
	w.link("alice", 43)
	w.must(w.st.SetAccount(w.ctx, "alice", "team", -1, true, false)) // администратору /stats отвечает по svc.Presence
	presence := w.svc.Presence
	w.svc.Presence = nil // «ядовитый» апдейт: /stats разыменует nil
	w.fake.mu.Lock()
	w.fake.updates = []update{
		{ID: 501, Message: private(43, 10, "/stats")},
		{ID: 502, Message: private(42, 11, "/hubs")},
	}
	w.fake.mu.Unlock()

	run := func(b *Bot, until func() bool) {
		t.Helper()
		ctx, cancel := context.WithCancel(w.ctx)
		done := make(chan error, 1)
		go func() { done <- b.Run(ctx) }()
		deadline := time.Now().Add(10 * time.Second)
		for !until() && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run: %v", err)
		}
		if !until() {
			t.Fatal("бот не дошёл до ожидаемого состояния")
		}
	}
	before := w.fake.count()
	run(w.bot, func() bool {
		got := w.fake.textsTo(42, before)
		return len(got) > 0 && strings.Contains(got[0], "work — Work")
	})
	if !strings.Contains(logged.String(), "telegram: паника (апдейт 501)") || !strings.Contains(logged.String(), "bot.go") {
		t.Errorf("паника должна попасть в журнал со стеком: %q", logged.String())
	}
	if got := w.fake.textsTo(43, before); len(got) != 0 {
		t.Errorf("на ядовитый апдейт ответа быть не должно: %q", got)
	}
	if off, err := w.st.TelegramOffset(w.ctx, 123456); err != nil || off != 503 {
		t.Fatalf("offset в базе: %d, %v; ждали 503", off, err)
	}
	if off, _ := w.st.TelegramOffset(w.ctx, 777); off != 0 {
		t.Errorf("у другого бота свой offset: %d", off)
	}

	// рестарт: новый бот продолжает с сохранённого места — ядовитый апдейт не приходит и не обрабатывается снова
	w.svc.Presence = presence
	w.fake.mu.Lock()
	w.fake.offsets = nil
	w.fake.mu.Unlock()
	before = w.fake.count()
	again := New(w.svc, testToken, "https://x.test")
	again.api = w.url
	run(again, func() bool {
		w.fake.mu.Lock()
		defer w.fake.mu.Unlock()
		return len(w.fake.offsets) >= 2
	})
	w.fake.mu.Lock()
	first := w.fake.offsets[0]
	w.fake.mu.Unlock()
	if first != 503 {
		t.Errorf("после рестарта getUpdates пришёл с offset %d, ждали 503", first)
	}
	if w.fake.count() != before {
		t.Errorf("после рестарта старые апдейты обработаны снова: %q", w.fake.textsTo(43, before))
	}

	// guard сам по себе: паника не выходит наружу, секреты в журнал не попадают
	guard("проверка", func() { panic("Post https://api.telegram.org/bot" + testToken + "/sendMessage: boom") })
	if strings.Contains(logged.String(), "TEST-TOKEN") || !strings.Contains(logged.String(), "паника (проверка)") {
		t.Errorf("журнал паники: %q", logged.String())
	}
}

// T8: личность в боте — чат, поэтому команды и привязка — только в личном чате.
func TestGroupChatIsNotAnIdentity(t *testing.T) {
	w := newWorld(t)
	code, err := w.st.NewTelegramCode(w.ctx, "bob", "link", time.Hour)
	w.must(err)
	group := func(text string) *message {
		m := &message{ID: 1, Text: text}
		m.Chat.ID, m.Chat.Type = -100500, "supergroup"
		return m
	}
	w.bot.handle(w.ctx, group("/start "+code))
	if last := w.fake.last(); last == nil || last["chat_id"].(float64) != -100500 || !strings.Contains(last["text"].(string), "только в личном чате") || strings.Contains(last["text"].(string), "\n") {
		t.Fatalf("/start в группе: %v", last)
	}
	if chat, _ := w.st.TelegramChat(w.ctx, "bob"); chat != nil {
		t.Fatalf("группа привязалась к аккаунту: %+v", chat)
	}
	if h, _ := w.st.TelegramHandle(w.ctx, -100500); h != "" {
		t.Fatalf("группа стала личностью %s", h)
	}

	// болтовня, файлы и команды чужим ботам — молча; команда нашему боту по имени — тот же ответ
	before := w.fake.count()
	w.bot.handle(w.ctx, group("всем привет"))
	w.bot.handle(w.ctx, group("/inbox@otherbot"))
	doc := group("")
	doc.Document = &tgFile{FileID: "doc1", FileName: "a.txt", Size: 5}
	w.bot.handle(w.ctx, doc)
	if w.fake.count() != before {
		t.Fatalf("бот шумит в группе: %q", w.fake.textsTo(-100500, before))
	}
	w.bot.handle(w.ctx, group("/inbox@TestBot"))
	if w.fake.count() != before+1 || !strings.Contains(w.lastText(), "только в личном чате") {
		t.Fatalf("команда боту по имени в группе: %q", w.fake.textsTo(-100500, before))
	}
	untyped := &message{ID: 2, Text: "/inbox"} // тип чата не пришёл — личным не считаем
	untyped.Chat.ID = 42
	w.bot.handle(w.ctx, untyped)
	if !strings.Contains(w.lastText(), "только в личном чате") {
		t.Fatalf("чат без типа: %q", w.lastText())
	}

	// код в группе не сгорел: в личном чате привязка проходит, группе уже привязанный аккаунт не подчиняется
	if txt := w.say(42, "/start "+code); !strings.Contains(txt, "аккаунта bob") {
		t.Fatalf("привязка в личном чате: %q", txt)
	}
	w.must(w.st.LinkTelegram(w.ctx, "bob", -100500, "")) // привязка, оставшаяся с прежних времён
	w.bot.handle(w.ctx, group("/send alice Привет из группы"))
	if !strings.Contains(w.lastText(), "только в личном чате") {
		t.Fatalf("команда из привязанной группы: %q", w.lastText())
	}
	if msgs, _ := w.st.ListMessages(w.ctx, "work", 50); len(msgs) != 0 {
		t.Fatalf("из группы ушло письмо: %+v", msgs)
	}
}

// T9: /done реплаем на уведомление и /done хаб:файл — от имени человека, по правилам валидатора.
func TestDoneFromTelegram(t *testing.T) {
	w := newWorld(t)
	w.must(w.svc.Register(w.ctx, "carol", "Carol", "c@x"))
	w.must(w.svc.AddMember(w.ctx, "work", "carol", "member"))
	w.must(w.bot.NotifyTick(w.ctx))
	w.link("bob", 42)
	w.link("alice", 43)
	w.link("carol", 44)
	status := func(file string) string {
		t.Helper()
		row, err := w.st.GetMessage(w.ctx, "work", file)
		if err != nil || row == nil {
			t.Fatalf("письмо %s: %v", file, err)
		}
		return row.Status
	}

	first := w.letter("alice", "owner", hub.SendRequest{To: "bob", Slug: "build", Title: "Почини сборку"})
	w.must(w.bot.NotifyTick(w.ctx))
	note := w.fake.last()
	if note["chat_id"].(float64) != 42 || !strings.Contains(note["text"].(string), "Почини сборку") || !strings.Contains(note["text"].(string), "/done") {
		t.Fatalf("уведомление о задаче должно подсказывать /done: %v", note)
	}
	if txt := w.say(42, "/help"); !strings.Contains(txt, "/done <хаб:файл>") {
		t.Errorf("/help без /done: %q", txt)
	}
	if txt := w.say(42, "/done"); !strings.Contains(txt, "Так: /done") {
		t.Errorf("/done без письма: %q", txt)
	}
	stray := private(42, 2, "/done")
	stray.ReplyTo = &message{ID: 999999}
	w.bot.handle(w.ctx, stray)
	if !strings.Contains(w.lastText(), "не про задачу") {
		t.Errorf("/done реплаем на постороннее сообщение: %q", w.lastText())
	}
	if txt := w.say(42, "/done work:20260101-000000_alice_nope.md"); !strings.Contains(txt, "Не закрыто: ") {
		t.Errorf("/done несуществующего письма: %q", txt)
	}

	// посторонний участник закрыть не может: решает валидатор, как на сайте
	if txt := w.say(44, "/done work:"+first); !strings.Contains(txt, "Не закрыто: ") || !strings.Contains(txt, "адресат или автор") {
		t.Errorf("/done чужой задачи: %q", txt)
	}
	if status(first) != "open" {
		t.Fatal("чужая задача закрылась")
	}

	// адресат — реплаем на уведомление
	done := private(42, 3, "/done")
	done.ReplyTo = &message{ID: note["message_id"].(int64)}
	before := w.fake.count()
	w.bot.handle(w.ctx, done)
	if txt := w.lastText(); !strings.Contains(txt, "Задача закрыта: Почини сборку") || !strings.Contains(txt, "work:"+first) {
		t.Fatalf("/done реплаем: %q", txt)
	}
	if status(first) != "done" {
		t.Fatal("задача должна быть закрыта")
	}
	w.must(w.bot.NotifyTick(w.ctx))
	if got := w.fake.textsTo(43, before); len(got) != 1 || !strings.Contains(got[0], "твоя задача закрыта") {
		t.Errorf("автор должен узнать о закрытии: %q", got)
	}
	w.bot.handle(w.ctx, done)
	if !strings.Contains(w.lastText(), "Не закрыто: ") || !strings.Contains(w.lastText(), "закрыта") {
		t.Errorf("повторный /done: %q", w.lastText())
	}

	// по имени файла; автор отзывает свою задачу; заметку закрыть нельзя
	second := w.letter("alice", "owner", hub.SendRequest{To: "bob", Slug: "docs", Title: "Допиши доку"})
	if txt := w.say(42, "/done work:"+second); !strings.Contains(txt, "Задача закрыта: Допиши доку") || status(second) != "done" {
		t.Errorf("/done хаб:файл: %q", txt)
	}
	third := w.letter("alice", "owner", hub.SendRequest{To: "carol", Slug: "recall", Title: "Передумала"})
	if txt := w.say(43, "/done "+third); !strings.Contains(txt, "Задача закрыта: Передумала") || status(third) != "done" {
		t.Errorf("/done автором без хаба: %q", txt)
	}
	memo := w.letter("alice", "owner", hub.SendRequest{To: "bob", Kind: "note", Slug: "memo", Title: "К сведению", Ref: "https://x.test/doc"})
	if txt := w.say(42, "/done work:"+memo); !strings.Contains(txt, "Не закрыто: ") {
		t.Errorf("/done заметки: %q", txt)
	}

	// задача всем подсказки не несёт: закрыть её без взятия адресат не может
	before = w.fake.count()
	w.letter("alice", "owner", hub.SendRequest{To: "all", Slug: "everyone", Title: "Кто-нибудь"})
	w.must(w.bot.NotifyTick(w.ctx))
	if got := w.fake.textsTo(42, before); len(got) != 1 || strings.Contains(got[0], "/done") {
		t.Errorf("уведомление о задаче всем: %q", got)
	}
}

// T10, T11: вид письма не зависит от написания; агент в подписи отправителя назван явно.
func TestKindAndSender(t *testing.T) {
	for kind, want := range map[string]bool{"note": true, "message": true, "": true, "task": false} {
		if isNote(kind) != want {
			t.Errorf("isNote(%q) = %v", kind, !want)
		}
	}
	for _, c := range []struct{ handle, project, want string }{
		{"greevex", "project-gd1", "greevex · агент project-gd1"},
		{"alice", "", "alice"},
	} {
		if got := sender(c.handle, c.project); got != c.want {
			t.Errorf("sender(%q, %q) = %q", c.handle, c.project, got)
		}
	}
	for id, want := range map[string]string{"greevex/project-gd1": "greevex · агент project-gd1", "bob": "bob", "": ""} {
		if got := who(id); got != want {
			t.Errorf("who(%q) = %q", id, got)
		}
	}
}

func TestAgentSignature(t *testing.T) {
	w := newWorld(t)
	w.link("bob", 42)
	w.link("alice", 43)
	repo, err := w.svc.Open("work")
	w.must(err)
	unlock := w.svc.Lock("work")
	_, err = w.svc.AddProject(w.ctx, "work", repo, hub.Identity{Handle: "alice", Kind: "device", Role: "owner"}, "api", "", "", "")
	if err == nil {
		_, err = w.svc.AddProject(w.ctx, "work", repo, hub.Identity{Handle: "bob", Kind: "device", Role: "member"}, "api", "", "", "")
	}
	unlock()
	w.must(err)
	w.must(w.bot.NotifyTick(w.ctx))

	// письмо от агента alice/api человеку bob
	file := w.letter("alice", "owner", hub.SendRequest{To: "bob", Slug: "since", Title: "Проверь since", Project: "api"})
	w.must(w.bot.NotifyTick(w.ctx))
	for what, txt := range map[string]string{
		"уведомление": w.lastText(),
		"/inbox":      w.say(42, "/inbox"),
		"/read":       w.say(42, "/read work:"+file),
		"/search":     w.say(42, "/search alice/api"), // искать по прежнему написанию можно
		"/digest":     w.say(42, "/digest"),
	} {
		if !strings.Contains(txt, "alice · агент api") || strings.Contains(txt, "alice/api") {
			t.Errorf("%s: агент должен быть назван явно: %q", what, txt)
		}
	}

	// задачу из очереди взял агент bob/api — автору пишем «bob · агент api»
	queued := w.letter("alice", "owner", hub.SendRequest{To: "@api", Slug: "queue", Title: "В очередь"})
	w.must(w.bot.NotifyTick(w.ctx))
	before := w.fake.count()
	unlock = w.svc.Lock("work")
	_, err = w.svc.Move(w.ctx, "work", repo, hub.Identity{Handle: "bob", Kind: "device", Role: "member"}, queued, hub.MoveAction("claim"), "api")
	unlock()
	w.must(err)
	w.must(w.bot.NotifyTick(w.ctx))
	if got := w.fake.textsTo(43, before); len(got) != 1 || !strings.Contains(got[0], "bob · агент api взял твою задачу") {
		t.Errorf("уведомление о взятии: %q", got)
	}
	if txt := w.say(43, "/search очередь"); !strings.Contains(txt, "(в работе: bob · агент api)") {
		t.Errorf("/search взятой задачи: %q", txt)
	}
}

// Заметки бот присылает только тому, кто попросил: /notes on.
func TestNotesOptIn(t *testing.T) {
	w := newWorld(t)
	w.link("bob", 42)
	w.must(w.bot.NotifyTick(w.ctx))
	note := func(slug, title string) []string {
		before := w.fake.count()
		w.letter("alice", "owner", hub.SendRequest{To: "bob", Slug: slug, Title: title, Kind: "note"})
		w.must(w.bot.NotifyTick(w.ctx))
		return w.fake.textsTo(42, before)
	}
	if got := note("n1", "Первая"); len(got) != 0 {
		t.Errorf("заметка пришла без спроса: %q", got)
	}
	w.say(42, "/notes on")
	if got := note("n2", "Вторая"); len(got) != 1 || !strings.Contains(got[0], "заметка от alice") || strings.Contains(got[0], "/done") {
		t.Errorf("после /notes on: %q", got)
	}
	w.say(42, "/notes off")
	if got := note("n3", "Третья"); len(got) != 0 {
		t.Errorf("после /notes off: %q", got)
	}
}
