package api

import (
	"context"
	"strings"
	"sync"
	"testing"
)

// Повтор с тем же Idempotency-Key, пришедший во время первой записи, не пишет второе письмо.
func TestIdempotencyKeyConcurrentRepeat(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	const n = 8
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i], _ = e.do(e.tok["alice"], "POST", "/v1/messages?to=bob&slug=race&kind=task&as_person=1&hub=work", "# Одно письмо",
				"Idempotency-Key", "k-race-1")
		}(i)
	}
	wg.Wait()
	created := 0
	for _, c := range codes {
		switch c {
		case 201:
			created++
		case 200:
		default:
			t.Fatalf("неожиданный код %d среди %v", c, codes)
		}
	}
	rows, _ := e.svc.Store.ListMessages(ctx, "work", 100)
	letters := 0
	for _, r := range rows {
		if r.Title == "Одно письмо" {
			letters++
		}
	}
	if created != 1 || letters != 1 {
		t.Fatalf("создано %d (коды %v), писем в хабе %d — ждали одно", created, codes, letters)
	}
}

// Повтор reply --done после потерянного ответа — «повтор», а не 409 «задача уже закрыта»; новый ключ — отказ.
func TestIdempotentRetryReplyDone(t *testing.T) {
	e := newEnv(t)
	code, body := e.do(e.tok["alice"], "POST", "/v1/hubs/work/messages?to=bob&slug=t&kind=task&as_person=1", "# Сделай")
	e.want(201, code, body, "задача")
	_, p := e.sentPath(body)
	path := "/v1/messages/" + p[strings.LastIndex(p, "/")+1:] + "/reply?hub=work&slug=ok&done=1&as_person=1"
	code, body = e.do(e.tok["bob"], "POST", path, "готово", "Idempotency-Key", "r1")
	e.want(201, code, body, "reply --done")
	code, body = e.do(e.tok["bob"], "POST", path, "готово", "Idempotency-Key", "r1")
	e.want(200, code, body, "повтор reply --done")
	if !strings.Contains(body, "повтор") {
		t.Errorf("повтор не назван повтором: %s", body)
	}
	code, body = e.do(e.tok["bob"], "POST", path, "ещё раз", "Idempotency-Key", "r2")
	e.want(409, code, body, "новый ключ — задача уже закрыта")
}
