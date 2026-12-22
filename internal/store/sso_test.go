package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// Срок подтверждения входа считается от последнего входа: правило включили — давно не входившие приостановлены
// сразу, выключили — все снова с доступом; у кого привязки нет, того правило не касается.
func TestRecountSSOUntil(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tok := map[string]string{}
	for _, h := range []string{"fresh", "stale", "unlinked"} {
		if err := s.CreateAccount(ctx, h, h, ""); err != nil {
			t.Fatal(err)
		}
		if tok[h], err = s.IssueToken(ctx, TokenSpec{Handle: h, Name: "d", Kind: "device"}); err != nil {
			t.Fatal(err)
		}
		if h != "unlinked" {
			if err := s.LinkSSO(ctx, SSOIdentity{Issuer: "i", Subject: h, Handle: h}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := s.LinkTelegram(ctx, "stale", 77, "stale"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE sso_identities SET last_login_at = ? WHERE handle = 'stale'`, time.Now().UTC().AddDate(0, 0, -31).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	check := func(days int, stale bool) {
		t.Helper()
		if err := s.RecountSSOUntil(ctx, days); err != nil {
			t.Fatal(err)
		}
		if who, _ := s.TelegramHandle(ctx, 77); (who == "") != stale {
			t.Errorf("%d дней: Telegram приостановленного — %q", days, who)
		}
		for h, tk := range tok {
			_, err := s.LookupToken(ctx, tk)
			paused := s.TokenPaused(ctx, tk)
			if want := h == "stale" && stale; (err != nil) != want || (paused == h) != want {
				t.Errorf("%d дней, %s: %v, приостановлен %q", days, h, err, paused)
			}
		}
	}
	check(30, true)
	check(60, false)
	check(30, true)
	check(0, false)
}
