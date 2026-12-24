package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/greevex/aixchange/internal/store"
)

const (
	inAPI   = "&dir=api&repo=git%40example.test%3Ateam%2Fapi.git&auto=1"
	inWeb   = "&dir=web&repo=git%40example.test%3Ateam%2Fweb.git&auto=1"
	inOther = "&dir=blog&repo=git%40example.test%3Ame%2Fblog.git&auto=1" // проект ни в одном хабе не заведён
)

// quietEnv — bob работает в api и web хаба work, а ещё у него есть посторонний репозиторий blog.
func quietEnv(t *testing.T) *env {
	e := newEnv(t)
	for _, q := range []string{inAPI, inWeb} {
		code, body := e.do(e.tok["bob"], "POST", "/v1/hubs/work/messages?to=alice&slug=hi&kind=note&strict=1"+q, "# Я на связи")
		e.want(201, code, body, "агент bob")
	}
	for _, q := range []string{inAPI, inWeb, inOther} { // первые сессии: подсказки и льгота нового агента — позади
		e.do(e.tok["bob"], "GET", "/v1/inbox?scope=start"+q, "")
	}
	return e
}

func (e *env) letter(from, to, slug, kind, title string) string {
	e.t.Helper()
	code, body := e.do(e.tok[from], "POST", "/v1/hubs/work/messages?as_person=1&to="+to+"&slug="+slug+"&kind="+kind, "# "+title)
	e.want(201, code, body, "письмо "+slug)
	_, p := e.sentPath(body)
	return p
}

func (e *env) silent(tok, path, what string) {
	e.t.Helper()
	if code, body := e.do(tok, "GET", path, ""); code != 204 {
		e.t.Errorf("%s: код %d, ожидалась тишина (204)\n%s", what, code, body)
	}
}

func (e *env) says(tok, path, what string, parts ...string) string {
	e.t.Helper()
	code, body := e.do(tok, "GET", path, "")
	e.want(200, code, body, what)
	for _, p := range parts {
		if !strings.Contains(body, p) {
			e.t.Errorf("%s: нет «%s»\n%s", what, p, body)
		}
	}
	return body
}

// Письмо звучит один раз: ни следующая сессия, ни сессия после сжатия контекста его не повторяют.
func TestSessionStartDoesNotRepeat(t *testing.T) {
	e := quietEnv(t)
	bob := e.tok["bob"]
	e.silent(bob, "/v1/inbox?scope=start"+inAPI, "старт без новостей")
	e.letter("alice", "@api:bob", "fix", "task", "Поправь схему")
	e.letter("alice", "@api:bob", "fyi", "note", "Схема переехала")
	e.says(bob, "/v1/inbox?scope=start"+inAPI, "первая сессия", "2 новых письма", "Поправь схему", "Схема переехала")
	e.silent(bob, "/v1/inbox?scope=start"+inAPI, "вторая сессия")
	e.silent(bob, "/v1/inbox?scope=open"+inAPI, "сессия старого клиента")
	e.silent(bob, "/v1/inbox?scope=new"+inAPI, "сообщение человека")
	// по просьбе — всё открытое
	e.says(bob, "/v1/inbox?x=1"+inAPI, "axc inbox", "Поправь схему", "Схема переехала")
}

// Письмо человеку: в чужом проекте о нём говорят один раз на все сессии, агент проекта этого хаба видит его сам.
func TestLetterToPersonToldOnce(t *testing.T) {
	e := quietEnv(t)
	bob := e.tok["bob"]
	e.letter("alice", "bob", "access", "task", "Дай доступ")
	body := e.says(bob, "/v1/inbox?scope=start"+inOther, "посторонний проект", "1 новое письмо твоему человеку", "Дай доступ")
	if strings.Contains(body, "не заведён") {
		t.Errorf("подсказка про проект повторилась:\n%s", body)
	}
	e.silent(bob, "/v1/inbox?scope=start"+inOther, "посторонний проект, вторая сессия")
	e.silent(e.token("bob", "desktop", ""), "/v1/inbox?scope=start"+inOther, "посторонний проект на другом устройстве")
	body = e.says(bob, "/v1/inbox?scope=start"+inAPI, "свой проект хаба", "1 новое письмо (", "Дай доступ")
	if strings.Contains(body, "твоему человеку") {
		t.Errorf("агент хаба должен видеть письмо как своё:\n%s", body)
	}
	e.silent(bob, "/v1/inbox?scope=start"+inAPI, "свой проект, вторая сессия")
}

// Обратный порядок: письмо уже видел агент хаба — посторонний проект молчит.
func TestLetterSeenByAgentIsNotNewsElsewhere(t *testing.T) {
	e := quietEnv(t)
	bob := e.tok["bob"]
	e.letter("alice", "all", "news", "note", "Релиз 2.3")
	e.says(bob, "/v1/inbox?scope=new"+inAPI, "свой проект", "Релиз 2.3")
	e.silent(bob, "/v1/inbox?scope=start"+inOther, "посторонний проект")
	// у второго агента хаба свой курсор: письмо всем он получит
	e.says(bob, "/v1/inbox?scope=start"+inWeb, "второй агент", "Релиз 2.3")
}

// Письма агентам в других проектах: счётчик называет проект и звучит один раз; прочитанное ими не считается.
func TestOthersToldOnce(t *testing.T) {
	e := quietEnv(t)
	bob := e.tok["bob"]
	p := e.letter("alice", "@web:bob", "a", "note", "Для web")
	e.letter("alice", "@web:bob", "b", "note", "Ещё для web")
	body := e.says(bob, "/v1/inbox?scope=start"+inAPI, "api", "новое твоим агентам в других проектах: work @web — 2")
	if strings.Contains(body, "Для web") {
		t.Errorf("письма чужого проекта показаны строками:\n%s", body)
	}
	e.silent(bob, "/v1/inbox?scope=start"+inAPI, "api, вторая сессия")
	e.silent(bob, "/v1/inbox?scope=start"+inOther, "посторонний проект")
	code, body := e.do(bob, "POST", "/v1/messages/"+base(p)+"/seen?hub=work"+inWeb, "")
	e.want(200, code, body, "web прочёл")
	e.says(bob, "/v1/inbox?x=1"+inAPI, "axc inbox", "твоим агентам в других проектах: work @web — 1")
	// своё письмо своему же агенту человеку не новость
	code, body = e.do(bob, "POST", "/v1/hubs/work/messages?to=%40web%3Abob&slug=handoff&kind=task&strict=1"+inAPI, "# Передаю")
	e.want(201, code, body, "передача")
	e.silent(bob, "/v1/inbox?scope=new"+inAPI, "сессия, которая сама отправила")
}

// Напоминание о задаче: на 3-й, 7-й, 14-й, 30-й день и дальше раз в 30 дней.
func TestRemindDue(t *testing.T) {
	const day = 24 * time.Hour
	created := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var days []int
	last := created
	for d := 0; d <= 100; d++ { // человек открывает сессию каждый день
		now := created.Add(time.Duration(d)*day + time.Hour)
		if remindDue(created, last, now) {
			days = append(days, d)
		}
		last = now
	}
	want := []int{3, 7, 14, 30, 60, 90}
	if len(days) != len(want) {
		t.Fatalf("напоминания на дни %v, ожидались %v", days, want)
	}
	for i := range want {
		if days[i] != want[i] {
			t.Fatalf("напоминания на дни %v, ожидались %v", days, want)
		}
	}
	if !remindDue(created, created.Add(8*day), created.Add(20*day)) {
		t.Error("пропущенный срок (14-й день) напоминает при следующем входе")
	}
	if remindDue(created, created.Add(31*day), created.Add(59*day)) {
		t.Error("между 30-м и 60-м днём напоминать нечего")
	}
}

func TestReminderOncePerPerson(t *testing.T) {
	e := quietEnv(t)
	bob := e.tok["bob"]
	ctx := context.Background()
	put := func(dir, file, title string, days int) {
		if err := e.svc.Store.Batch(ctx, func(tx *store.Tx) error {
			return tx.UpsertMessage(&store.MessageRow{Hub: "work", File: file, Dir: dir, FromHandle: "alice", ToLabel: "bob", Kind: "task", Title: title,
				Date: time.Now().Add(-time.Duration(days)*24*time.Hour - time.Hour).UTC().Format(time.RFC3339), Status: "open", SeqCreated: 1, SeqUpdated: 1})
		}); err != nil {
			t.Fatal(err)
		}
	}
	put("people/bob", "20261101-000000_alice_old.md", "Старая личная", 7)
	put("projects/web/bob", "20261101-000001_alice_web.md", "Старая для web", 14)
	put("people/bob", "20261101-000002_alice_fresh.md", "Пятый день", 5)
	for _, p := range []string{"", "web"} {
		if err := e.svc.Store.SetReminded(ctx, "bob", "work", p, time.Now().Add(-36*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	body := e.says(bob, "/v1/inbox?scope=start"+inAPI, "api", "напоминание — открыта задача", "Старая личная")
	if strings.Contains(body, "Старая для web") || strings.Contains(body, "Пятый день") {
		t.Errorf("лишнее в напоминании:\n%s", body)
	}
	e.silent(bob, "/v1/inbox?scope=start"+inAPI, "api, вторая сессия")
	body = e.says(bob, "/v1/inbox?scope=start"+inWeb, "web", "Старая для web")
	if strings.Contains(body, "Старая личная") {
		t.Errorf("о задаче человека напомнили дважды:\n%s", body)
	}
}

func TestStartHintsOnce(t *testing.T) {
	e := newEnv(t)
	bob := e.tok["bob"]
	e.says(bob, "/v1/inbox?scope=start"+inOther, "новый репозиторий", "репозиторий «blog» не заведён проектом", "больше не напомню")
	e.silent(bob, "/v1/inbox?scope=start"+inOther, "второй раз")
	// как узнавать о письмах, спрашивают один раз и только вместе с письмом
	e.silent(bob, "/v1/inbox?scope=start&notify=ask"+inOther, "писем нет — предлагать нечего")
	e.letter("alice", "bob", "one", "note", "Раз")
	e.says(bob, "/v1/inbox?scope=start&notify=ask"+inOther, "первое письмо", "axc notify")
	e.letter("alice", "bob", "two", "note", "Два")
	if body := e.says(bob, "/v1/inbox?scope=start&notify=ask"+inOther, "второе письмо", "Два"); strings.Contains(body, "axc notify") {
		t.Errorf("предложение повторилось:\n%s", body)
	}
}

// Повторное подключение устройства не делает старые письма новыми.
func TestReconnectKeepsCursors(t *testing.T) {
	e := quietEnv(t)
	e.letter("alice", "@api:bob", "fix", "task", "Поправь схему")
	e.says(e.tok["bob"], "/v1/inbox?scope=start"+inAPI, "до переподключения", "Поправь схему")
	pc, _, err := e.svc.Store.NewPairingCode(context.Background(), "bob", "", "")
	if err != nil {
		t.Fatal(err)
	}
	code, body := e.do(e.tok["bob"], "POST", "/v1/pair?device_name=laptop&code="+pc, "")
	e.want(200, code, body, "pair")
	e.silent(strings.SplitN(body, "\n", 2)[0], "/v1/inbox?scope=start"+inAPI, "после переподключения")
}

func TestWatchNotices(t *testing.T) {
	e := quietEnv(t)
	bob := e.tok["bob"]
	e.letter("alice", "bob", "before", "note", "До включения")
	e.silent(bob, "/v1/watch?timeout=1", "первый вызов ставит курсор")
	e.letter("alice", "@web:bob", "w", "task", "Для web")
	e.letter("alice", "all", "n", "note", "Всем")
	body := e.says(bob, "/v1/watch?timeout=1", "новые", "Задача от alice → @web:me · work\tДля web\thttp://test.local/h/work/m/", "Заметка от alice → всем · work\tВсем\t")
	if n := strings.Count(strings.TrimSpace(body), "\n"); n != 1 {
		t.Errorf("ожидались две строки:\n%s", body)
	}
	e.silent(bob, "/v1/watch?timeout=1", "повтор")
	// уведомление не съедает письмо у агента, а показ агенту — уведомление
	e.says(bob, "/v1/inbox?scope=new"+inWeb, "агент web", "Для web")
	e.letter("alice", "bob", "x", "note", "Личное")
	e.says(bob, "/v1/inbox?scope=new"+inAPI, "агент api", "Личное")
	e.says(bob, "/v1/watch?timeout=1", "после агента", "Личное")
	// своё письмо не новость, а зов своего агента — новость
	code, body := e.do(bob, "POST", "/v1/hubs/work/messages?to=%40web%3Abob&slug=h&kind=task&strict=1"+inAPI, "# Передаю")
	e.want(201, code, body, "передача")
	e.silent(bob, "/v1/watch?timeout=1", "передача своему агенту")
	code, body = e.do(bob, "POST", "/v1/hubs/work/messages?to=me&slug=e&kind=task&strict=1"+inAPI, "# Нужен человек")
	e.want(201, code, body, "escalate")
	e.says(bob, "/v1/watch?timeout=1", "escalate", "Задача от bob/api → тебе", "Нужен человек")
}

// peek — сигнал открытой сессии: по правилам хука и без сдвига курсоров.
func TestWaitPeek(t *testing.T) {
	e := quietEnv(t)
	bob := e.tok["bob"]
	e.silent(bob, "/v1/inbox/wait?timeout=1&peek=1"+inAPI, "нового нет")
	e.letter("alice", "bob", "a", "note", "Личное")
	for i := 0; i < 2; i++ {
		if body := e.says(bob, "/v1/inbox/wait?timeout=1&peek=1"+inOther, "сигнал", "есть новые письма"); strings.Contains(body, "Личное") {
			t.Errorf("сигнал показал письмо:\n%s", body)
		}
	}
	e.says(bob, "/v1/inbox?scope=new"+inOther, "хук забирает", "Личное")
	e.silent(bob, "/v1/inbox/wait?timeout=1&peek=1"+inOther, "после показа")
	e.letter("alice", "@web:bob", "b", "note", "Для web")
	e.says(bob, "/v1/inbox/wait?timeout=1&peek=1"+inAPI, "письмо соседнему агенту")
	e.says(bob, "/v1/inbox?scope=new"+inAPI, "хук забирает", "work @web — 1")
	e.silent(bob, "/v1/inbox/wait?timeout=1&peek=1"+inOther, "другая сессия уже не будится")
}

func TestNotifySettings(t *testing.T) {
	e := newEnv(t)
	bob := e.tok["bob"]
	e.says(bob, "/v1/notify", "бота нет", "telegram=none")
	code, body := e.do(bob, "POST", "/v1/notify?telegram=link", "")
	e.want(404, code, body, "бота нет")
	e.api.BotName = func() string { return "aix_test_bot" }
	e.says(bob, "/v1/notify", "не привязан", "telegram=off", "bot=aix_test_bot")
	code, body = e.do(bob, "POST", "/v1/notify?telegram=link", "")
	e.want(200, code, body, "ссылка")
	i := strings.Index(body, "link=https://t.me/aix_test_bot?start=")
	if i < 0 {
		t.Fatalf("нет ссылки привязки:\n%s", body)
	}
	ctx := context.Background()
	who, err := e.svc.Store.UseTelegramCode(ctx, strings.TrimSpace(body[i+len("link=https://t.me/aix_test_bot?start="):]), "link")
	if err != nil || who != "bob" {
		t.Fatalf("код привязки: %q, %v", who, err)
	}
	code, body = e.do(bob, "POST", "/v1/notify?telegram=all", "")
	e.want(409, code, body, "чат ещё не привязан")
	if err := e.svc.Store.LinkTelegram(ctx, "bob", 77, "bob"); err != nil {
		t.Fatal(err)
	}
	e.says(bob, "/v1/notify", "привязан", "telegram=tasks")
	for _, v := range []string{"all", "tasks"} {
		code, body = e.do(bob, "POST", "/v1/notify?telegram="+v, "")
		e.want(200, code, body, v)
		if !strings.Contains(body, "telegram="+v) {
			t.Errorf("%s: %s", v, body)
		}
	}
}
