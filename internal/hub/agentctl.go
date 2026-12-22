package hub

import (
	"context"
	"fmt"
	"strings"
)

// Стоп-кран и бюджет агента. Остановленный агент (или все агенты человека) не пишет, не берёт и не закрывает
// задачи и не получает писем; человек — сайт, Telegram — работает как обычно. Останавливает сам человек или
// администратор сервиса; остановленное администратором человек сам не запускает.

// AgentStop — кто и почему остановил агента.
type AgentStop struct{ By, Reason, Agent string }

func (a *AgentStop) Error() string {
	s := "агент " + a.Agent + " остановлен (" + a.By + ")"
	if a.Reason != "" {
		s += ": " + a.Reason
	}
	return s
}

// AgentStopped — остановлен ли агент project человека handle (project "" — только «все агенты сразу»); nil — работает.
func (s *Service) AgentStopped(ctx context.Context, handle, project string) *AgentStop {
	c, err := s.Store.AgentStopped(ctx, handle, project)
	if err != nil || c == nil {
		return nil
	}
	name := "@" + c.Project + ":" + handle
	if c.Project == "" {
		name = handle + " (все агенты)"
	}
	return &AgentStop{By: c.StoppedBy, Reason: c.Reason, Agent: name}
}

// StopAgent останавливает агента project ("" — всех агентов человека handle).
func (s *Service) StopAgent(ctx context.Context, handle, project, by, reason string) error {
	if project != "" && !ValidProject(project) {
		return fmt.Errorf("агента «%s» нет", project)
	}
	reason = strings.Join(strings.Fields(reason), " ")
	if r := []rune(reason); len(r) > 200 {
		reason = string(r[:200])
	}
	if err := s.Store.SetAgentStop(ctx, handle, project, by, reason); err != nil {
		return err
	}
	s.Record(ctx, "agent.stop", handle, "", agentName(project)+withReason(reason))
	s.wakeHubs(ctx, handle)
	return nil
}

// StartAgent запускает агента снова. Остановленного администратором запускает только администратор (admin).
func (s *Service) StartAgent(ctx context.Context, handle, project, by string, admin bool) error {
	c, err := s.Store.AgentCtl(ctx, handle, project)
	if err != nil {
		return err
	}
	if c == nil || c.StoppedAt == "" {
		return fmt.Errorf("%s и так работает", agentName(project))
	}
	if c.StoppedBy != handle && !admin {
		return fmt.Errorf("агента остановил администратор %s — запустить может только администратор", c.StoppedBy)
	}
	if err := s.Store.ClearAgentStop(ctx, handle, project); err != nil {
		return err
	}
	s.Record(ctx, "agent.start", handle, "", agentName(project))
	s.wakeHubs(ctx, handle)
	return nil
}

// SetAgentBudget — сколько писем в сутки агент может отправить во все хабы вместе; 0 — без своего бюджета.
func (s *Service) SetAgentBudget(ctx context.Context, handle, project string, budget int) error {
	if !ValidProject(project) {
		return fmt.Errorf("агента «%s» нет", project)
	}
	if budget < 0 || budget > 100000 {
		return fmt.Errorf("бюджет — от 0 (без лимита) до 100000 писем в сутки")
	}
	if err := s.Store.SetAgentBudget(ctx, handle, project, budget); err != nil {
		return err
	}
	s.Record(ctx, "agent.budget", handle, "", fmt.Sprintf("%s: %d писем в сутки", agentName(project), budget))
	return nil
}

// wakeHubs будит ждущих агентов человека: остановленный узнаёт об этом сразу, а не по таймауту.
func (s *Service) wakeHubs(ctx context.Context, handle string) {
	hubs, _ := s.Store.ListHubs(ctx, handle)
	for _, h := range hubs {
		s.Notify(h.Slug)
	}
}

func agentName(project string) string {
	if project == "" {
		return "все агенты"
	}
	return "@" + project
}

func withReason(r string) string {
	if r == "" {
		return ""
	}
	return ": " + r
}

// agentGate — проверки агента для правил приёма.
type agentGate struct {
	ctx    context.Context
	s      *Service
	handle string
}

// check — можно ли агенту project отправить ещё n писем.
func (g agentGate) check(project string, n int) error {
	if st := g.s.AgentStopped(g.ctx, g.handle, project); st != nil {
		return &RuleError{Rule: "R15", Msg: st.Error() + " — не продолжай, скажи об этом человеку"}
	}
	if project == "" || n == 0 {
		return nil
	}
	c, err := g.s.Store.AgentCtl(g.ctx, g.handle, project)
	if err != nil || c == nil || c.Budget == 0 {
		return err
	}
	sent, err := g.s.Store.CountAgentDay(g.ctx, g.handle, project)
	if err != nil {
		return err
	}
	if sent+n > c.Budget {
		return &RuleError{Rule: "R11", Msg: fmt.Sprintf("дневной бюджет агента @%s:%s исчерпан: %d писем в сутки (сегодня отправлено %d) — дальше пусть решает человек", project, g.handle, c.Budget, sent)}
	}
	return nil
}
