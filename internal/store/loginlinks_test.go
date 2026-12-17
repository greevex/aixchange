package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "aixchange.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// Ссылка входа одноразовая, в базе лежит хеш, а не код; вид ограничивает, где код принимается.
func TestLoginLinkOnce(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	code, err := s.NewLoginLink(ctx, "bob", "admin", "alice", "", time.Hour, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(code) < 30 {
		t.Fatalf("код короткий: %q", code)
	}
	var stored string
	if err := s.db.QueryRow(`SELECT hash FROM login_links`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == code || stored != hashToken(code) {
		t.Fatalf("в базе должен лежать хеш кода, а лежит %q", stored)
	}
	l, err := s.PeekLoginLink(ctx, code, "admin", "mail")
	if err != nil || l.Handle != "bob" || l.Kind != "admin" || l.CreatedBy != "alice" {
		t.Fatalf("peek: %+v, %v", l, err)
	}
	if _, err := s.PeekLoginLink(ctx, code, "admin"); err != nil {
		t.Fatal("peek не должен гасить код")
	}
	if _, err := s.UseLoginLink(ctx, code, "email"); !errors.Is(err, ErrNoLoginLink) {
		t.Fatalf("чужой вид не должен подходить: %v", err)
	}
	if l, err = s.UseLoginLink(ctx, " "+code+"\n", "admin", "mail", "device"); err != nil || l.Handle != "bob" {
		t.Fatalf("use: %+v, %v", l, err)
	}
	if _, err := s.UseLoginLink(ctx, code); !errors.Is(err, ErrNoLoginLink) {
		t.Fatalf("второй раз код не должен сработать: %v", err)
	}
	if _, err := s.PeekLoginLink(ctx, code); !errors.Is(err, ErrNoLoginLink) {
		t.Fatalf("использованный код не должен быть виден: %v", err)
	}
	if _, err := s.PeekLoginLink(ctx, "nope"); !errors.Is(err, ErrNoLoginLink) {
		t.Fatalf("неизвестный код: %v", err)
	}
}

// replace гасит прежнюю ссылку того же вида; письма восстановления живут все, пока одно не использовано.
func TestLoginLinkReplaceAndMail(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	a1, _ := s.NewLoginLink(ctx, "bob", "admin", "alice", "", time.Hour, true)
	a2, _ := s.NewLoginLink(ctx, "bob", "admin", "alice", "", time.Hour, true)
	if _, err := s.PeekLoginLink(ctx, a1); err == nil {
		t.Fatal("новая ссылка от админа должна гасить прежнюю")
	}
	m1, _ := s.NewLoginLink(ctx, "bob", "mail", "сам", "", time.Hour, false)
	m2, _ := s.NewLoginLink(ctx, "bob", "mail", "сам", "", time.Hour, false)
	other, _ := s.NewLoginLink(ctx, "carol", "mail", "сам", "", time.Hour, false)
	if n, _ := s.CountLoginLinks(ctx, "bob", "mail", time.Now().Add(-time.Hour)); n != 2 {
		t.Fatalf("писем у bob за час: %d, ждали 2", n)
	}
	links, _ := s.ListLoginLinks(ctx)
	if len(links) != 4 {
		t.Fatalf("живых ссылок %d, ждали 4: %+v", len(links), links)
	}
	if _, err := s.UseLoginLink(ctx, m1, "mail"); err != nil {
		t.Fatalf("первое письмо должно сработать: %v", err)
	}
	if _, err := s.PeekLoginLink(ctx, m2); err == nil {
		t.Fatal("после входа по письму остальные письма аккаунта гаснут")
	}
	if _, err := s.PeekLoginLink(ctx, a2); err != nil {
		t.Fatalf("ссылка от админа — другого вида и остаётся: %v", err)
	}
	if _, err := s.PeekLoginLink(ctx, other); err != nil {
		t.Fatalf("письмо другого аккаунта остаётся: %v", err)
	}
	if n, _ := s.CountLoginLinks(ctx, "bob", "mail", time.Now().Add(-time.Hour)); n != 0 {
		t.Fatalf("использованные письма из счёта выбывают: %d", n)
	}
	if n, err := s.RevokeLoginLinks(ctx, "bob", ""); err != nil || n != 1 {
		t.Fatalf("revoke: %d, %v", n, err)
	}
	if _, err := s.PeekLoginLink(ctx, a2); err == nil {
		t.Fatal("отменённая ссылка не должна работать")
	}
	if err := s.DropLoginLink(ctx, other); err != nil {
		t.Fatal(err)
	}
	if links, _ := s.ListLoginLinks(ctx); len(links) != 0 {
		t.Fatalf("после отмены ссылок быть не должно: %+v", links)
	}
}

// Истёкшая ссылка не работает; подтверждение почты несёт адрес и не попадает в список ссылок входа.
func TestLoginLinkExpiryAndEmailKind(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	old, _ := s.NewLoginLink(ctx, "bob", "mail", "сам", "", -time.Minute, false)
	if _, err := s.PeekLoginLink(ctx, old); !errors.Is(err, ErrNoLoginLink) {
		t.Fatalf("истёкшая ссылка: %v", err)
	}
	if _, err := s.UseLoginLink(ctx, old); !errors.Is(err, ErrNoLoginLink) {
		t.Fatalf("истёкшая ссылка не гасится входом: %v", err)
	}
	c1, _ := s.NewLoginLink(ctx, "bob", "email", "bob", "old@example.org", time.Hour, true)
	c2, _ := s.NewLoginLink(ctx, "bob", "email", "bob", "new@example.org", time.Hour, true)
	if _, err := s.PeekLoginLink(ctx, c1, "email"); err == nil {
		t.Fatal("новое подтверждение почты гасит прежнее")
	}
	if l, _ := s.LatestLoginLink(ctx, "bob", "email"); l == nil || l.Data != "new@example.org" {
		t.Fatalf("ждёт подтверждения: %+v", l)
	}
	if l, _ := s.LatestLoginLink(ctx, "carol", "email"); l != nil {
		t.Fatalf("у carol ничего не ждёт: %+v", l)
	}
	if links, _ := s.ListLoginLinks(ctx); len(links) != 0 {
		t.Fatalf("подтверждение почты — не ссылка входа: %+v", links)
	}
	if _, err := s.UseLoginLink(ctx, c2, "admin", "mail", "device"); err == nil {
		t.Fatal("по подтверждению почты войти нельзя")
	}
	if l, err := s.UseLoginLink(ctx, c2, "email"); err != nil || l.Data != "new@example.org" {
		t.Fatalf("подтверждение: %+v, %v", l, err)
	}
}

// Почта аккаунта: смена, поиск без учёта регистра, боты и отключённые не находятся; удаление чистит ссылки.
func TestAccountEmail(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	for _, a := range [][3]string{{"bob", "Bob", "Bob@Example.org"}, {"bob2", "Bob Two", "bob@example.org"}, {"carol", "Carol", "carol@example.org"}, {"dave", "Dave", ""}} {
		if err := s.CreateAccount(ctx, a[0], a[1], a[2]); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.CreateBot(ctx, "ci-bot", "CI", "bob"); err != nil {
		t.Fatal(err)
	}
	accs, err := s.AccountsByEmail(ctx, " BOB@example.ORG ")
	if err != nil || len(accs) != 2 || accs[0].Handle != "bob" || accs[1].Handle != "bob2" {
		t.Fatalf("по почте: %+v, %v", accs, err)
	}
	if accs, _ := s.AccountsByEmail(ctx, ""); len(accs) != 0 {
		t.Fatalf("пустая почта никого не находит (у dave и бота её нет): %+v", accs)
	}
	if err := s.SetAccount(ctx, "bob2", "free", -1, false, true); err != nil {
		t.Fatal(err)
	}
	if accs, _ := s.AccountsByEmail(ctx, "bob@example.org"); len(accs) != 1 || accs[0].Handle != "bob" {
		t.Fatalf("отключённый аккаунт не должен находиться: %+v", accs)
	}
	if err := s.SetAccountEmail(ctx, "dave", "dave@example.org"); err != nil {
		t.Fatal(err)
	}
	if a, _ := s.GetAccount(ctx, "dave"); a.Email != "dave@example.org" {
		t.Fatalf("почта dave: %q", a.Email)
	}
	if err := s.SetAccountEmail(ctx, "nobody", "x@example.org"); err == nil {
		t.Fatal("несуществующему аккаунту почту не ставят")
	}
	if info, err := s.GetAccountInfo(ctx, "ci-bot"); err != nil || info.BotOwner != "bob" {
		t.Fatalf("бот в сведениях об аккаунте: %+v, %v", info, err)
	}
	code, _ := s.NewLoginLink(ctx, "carol", "admin", "bob", "", time.Hour, true)
	if _, err := s.NewTelegramCode(ctx, "carol", "login", time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteAccount(ctx, "carol"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PeekLoginLink(ctx, code); err == nil {
		t.Fatal("ссылки входа удалённого аккаунта должны исчезнуть")
	}
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM telegram_codes WHERE handle = 'carol'`).Scan(&n)
	if n != 0 {
		t.Fatalf("коды Telegram удалённого аккаунта остались: %d", n)
	}
}
