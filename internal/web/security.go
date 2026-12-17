package web

import (
	"crypto/hmac"
	"net/http"
	"strings"
)

// SecurityHeaders — заголовки безопасности для всех ответов. HSTS — только за HTTPS-прокси.
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		if !strings.HasPrefix(r.URL.Path, "/git/") && !strings.HasPrefix(r.URL.Path, "/v1/") {
			h.Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; font-src https://fonts.gstatic.com; script-src 'self'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'")
		}
		if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}

// csrfToken — токен формы, привязанный к сессии (id строки веб-сессии).
func (h *Handler) csrfToken(sessionID string) string { return h.sign("csrf:" + sessionID) }

// validCSRF — форма несёт csrf этой сессии (сравнение за постоянное время).
func (h *Handler) validCSRF(r *http.Request, sessionID string) bool {
	return hmac.Equal([]byte(r.FormValue("csrf")), []byte(h.csrfToken(sessionID)))
}

// checkCSRF — POST из формы должен нести csrf, совпадающий с сессией.
func (h *Handler) checkCSRF(w http.ResponseWriter, r *http.Request, sessionID string) bool {
	if h.validCSRF(r, sessionID) {
		return true
	}
	http.Error(w, "aixchange: форма устарела — обнови страницу и повтори", http.StatusForbidden)
	return false
}
