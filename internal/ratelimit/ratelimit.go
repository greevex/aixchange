// Package ratelimit — простой token bucket в памяти по ключу (IP, токен, логин).
package ratelimit

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// MaxBuckets — сколько ключей лимитер помнит одновременно: поток запросов с разных адресов не раздувает память.
	MaxBuckets = 50000
	// MaxKeyLen — длина ключа; хвост длиннее отбрасывается (ключ приходит снаружи: логин, заголовок).
	MaxKeyLen = 128
)

type bucket struct {
	tokens float64
	last   time.Time
}

// Limiter — набор корзин с общей скоростью и ёмкостью.
type Limiter struct {
	mu      sync.Mutex
	rate    float64 // токенов в секунду
	burst   float64
	max     int           // предел числа корзин
	refill  time.Duration // за сколько пустая корзина наполняется целиком: дольше неактивный ключ помнить незачем
	buckets map[string]*bucket
	sweep   time.Time

	// Identify — ключ лимита для Middleware ("" — считать по адресу); задаётся до запуска сервера.
	Identify func(r *http.Request) string
}

// New создаёт лимитер: rate событий в секунду, burst — пик.
func New(rate float64, burst int) *Limiter {
	refill := time.Minute
	if rate > 0 {
		if d := time.Duration(float64(burst) / rate * float64(time.Second)); d > refill {
			refill = d
		}
	}
	return &Limiter{rate: rate, burst: float64(burst), max: MaxBuckets, refill: refill, buckets: map[string]*bucket{}, sweep: time.Now()}
}

func clip(key string) string {
	if len(key) > MaxKeyLen {
		return key[:MaxKeyLen]
	}
	return key
}

// forget забывает ключи, чья корзина успела наполниться: такая корзина не отличается от новой.
func (l *Limiter) forget(now time.Time) {
	for k, b := range l.buckets {
		if now.Sub(b.last) >= l.refill {
			delete(l.buckets, k)
		}
	}
	l.sweep = now
}

// take пересчитывает корзину ключа на момент now и возвращает её; nil — корзин слишком много и ни одну нельзя забыть.
// Полный проход по корзинам при переполнении — не чаще раза в секунду: иначе поток новых ключей стоил бы
// обхода всей карты на каждый запрос.
func (l *Limiter) take(key string, now time.Time) *bucket {
	if now.Sub(l.sweep) > l.refill {
		l.forget(now)
	}
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= l.max {
			if now.Sub(l.sweep) < time.Second {
				return nil
			}
			l.forget(now)
			if len(l.buckets) >= l.max {
				return nil
			}
		}
		b = &bucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	}
	b.tokens += now.Sub(b.last).Seconds() * l.rate
	if b.tokens > l.burst {
		b.tokens = l.burst
	}
	b.last = now
	return b
}

// Allow — можно ли выполнить событие для ключа. Когда корзин больше MaxBuckets и все они свежие
// (поток запросов с десятков тысяч адресов), новым ключам отказывает, пока старые не остынут.
func (l *Limiter) Allow(key string) bool {
	key = clip(key)
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.take(key, time.Now())
	if b == nil || b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// Blocked — исчерпана ли корзина ключа; сама попытку не расходует. Для схемы «считаем только неудачи»:
// неудача расходует Allow, а пока корзина пуста, не обслуживается и удачная попытка — иначе перебор
// продолжался бы сквозь отказы.
func (l *Limiter) Blocked(key string) bool {
	key = clip(key)
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.buckets[key]
	if !ok {
		return false
	}
	return b.tokens+time.Since(b.last).Seconds()*l.rate < 1
}

// Len — сколько ключей лимитер помнит сейчас.
func (l *Limiter) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}

// ClientIP — адрес клиента, по которому считаются лимиты. Заголовкам прокси верим, только когда соединение
// пришло с этой же машины (сервис стоит за своим nginx): X-Real-IP, иначе последний элемент X-Forwarded-For —
// его дописывает прокси, а всё, что левее, прислал сам клиент. Прямому соединению снаружи заголовки не указ.
// Для IPv6 возвращается префикс /64: вся такая подсеть — один клиент, перебирать адреса внутри неё бесплатно.
func ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	remote := net.ParseIP(host)
	if remote == nil {
		return clip(host)
	}
	if remote.IsLoopback() {
		if ip := net.ParseIP(strings.TrimSpace(r.Header.Get("X-Real-IP"))); ip != nil {
			return ipKey(ip)
		}
		if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
			last := xff[len(xff)-1]
			if i := strings.LastIndex(last, ","); i >= 0 {
				last = last[i+1:]
			}
			if ip := net.ParseIP(strings.TrimSpace(last)); ip != nil {
				return ipKey(ip)
			}
		}
	}
	return ipKey(remote)
}

// ipKey — IPv4 как есть, IPv6 — префикс /64.
func ipKey(ip net.IP) string {
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	return ip.Mask(net.CIDRMask(64, 128)).String()
}

// Middleware отклоняет запросы сверх лимита кодом 429. Ключ — аккаунт, если его узнал Identify, иначе адрес.
func (l *Limiter) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := ""
		if l.Identify != nil {
			key = l.Identify(r)
		}
		if key == "" {
			key = ClientIP(r)
		}
		if !l.Allow(key) {
			w.Header().Set("Retry-After", "10")
			http.Error(w, "aixchange: слишком много запросов, подожди немного", http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}
