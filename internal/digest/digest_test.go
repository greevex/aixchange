package digest

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/store"
)

type letter struct{ to, subject, body, off string }

type fakeMail struct {
	sent []letter
	err  error
}

func (f *fakeMail) SendList(_ context.Context, to, subject, body, off string) error {
	if f.err == nil {
		f.sent = append(f.sent, letter{to, subject, body, off})
	}
	return f.err
}

// Уведомления почтой: молчат, пока человек не включил и не подтвердил адрес; рассказывают один раз и только своё;
// текста письма и заголовка личного письма в них нет; не ушло — повторяем, потом выключаем.
func TestDigest(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := hub.NewService(st, dir, "http://x.test")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, h := range []string{"alice", "bob", "carol"} {
		must(svc.Register(ctx, h, h, h+"@x.test"))
	}
	must(svc.CreateHub(ctx, "work", "", "", "alice", false))
	must(svc.AddMember(ctx, "work", "bob", "member"))
	must(svc.AddMember(ctx, "work", "carol", "member"))
	send := func(slug, to, kind, title string) {
		t.Helper()
		repo, err := svc.Open(slug)
		must(err)
		unlock := svc.Lock(slug)
		defer unlock()
		role := "owner"
		if slug != "work" {
			role = "member"
		}
		_, err = svc.Send(ctx, slug, repo, hub.Identity{Handle: "alice", Kind: "device", Role: role}, hub.SendRequest{To: to, Kind: kind, Slug: "s", Title: title, Body: "СЕКРЕТНЫЙ ТЕКСТ"})
		must(err)
	}
	m := &fakeMail{}
	d := &Digest{Svc: svc, Mail: m, URL: "http://x.test", Off: func(h string) string { return "http://x.test/mail/off/" + h }}
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.Local)
	tick := func(want int) {
		t.Helper()
		if n := d.Tick(ctx, now); n != want || len(m.sent) != want {
			t.Fatalf("ушло %d (%d), ждали %d: %+v", n, len(m.sent), want, m.sent)
		}
		now = now.Add(16 * time.Minute)
	}
	send("work", "bob", "task", "До включения")
	tick(0)
	must(st.SetMailMode(ctx, "bob", store.MailSoon))
	send("work", "bob", "task", "Первая")
	tick(0) // адрес не подтверждён
	must(st.ConfirmEmail(ctx, "bob", "bob@x.test"))
	send("work", "carol", "task", "Чужая")
	send("work", "all", "note", "Всем")
	direct, err := svc.DirectHub(ctx, "alice", "bob")
	must(err)
	must(st.SaveMailCursors(ctx, "bob", map[string]int64{direct: 0}, false, now))
	send(direct, "bob", "task", "Личный заголовок")
	m.err = errors.New("ящик недоступен")
	tick(0)
	m.err = nil
	tick(1)
	got := m.sent[0]
	if got.to != "bob@x.test" || got.subject != "aixchange: 3 новых письма" || got.off != "http://x.test/mail/off/bob" {
		t.Errorf("письмо: %+v", got)
	}
	for _, w := range []string{"Первая", "Всем", "личное письмо от alice", "http://x.test/h/work/m/", "Выключить: http://x.test/mail/off/bob"} {
		if !strings.Contains(got.body, w) {
			t.Errorf("нет «%s»:\n%s", w, got.body)
		}
	}
	for _, w := range []string{"СЕКРЕТНЫЙ", "Чужая", "Личный заголовок", "До включения"} {
		if strings.Contains(got.body, w) {
			t.Errorf("лишнее «%s»:\n%s", w, got.body)
		}
	}
	m.sent = nil
	tick(0) // второй раз о том же не пишем
	// раз в день: только утром и только раз
	must(st.SetMailMode(ctx, "bob", store.MailDaily))
	send("work", "bob", "task", "Завтрашняя")
	now = time.Date(2026, 12, 23, 7, 0, 0, 0, time.Local)
	tick(0)
	now = time.Date(2026, 12, 23, 9, 1, 0, 0, time.Local)
	tick(1)
	send("work", "bob", "task", "Поздняя")
	if n := d.Tick(ctx, now); n != 0 {
		t.Error("вторая сводка за день")
	}
	// сменил почту — подтверждение не действует; отключён — не пишем
	must(st.SetAccountEmail(ctx, "bob", "other@x.test"))
	now = now.AddDate(0, 0, 1)
	if n := d.Tick(ctx, now); n != 0 {
		t.Error("письмо на неподтверждённый адрес")
	}
	must(st.ConfirmEmail(ctx, "bob", "other@x.test"))
	// адрес умер — после череды неудач выключаемся
	m.err = errors.New("нет такого ящика")
	for i := 0; i < maxFails; i++ {
		d.Tick(ctx, now)
	}
	if p := st.MailPref(ctx, "bob"); p.Mode != store.MailOff {
		t.Errorf("не выключились: %+v", p)
	}
}
