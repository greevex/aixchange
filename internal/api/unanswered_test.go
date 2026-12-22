package api

import (
	"context"
	"strings"
	"testing"
	"time"
)

type alerts struct{ got []string }

func (a *alerts) SendTo(_ context.Context, handle, text string) error {
	a.got = append(a.got, handle+": "+text)
	return nil
}

// Задача проекту без ответа через N дней переходит к владельцу проекта — один раз; взятая, отвеченная, личная и
// с будущим сроком остаётся на месте; выключено — ничего не происходит.
func TestUnansweredTask(t *testing.T) {
	e, ctx := newEnv(t), context.Background()
	al := &alerts{}
	e.svc.Alerts = al
	code, body := e.send(e.tok["bob"], "to=alice&kind=note&slug=reg&dir=api&auto=1", "# Агент") // проект api, владелец bob
	e.want(201, code, body, "проект api")
	files := map[string]string{}
	for slug, q := range map[string]string{"quiet": "to=@api", "agent": "to=@api:bob", "taken": "to=@api", "answered": "to=@api", "person": "to=bob", "later": "to=@api&due=%2B30d"} {
		code, body := e.send(e.tok["carol"], q+"&kind=task&as_person=1&slug="+slug, "# "+slug)
		e.want(201, code, body, slug)
		_, p := e.sentPath(body)
		files[slug] = base(p)
	}
	code, body = e.do(e.tok["bob"], "POST", "/v1/messages/"+files["taken"]+"/claim?project=api", "")
	e.want(200, code, body, "взята")
	code, body = e.do(e.tok["bob"], "POST", "/v1/messages/"+files["answered"]+"/reply?project=api", "# Вопрос")
	e.want(201, code, body, "ответ")
	in8 := time.Now().Add(8 * 24 * time.Hour)
	if n := e.svc.UnansweredTick(ctx, in8); n != 0 {
		t.Fatalf("настройка выключена, а сдвинулось %d", n)
	}
	code, body = e.do(e.tok["alice"], "PATCH", "/v1/hubs/work", `{"escalate_days": 7}`, "Content-Type", "application/json")
	e.want(200, code, body, "настройка")
	if n := e.svc.UnansweredTick(ctx, time.Now()); n != 0 {
		t.Fatalf("срок не прошёл, а сдвинулось %d", n)
	}
	if n := e.svc.UnansweredTick(ctx, in8); n != 2 {
		t.Fatalf("ждали quiet и agent, сдвинулось %d", n)
	}
	dir := func(slug string) string {
		row, _ := e.svc.Store.GetMessage(ctx, "work", files[slug])
		return row.Dir
	}
	for slug, want := range map[string]string{"quiet": "people/bob", "agent": "people/alice", // bob — адресат, поэтому владелец хаба
		"taken": "projects/api/bob", "answered": "projects/api", "person": "people/bob", "later": "projects/api"} {
		if got := dir(slug); got != want {
			t.Errorf("%s: %s, ждали %s", slug, got, want)
		}
	}
	_, body = e.do(e.tok["bob"], "GET", "/v1/inbox?as_person=1", "")
	if !strings.Contains(body, "@api не ответил — теперь твоя") {
		t.Errorf("ящик владельца проекта:\n%s", body)
	}
	if code, body = e.do(e.tok["bob"], "POST", "/v1/messages/"+files["quiet"]+"/done?as_person=1", ""); code != 200 {
		t.Errorf("владелец закрывает переданную: %d %s", code, body)
	}
	if n := e.svc.UnansweredTick(ctx, in8.AddDate(0, 0, 30)); n != 1 || dir("later") != "people/bob" {
		t.Errorf("срок задачи later прошёл — ждали одну её, сдвинулось %d", n)
	}
	if n := e.svc.UnansweredTick(ctx, in8.AddDate(0, 0, 60)); n != 0 {
		t.Errorf("второй раз передано: %d", n)
	}
	got := strings.Join(al.got, "\n")
	if strings.Count(got, "bob: Задача «quiet»") != 1 || !strings.Contains(got, "carol: На твою задачу «quiet»") {
		t.Errorf("сообщения:\n%s", got)
	}
	evs, _ := e.svc.Store.ListEventsSince(ctx, "work", time.Now().Add(-time.Hour))
	n := 0
	for _, ev := range evs {
		if ev.Type == "task.escalated" {
			n++
		}
	}
	if n < 2 {
		t.Errorf("событий task.escalated: %d", n)
	}
}
