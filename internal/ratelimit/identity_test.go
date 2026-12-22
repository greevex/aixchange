package ratelimit

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Посторонний с того же адреса не расходует лимит пользователей; у каждого аккаунта — свой.
func TestMiddlewarePerAccount(t *testing.T) {
	lookups := 0
	id := NewIdentifier(func(_ context.Context, tok string) (string, bool) {
		lookups++
		switch tok {
		case "axd_alice", "axd_alice2":
			return "alice", true
		case "axd_bob":
			return "bob", true
		}
		return "", false
	}, func(r *http.Request) string { return r.Header.Get("X-Test-Session") })
	l := New(0.001, 3)
	l.Identify = id.Key
	h := l.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	do := func(hdr, val string) int {
		r := httptest.NewRequest("GET", "/v1/inbox", nil)
		if hdr != "" {
			r.Header.Set(hdr, val)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	for i := 0; i < 5; i++ { // сканер выбирает лимит адреса — и без токена, и с выдуманным
		do("", "")
		do("Authorization", "Bearer axd_fake")
	}
	if c := do("", ""); c != 429 {
		t.Fatalf("посторонний сверх лимита: %d", c)
	}
	for i := 0; i < 3; i++ {
		if c := do("Authorization", "Bearer axd_alice"); c != 204 {
			t.Fatalf("alice за тем же адресом: %d", c)
		}
	}
	if c := do("Authorization", "Bearer axd_alice2"); c != 429 {
		t.Fatalf("второй токен того же аккаунта — тот же лимит: %d", c)
	}
	if c := do("Authorization", "Bearer axd_bob"); c != 204 {
		t.Fatalf("bob: %d", c)
	}
	if c := do("X-Test-Session", "s1"); c != 204 {
		t.Fatalf("сессия сайта: %d", c)
	}
	r := httptest.NewRequest("GET", "/git/work.git/info/refs", nil)
	r.SetBasicAuth("x", "axd_bob")
	before := lookups
	if k := id.Key(r); k != "acc:bob" || lookups != before {
		t.Fatalf("git Basic: %q, лишних обращений к базе: %d", k, lookups-before)
	}
}
