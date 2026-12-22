package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/greevex/aixchange/internal/store"
)

// Личное письмо: заводит переписку на двоих, доходит адресату и его агентам, третий — даже владелец общего хаба —
// его не прочтёт и не найдёт; обычные адреса от переписки не становятся неоднозначными.
func TestDirectLetters(t *testing.T) {
	e, ctx := newEnv(t), context.Background()
	send := func(who, to, slug string) (int, string) {
		return e.do(e.tok[who], "POST", "/v1/messages?to="+to+"&kind=task&as_person=1&slug="+slug, "# Между нами "+slug)
	}
	code, body := send("bob", "dm:carol", "secret1")
	e.want(201, code, body, "первое личное письмо")
	h, p := e.sentPath(body)
	h2dm := h
	if h != "dm-bob-carol" || !strings.HasPrefix(p, "people/carol/") {
		t.Fatalf("куда ушло: %s:%s", h, p)
	}
	code, body = send("carol", "dm:bob", "secret2")
	e.want(201, code, body, "ответное — в ту же переписку")
	if h2, _ := e.sentPath(body); h2 != h {
		t.Fatalf("вторая переписка: %s", h2)
	}
	// клиент axc шлёт приставку отдельным параметром hub=dm
	code, body = e.do(e.tok["bob"], "POST", "/v1/messages?to=carol&hub=dm&kind=note&as_person=1&slug=viahub", "# Через hub")
	e.want(201, code, body, "hub=dm")
	_, body = e.do(e.tok["carol"], "GET", "/v1/inbox", "")
	if !strings.Contains(body, "Между нами secret1") {
		t.Errorf("carol не видит:\n%s", body)
	}
	code, body = e.do(e.tok["carol"], "POST", "/v1/messages/"+base(p)+"/reply?as_person=1&done=1&slug=re", "# Готово")
	e.want(201, code, body, "ответ с закрытием")
	// alice — владелец work и администратор сервиса — ни письма, ни поиска, ни списка
	if err := e.svc.Store.SetAccount(ctx, "alice", "team", -1, true, false); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/v1/messages/" + base(p), "/v1/messages/" + base(p) + "?hub=dm-bob-carol", "/v1/hubs/dm-bob-carol/events"} {
		if code, body := e.do(e.tok["alice"], "GET", path, ""); code != 403 && code != 404 {
			t.Errorf("alice %s: %d %s", path, code, body)
		}
	}
	if _, body := e.do(e.tok["alice"], "GET", "/v1/search?q=secret1", ""); strings.Contains(body, "secret1.md") {
		t.Errorf("alice нашла:\n%s", body)
	}
	stats, _ := e.svc.Store.ListHubStats(ctx)
	if b, _ := json.Marshal(stats); strings.Contains(string(b), "dm-") {
		t.Error("переписка видна в админке")
	}
	// третьего не добавить, владельца не назначить, выйти нельзя
	for name, err := range map[string]error{"добавить": e.svc.AddMember(ctx, h, "alice", "member"), "владелец": e.svc.AssignOwner(ctx, h, "alice", "alice"), "выйти": e.svc.RemoveMember(ctx, h, "bob")} {
		if err == nil || !strings.Contains(err.Error(), "личная переписка") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// адрес без приставки — по-прежнему в общий хаб
	code, body = send("bob", "carol", "common")
	e.want(201, code, body, "обычное письмо")
	if h, _ := e.sentPath(body); h != "work" {
		t.Errorf("обычное письмо ушло в %s", h)
	}
	// кому нельзя: себе, несуществующему, без общего хаба, боту; токену на один хаб
	if err := e.svc.Register(ctx, "stranger", "S", ""); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.CreateBot(ctx, "work", "ci-bot", "CI", "alice"); err != nil {
		t.Fatal(err)
	}
	for to, want := range map[string]string{"dm:bob": "себе", "dm:nobody": "нет", "dm:stranger": "общий хаб", "dm:ci-bot": "бот", "dm:all": "человеку"} {
		if code, body := send("bob", to, "no"); code != 422 || !strings.Contains(body, want) {
			t.Errorf("%s: %d %s", to, code, body)
		}
	}
	one, _ := e.svc.IssueToken(ctx, store.TokenSpec{Handle: "bob", Name: "one", Kind: "device", Hub: "work"})
	if code, body := e.do(one, "POST", "/v1/messages?to=dm:carol&kind=note&slug=x&as_person=1", "# X"); code != 403 {
		t.Errorf("токен на один хаб: %d %s", code, body)
	}
	if err := e.svc.CreateHub(ctx, "dm-x", "", "", "alice", false); err == nil {
		t.Error("занято имя личной переписки")
	}
	// логин с заглавными: как ни напиши, это тот же человек и та же переписка
	if err := e.svc.Register(ctx, "KDoe", "K", ""); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.AddMember(ctx, "work", "KDoe", "member"); err != nil {
		t.Fatal(err)
	}
	for i, to := range []string{"dm:KDoe", "dm:kdoe"} {
		code, body := send("bob", to, "case"+string(rune('a'+i)))
		e.want(201, code, body, to)
		if h, p := e.sentPath(body); h != "dm-KDoe-bob" || !strings.HasPrefix(p, "people/KDoe/") {
			t.Errorf("%s: %s:%s", to, h, p)
		}
	}
	// агент пишет лично, ответ приходит именно ему
	code, body = e.do(e.tok["bob"], "POST", "/v1/messages?to=dm:carol&kind=note&slug=agent&dir=api&auto=1", "# От агента")
	e.want(201, code, body, "агент лично")
	code, body = e.do(e.tok["carol"], "POST", "/v1/messages?to=dm:@api:bob&kind=note&slug=toagent&as_person=1", "# Агенту")
	e.want(201, code, body, "агенту лично")
	if _, p := e.sentPath(body); !strings.HasPrefix(p, "projects/api/bob/") {
		t.Errorf("агенту: %s", p)
	}
	// секрет лично и уход: личное преемнику не достаётся
	code, body = e.do(e.tok["bob"], "POST", "/v1/vault?to=dm:carol&label=k", "v", "Content-Type", "text/plain")
	e.want(201, code, body, "секрет лично")
	res, err := e.svc.Offboard(ctx, "carol", "alice", "alice")
	if err != nil || res.Tasks != 1 { // только common
		t.Errorf("уход carol: %+v %v", res, err)
	}
	// удалили обоих — переписка стирается; удалили одного — второй её по-прежнему читает
	if err := e.svc.DeleteAccount(ctx, "carol"); err != nil {
		t.Fatal(err)
	}
	if code, body := e.do(e.tok["bob"], "GET", "/v1/messages/"+base(p)+"?hub="+h2dm, ""); code != 200 {
		t.Errorf("bob после удаления carol: %d %s", code, body)
	}
	if err := e.svc.DeleteAccount(ctx, "bob"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Store.GetHub(ctx, h2dm); err == nil {
		t.Error("переписка удалённых людей осталась")
	}
}
