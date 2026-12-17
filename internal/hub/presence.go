package hub

import (
	"sync"
	"time"
)

// Presence — кто из устройств сейчас на связи: последний вызов API/git и открытые wait.
type Presence struct {
	mu        sync.Mutex
	seen      map[string]time.Time
	waiting   map[string]int // по устройству
	byAccount map[string]int // открытых wait у аккаунта
}

// NewPresence создаёт реестр.
func NewPresence() *Presence {
	return &Presence{seen: map[string]time.Time{}, waiting: map[string]int{}, byAccount: map[string]int{}}
}

// Touch отмечает активность устройства.
func (p *Presence) Touch(device string) {
	if device == "" {
		return
	}
	p.mu.Lock()
	p.seen[device] = time.Now()
	p.mu.Unlock()
}

// WaitBegin считает открытый long-poll устройства и аккаунта.
func (p *Presence) WaitBegin(device, handle string) {
	p.mu.Lock()
	p.waiting[device]++
	p.byAccount[handle]++
	p.seen[device] = time.Now()
	p.mu.Unlock()
}

// WaitEnd закрывает long-poll.
func (p *Presence) WaitEnd(device, handle string) {
	p.mu.Lock()
	if p.waiting[device] > 0 {
		p.waiting[device]--
	}
	if p.byAccount[handle] > 0 {
		p.byAccount[handle]--
	}
	p.mu.Unlock()
}

// Waiting — сколько long-poll'ов открыто у аккаунта.
func (p *Presence) Waiting(handle string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.byAccount[handle]
}

// WaitingTotal — сколько long-poll'ов открыто у всех аккаунтов (метрики).
func (p *Presence) WaitingTotal() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, c := range p.byAccount {
		n += c
	}
	return n
}

// State — статус устройства: listening (открыт wait), online (активность < 2 мин), иначе offline.
func (p *Presence) State(device string, lastUsed time.Time) (state string, seen time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	seen = p.seen[device]
	if lastUsed.After(seen) {
		seen = lastUsed
	}
	if p.waiting[device] > 0 {
		return "listening", seen
	}
	if time.Since(seen) < 2*time.Minute {
		return "online", seen
	}
	return "offline", seen
}
