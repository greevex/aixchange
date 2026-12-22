// Package digest шлёт человеку на почту, что ему пришло: пачкой не чаще раза в четверть часа или раз в день утром.
// Только заголовок и ссылка — текст писем остаётся в сервисе; у личных писем нет и заголовка. Письма агентам
// человека не перечисляются, а считаются: их разбирают агенты. Рассказываем один раз: докуда рассказано, помнит
// курсор по каждому хабу, и сдвигается он, только когда письмо ушло.
package digest

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/redact"
	"github.com/greevex/aixchange/internal/store"
)

const (
	soonEvery = 15 * time.Minute
	dailyHour = 9  // по часам сервера
	maxLines  = 40 // писем в одном уведомлении; остальные — числом
	maxFails  = 20 // неудач подряд, после которых уведомления выключаются
)

// Mailer — отправка с адресом отписки.
type Mailer interface {
	SendList(ctx context.Context, to, subject, body, unsubscribe string) error
}

// Digest — рассылка уведомлений.
type Digest struct {
	Svc  *hub.Service
	Mail Mailer
	URL  string                     // публичный адрес без «/» в конце
	Off  func(handle string) string // ссылка отписки
}

// due — пора ли писать человеку.
func due(p store.MailPref, now time.Time) bool {
	if p.Mode == store.MailDaily {
		last := p.Last.In(now.Location())
		return now.Hour() >= dailyHour && (last.YearDay() != now.YearDay() || last.Year() != now.Year())
	}
	return now.Sub(p.Last) >= soonEvery
}

// Tick обходит подписчиков и возвращает, сколько писем ушло.
func (d *Digest) Tick(ctx context.Context, now time.Time) int {
	subs, err := d.Svc.Store.MailSubscribers(ctx)
	if err != nil || len(subs) == 0 {
		return 0
	}
	seqs, err := d.Svc.Store.HubSeqs(ctx)
	if err != nil {
		log.Printf("уведомления: %v", err)
		return 0
	}
	sent := 0
	for _, p := range subs {
		if !due(p, now) {
			continue
		}
		ok, err := d.one(ctx, p, seqs, now)
		if err != nil {
			log.Printf("уведомления: %s: %v", p.Handle, redact.Err(err))
		}
		if ok {
			sent++
		}
	}
	return sent
}

func (d *Digest) one(ctx context.Context, p store.MailPref, seqs map[string]int64, now time.Time) (bool, error) {
	cur, err := d.Svc.Store.MailCursors(ctx, p.Handle)
	if err != nil {
		return false, err
	}
	hubs, err := d.Svc.Store.ListHubs(ctx, p.Handle)
	if err != nil {
		return false, err
	}
	next := map[string]int64{}
	var lines []string
	total, agents := 0, 0
	for _, h := range hubs {
		upto := seqs[h.Slug]
		from, known := cur[h.Slug]
		if !known || from > upto { // вошёл в хаб после включения (или хаб пересобран): старое не пересказываем
			next[h.Slug] = upto
			continue
		}
		if from == upto {
			continue
		}
		next[h.Slug] = upto
		if d.Svc.Store.HubMuted(ctx, p.Handle, h.Slug) {
			continue
		}
		rows, err := d.Svc.Store.ListMessagesSince(ctx, h.Slug, from, upto)
		if err != nil {
			return false, err
		}
		for i := range rows {
			m := &rows[i]
			if m.Status != "open" && m.Status != "note" || !d.Svc.IsRecipient(ctx, m, p.Handle) {
				continue
			}
			wait := d.Svc.NeedsApproval(ctx, h.Slug, p.Handle, m)
			if loc, _ := hub.ParsePath(m.Dir + "/" + m.File); !wait && (loc.Kind == hub.DirAgent || loc.Kind == hub.DirProject) {
				agents++
				continue
			}
			if total++; total <= maxLines {
				lines = append(lines, d.line(h.Slug, m, wait))
			}
		}
	}
	if total == 0 && (agents == 0 || p.Mode != store.MailDaily) { // об одних письмах агентам — только в сводке за день
		return false, d.Svc.Store.SaveMailCursors(ctx, p.Handle, next, false, now)
	}
	subject := "aixchange: " + plural(total, "новое письмо", "новых письма", "новых писем")
	if total == 0 {
		subject = "aixchange: " + plural(agents, "письмо", "письма", "писем") + " твоим агентам"
	}
	body := strings.Join(lines, "\n\n")
	if total > maxLines {
		body += fmt.Sprintf("\n\n…и ещё %d", total-maxLines)
	}
	if agents > 0 {
		body += "\n\nТвоим агентам: " + plural(agents, "письмо", "письма", "писем") + "."
	}
	off := d.Off(p.Handle)
	body = strings.TrimSpace(body) + "\n\nВсе входящие: " + d.URL + "/inbox\n\n—\nТы получаешь это, потому что включил уведомления почтой в aixchange. Выключить: " + off + "\n"
	if err := d.Mail.SendList(ctx, p.Email, subject, body, off); err != nil {
		if n := d.Svc.Store.MailFailed(ctx, p.Handle); n >= maxFails {
			_ = d.Svc.Store.SetMailMode(ctx, p.Handle, store.MailOff)
			d.Svc.Record(ctx, "mail.off", p.Handle, "", fmt.Sprintf("письма не доходят: %d неудач подряд", n))
		}
		return false, err
	}
	return true, d.Svc.Store.SaveMailCursors(ctx, p.Handle, next, true, now)
}

// line — письмо одной строкой и ссылка на него.
func (d *Digest) line(slug string, m *store.MessageRow, wait bool) string {
	from := m.FromHandle
	if m.FromProject != "" {
		from = "@" + m.FromProject + ":" + m.FromHandle
	}
	kind := "задача"
	if m.Kind == "note" {
		kind = "заметка"
	}
	s := kind + " от " + from + " · " + slug
	if hub.HubLabel(slug) != slug {
		s = "личное письмо от " + from // заголовок остаётся в переписке
	} else if t := strings.TrimSpace(m.Title); t != "" {
		s += "\n" + redact.String(t)
	}
	if wait {
		s += "\nждёт твоего одобрения"
	}
	return s + "\n" + d.URL + "/h/" + slug + "/m/" + m.File
}

func plural(n int, one, few, many string) string {
	w := many
	switch {
	case n%10 == 1 && n%100 != 11:
		w = one
	case n%10 >= 2 && n%10 <= 4 && (n%100 < 12 || n%100 > 14):
		w = few
	}
	return fmt.Sprintf("%d %s", n, w)
}
