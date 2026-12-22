package ratelimit

import (
	"context"
	"crypto/sha256"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Identifier узнаёт, чей это запрос, до обработчика — чтобы считать лимит на аккаунт, а не на адрес. Токен
// проверяется по базе и помнится минуту (отзыв он не отменяет: доступ проверяет обработчик, здесь — только ключ
// лимита). Неизвестные токены ключа не получают и остаются под лимитом адреса; сами проверки тоже под лимитом
// адреса, чтобы перебор случайных токенов не превращался в поток запросов к базе.
type Identifier struct {
	owner   func(ctx context.Context, tok string) (string, bool) // токен → аккаунт
	session func(r *http.Request) string                         // подписанная cookie сайта → ключ
	lookups *Limiter

	mu    sync.Mutex
	known map[[32]byte]seenToken
}

type seenToken struct {
	owner string
	until time.Time
}

const (
	knownTTL = time.Minute
	knownMax = 20000
)

// NewIdentifier: owner находит аккаунт по токену, session — ключ по cookie сайта ("" — нет или подделана).
func NewIdentifier(owner func(ctx context.Context, tok string) (string, bool), session func(r *http.Request) string) *Identifier {
	return &Identifier{owner: owner, session: session, lookups: New(20, 200), known: map[[32]byte]seenToken{}}
}

// Key — ключ лимита запроса: "acc:<логин>", "web:<сессия>" или "", если запрос ничей.
func (i *Identifier) Key(r *http.Request) string {
	tok := ""
	if a, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		tok = strings.TrimSpace(a)
	} else if u, p, ok := r.BasicAuth(); ok {
		if tok = p; tok == "" {
			tok = u
		}
	}
	if tok == "" { // ссылка MCP: ключ в адресе
		tok, _ = strings.CutPrefix(r.URL.Path, "/mcp/k/")
		if tok == r.URL.Path {
			tok = ""
		}
	}
	if tok == "" {
		if i.session != nil {
			if k := i.session(r); k != "" {
				return "web:" + k
			}
		}
		return ""
	}
	if len(tok) > 200 {
		return ""
	}
	h, now := sha256.Sum256([]byte(tok)), time.Now()
	i.mu.Lock()
	s, ok := i.known[h]
	i.mu.Unlock()
	if ok && now.Before(s.until) {
		return "acc:" + s.owner
	}
	if !i.lookups.Allow(ClientIP(r)) {
		return ""
	}
	owner, ok := i.owner(r.Context(), tok)
	if !ok {
		return ""
	}
	i.mu.Lock()
	if len(i.known) >= knownMax { // помнить столько токенов незачем: начинаем заново
		i.known = map[[32]byte]seenToken{}
	}
	i.known[h] = seenToken{owner, now.Add(knownTTL)}
	i.mu.Unlock()
	return "acc:" + owner
}
