package main

import "testing"

// Одноразовые коды из адреса в журнал запросов не попадают; остальные пути пишутся как есть.
func TestLogPath(t *testing.T) {
	for in, want := range map[string]string{
		"/login/k/abcdefghijklmnopqrstuvwxyz234567":  "/login/k/…",
		"/login/tg/abcdefghij":                       "/login/tg/…",
		"/me/email/abcdefghijklmnopqrstuvwxyz234567": "/me/email/…",
		"/pair/ABCD-1234":                            "/pair/…",
		"/pair/ABCD-1234/setup.sh":                   "/pair/…/setup.sh",
		"/j/3bc3c06df0e5d9d09d70":                    "/j/…",
		"/login/recover":                             "/login/recover",
		"/login":                                     "/login",
		"/me/email":                                  "/me/email",
		"/h/work/m/2026-09-30_1200_bob_x.md":         "/h/work/m/2026-09-30_1200_bob_x.md",
		"/v1/inbox":                                  "/v1/inbox",
		"/login/k/":                                  "/login/k/",
	} {
		if got := logPath(in); got != want {
			t.Errorf("logPath(%q) = %q, ждали %q", in, got, want)
		}
	}
}
