package ratelimit

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestClientIP(t *testing.T) {
	for _, c := range []struct {
		name, remote string
		hdr          [][2]string
		want         string
	}{
		{"прямое соединение", "203.0.113.7:4444", nil, "203.0.113.7"},
		{"снаружи заголовкам не верим", "203.0.113.7:4444", [][2]string{{"X-Forwarded-For", "10.0.0.1"}, {"X-Real-IP", "10.0.0.2"}}, "203.0.113.7"},
		{"за своим прокси — X-Real-IP", "127.0.0.1:5555", [][2]string{{"X-Real-IP", "198.51.100.4"}, {"X-Forwarded-For", "1.1.1.1, 198.51.100.4"}}, "198.51.100.4"},
		{"за своим прокси — последний элемент XFF", "127.0.0.1:5555", [][2]string{{"X-Forwarded-For", "1.1.1.1, 2.2.2.2, 198.51.100.9"}}, "198.51.100.9"},
		{"подставной первый элемент XFF не работает", "127.0.0.1:5555", [][2]string{{"X-Forwarded-For", "6.6.6.6,198.51.100.9"}}, "198.51.100.9"},
		{"XFF в нескольких заголовках — последний", "[::1]:5555", [][2]string{{"X-Forwarded-For", "6.6.6.6"}, {"X-Forwarded-For", "198.51.100.10"}}, "198.51.100.10"},
		{"мусор в X-Real-IP — берём XFF", "127.0.0.1:5555", [][2]string{{"X-Real-IP", "не адрес"}, {"X-Forwarded-For", "198.51.100.11"}}, "198.51.100.11"},
		{"мусор во всех заголовках — адрес соединения", "127.0.0.1:5555", [][2]string{{"X-Real-IP", "x"}, {"X-Forwarded-For", "a, b"}}, "127.0.0.1"},
		{"без заголовков за прокси", "127.0.0.1:5555", nil, "127.0.0.1"},
		{"IPv6 — префикс /64", "127.0.0.1:5555", [][2]string{{"X-Real-IP", "2001:db8:1:2:aaaa:bbbb:cccc:dddd"}}, "2001:db8:1:2::"},
		{"IPv6 напрямую", "[2001:db8:1:2::99]:443", nil, "2001:db8:1:2::"},
		{"IPv4 в записи IPv6", "[::ffff:203.0.113.7]:443", nil, "203.0.113.7"},
		{"адрес без порта", "203.0.113.8", nil, "203.0.113.8"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.remote
		for _, h := range c.hdr {
			r.Header.Add(h[0], h[1])
		}
		if got := ClientIP(r); got != c.want {
			t.Errorf("%s: ClientIP = %q, ждали %q", c.name, got, c.want)
		}
	}
	// не адрес в RemoteAddr не ломает и не раздувает ключ
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = strings.Repeat("x", 1000)
	if got := ClientIP(r); len(got) > MaxKeyLen {
		t.Errorf("ключ длиной %d", len(got))
	}
}

func TestLimiterAllowAndBlocked(t *testing.T) {
	l := New(0.001, 3) // пик 3, дальше попытка раз в тысячу секунд
	for i := 0; i < 3; i++ {
		if !l.Allow("a") {
			t.Fatalf("попытка %d должна пройти", i+1)
		}
	}
	if l.Allow("a") {
		t.Fatal("пик исчерпан — четвёртая попытка пройти не должна")
	}
	if !l.Allow("b") {
		t.Fatal("у другого ключа своя корзина")
	}
	slow := New(0.001, 2)
	if slow.Blocked("ip") {
		t.Fatal("незнакомый ключ не заблокирован")
	}
	slow.Allow("ip")
	if slow.Blocked("ip") {
		t.Fatal("в корзине ещё есть попытка")
	}
	slow.Allow("ip")
	if !slow.Blocked("ip") {
		t.Fatal("корзина пуста — ключ должен быть заблокирован")
	}
	if slow.Allow("ip") {
		t.Fatal("пустая корзина пропустила")
	}
	if slow.Blocked("other") {
		t.Fatal("чужая корзина не при чём")
	}
}

// Корзин не больше предела: остывшие забываются, а когда забыть нечего — новым ключам отказ.
func TestLimiterBucketCap(t *testing.T) {
	l := New(1, 5)
	l.max = 100
	for i := 0; i < 100; i++ {
		if !l.Allow(fmt.Sprintf("ip-%d", i)) {
			t.Fatalf("ключ %d должен пройти", i)
		}
	}
	if l.Allow("ещё один") {
		t.Fatal("сверх предела новый ключ проходить не должен")
	}
	if n := l.Len(); n != 100 {
		t.Fatalf("корзин %d, ждали 100", n)
	}
	if !l.Allow("ip-7") {
		t.Fatal("знакомый ключ продолжает работать")
	}
	// половина ключей остыла — место освобождается (чистка при переполнении — не чаще раза в секунду)
	l.mu.Lock()
	i := 0
	for _, b := range l.buckets {
		if i%2 == 0 {
			b.last = time.Now().Add(-2 * l.refill)
		}
		i++
	}
	l.sweep = time.Now().Add(-2 * time.Second)
	l.mu.Unlock()
	if !l.Allow("новый") {
		t.Fatal("после остывания старых новый ключ должен пройти")
	}
	if n := l.Len(); n != 51 {
		t.Fatalf("после чистки корзин %d, ждали 51", n)
	}
	// длинный ключ обрезается: память на ключ ограничена
	long := strings.Repeat("k", 10*MaxKeyLen)
	l.Allow(long)
	l.mu.Lock()
	for k := range l.buckets {
		if len(k) > MaxKeyLen {
			t.Errorf("ключ длиной %d", len(k))
		}
	}
	l.mu.Unlock()
}

// Медленный лимитер не забывает ключ раньше, чем корзина наполнится: иначе лимит обходился бы паузой.
func TestLimiterKeepsSlowBuckets(t *testing.T) {
	l := New(1.0/3600, 1) // раз в час
	if l.refill < time.Hour {
		t.Fatalf("refill = %v", l.refill)
	}
	l.Allow("bob")
	l.mu.Lock()
	l.buckets["bob"].last = time.Now().Add(-20 * time.Minute)
	l.sweep = time.Now().Add(-2 * time.Hour)
	l.mu.Unlock()
	if l.Allow("bob") {
		t.Fatal("через 20 минут из часа попытка пройти не должна")
	}
}
