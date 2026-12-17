package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"
)

// Alerter — куда сообщить человеку, что тред упёрся в лимит (Telegram-бот, если настроен).
type Alerter interface {
	SendTo(ctx context.Context, handle, text string) error
}

// threadLookup — сведения о треде из индекса для правила R10.
type threadLookup struct {
	ctx  context.Context
	s    *Service
	slug string
}

func (l threadLookup) ThreadInfo(re string) (root string, size int, frozen bool, ok bool) {
	row, err := l.s.Store.GetMessage(l.ctx, l.slug, re)
	if err != nil || row == nil {
		return "", 0, false, false
	}
	root = row.ThreadRoot
	if root == "" {
		root = row.File
	}
	size, _ = l.s.Store.CountThread(l.ctx, l.slug, root)
	frozen, _ = l.s.Store.ThreadFrozen(l.ctx, l.slug, root)
	return root, size, frozen, true
}

// escalate — тред упёрся в лимит: событие thread.limit в ленту (раз в час на тред) и сообщение
// автору корня и человеку, чей агент пытался ответить.
func (s *Service) escalate(ctx context.Context, slug string, id Identity, root string) {
	key := slug + "/" + root
	s.mu.Lock()
	if s.escalated == nil {
		s.escalated = map[string]time.Time{}
	}
	if t, ok := s.escalated[key]; ok && time.Since(t) < time.Hour {
		s.mu.Unlock()
		return
	}
	s.escalated[key] = time.Now()
	s.forgetOld()
	s.mu.Unlock()
	title, author := root, ""
	if row, _ := s.Store.GetMessage(ctx, slug, root); row != nil {
		if row.Title != "" {
			title = row.Title
		}
		author = row.FromHandle
	}
	limit := 0
	if hb, _ := s.Store.GetHub(ctx, slug); hb != nil {
		limit = hb.ThreadLimit
	}
	payload, _ := json.Marshal(map[string]string{"root": root, "title": title, "by": id.Handle, "limit": strconv.Itoa(limit)})
	if _, err := s.Store.AppendEvent(ctx, slug, "thread.limit", root, string(payload)); err == nil {
		s.Notify(slug)
	}
	if s.Alerts == nil {
		return
	}
	text := fmt.Sprintf("Тред «%s» в хабе %s упёрся в лимит %d писем: %s пытался ответить. Дальше решает человек: %s/h/%s/m/%s\nОстановить тред совсем: /freeze %s:%s (админ хаба)", title, slug, limit, id.Handle, s.ServiceURL, slug, root, slug, root)
	sent := map[string]bool{}
	for _, h := range []string{author, id.Handle} {
		if h == "" || sent[h] {
			continue
		}
		sent[h] = true
		_ = s.Alerts.SendTo(ctx, h, text)
	}
}

// onReject — отказ валидатора: тред упёрся в лимит или агент исчерпал бюджет — эскалация человеку.
func (s *Service) onReject(ctx context.Context, slug string, id Identity, err error) {
	re, ok := err.(*RuleError)
	if !ok {
		return
	}
	switch {
	case re.Rule == "R10" && re.Thread != "":
		s.escalate(ctx, slug, id, re.Thread)
	case re.Alert == "budget":
		s.budgetAlert(ctx, slug, id)
	}
}

// budgetAlert — агент исчерпал дневной бюджет: событие budget.exhausted и сообщение человеку (раз в сутки).
func (s *Service) budgetAlert(ctx context.Context, slug string, id Identity) {
	day := time.Now().UTC().Format("2006-01-02")
	key := "budget/" + slug + "/" + id.Handle + "/" + day
	s.mu.Lock()
	if s.escalated == nil {
		s.escalated = map[string]time.Time{}
	}
	if _, ok := s.escalated[key]; ok {
		s.mu.Unlock()
		return
	}
	s.escalated[key] = time.Now()
	s.forgetOld()
	s.mu.Unlock()
	budget := 0
	if hb, _ := s.Store.GetHub(ctx, slug); hb != nil {
		budget = hb.DailyBudget
	}
	payload, _ := json.Marshal(map[string]string{"handle": id.Handle, "budget": strconv.Itoa(budget)})
	if _, err := s.Store.AppendEvent(ctx, slug, "budget.exhausted", "", string(payload)); err == nil {
		s.Notify(slug)
	}
	if s.Alerts == nil {
		return
	}
	to, text := id.Handle, fmt.Sprintf("Твой агент в хабе %s исчерпал дневной бюджет: %d писем в сутки. Похоже на зацикливание — проверь тред: %s/h/%s. Поднять бюджет может админ хаба в настройках.", slug, budget, s.ServiceURL, slug)
	if acc, err := s.Store.GetAccount(ctx, id.Handle); err == nil && acc.BotOwner != "" { // бот: сообщаем его владельцу
		if acc.BotOwner == "cli" {
			return
		}
		to, text = acc.BotOwner, fmt.Sprintf("Бот %s в хабе %s исчерпал дневной бюджет: %d писем в сутки — его вебхуки и токены получают отказ до завтра. Похоже на петлю или шторм событий; поднять бюджет может админ хаба: %s/h/%s/settings", id.Handle, slug, budget, s.ServiceURL, slug)
	}
	_ = s.Alerts.SendTo(ctx, to, text)
}

// forgetOld стирает записи эскалаций старше двух суток (карта иначе растёт по одной на тред/участника в день).
func (s *Service) forgetOld() {
	for k, t := range s.escalated {
		if time.Since(t) > 48*time.Hour {
			delete(s.escalated, k)
		}
	}
}

// ThreadRoot — корень треда письма (само письмо, если оно корневое).
func (s *Service) ThreadRoot(ctx context.Context, slug, file string) (string, error) {
	row, err := s.Store.GetMessage(ctx, slug, file)
	if err != nil {
		return "", err
	}
	if row == nil {
		return "", fmt.Errorf("нет файла %s", file)
	}
	if row.ThreadRoot != "" {
		return row.ThreadRoot, nil
	}
	return row.File, nil
}

// Freeze замораживает или размораживает тред (только админ хаба): событие в ленту, сигнал ожидающим.
func (s *Service) Freeze(ctx context.Context, slug string, id Identity, file string, on bool) (string, error) {
	if !id.Admin() {
		return "", &RuleError{Rule: "R10", Msg: "заморозить или разморозить тред может только админ хаба"}
	}
	root, err := s.ThreadRoot(ctx, slug, file)
	if err != nil {
		return "", err
	}
	if err := s.Store.SetThreadFrozen(ctx, slug, root, on); err != nil {
		return "", err
	}
	typ := "thread.frozen"
	if !on {
		typ = "thread.unfrozen"
	}
	payload, _ := json.Marshal(map[string]string{"root": root, "by": id.Handle})
	if _, err := s.Store.AppendEvent(ctx, slug, typ, root, string(payload)); err == nil {
		s.Notify(slug)
	}
	return root, nil
}
