package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/greevex/aixchange/internal/reqlog"
	"github.com/greevex/aixchange/internal/store"
)

// Org — настройки организации: одна установка сервиса — одна организация. Нулевое значение каждой настройки —
// прежнее поведение, поэтому включать ничего не обязательно.
type Org struct {
	Name          string // название для сайта и писем
	TokenDays     int    // срок нового токена по умолчанию, дней; 0 — бессрочный
	TokenDaysMax  int    // самый долгий срок; 0 — без ограничения, бессрочные разрешены
	ApproveAll    bool   // чужие задачи агентам всех хабов — только после одобрения человеком
	NoForward     bool   // пересылка писем между хабами запрещена
	SecretsPolicy string // не мягче этой политики секретов в письмах: "" | warn | block
	AuditDays     int    // сколько дней хранить журнал действий

	// вход через SSO (действуют, только когда SSO подключён в окружении сервера)
	SSOOnly       bool   // на сайт — только через SSO; запасной вход — ссылка администратора
	SSONoCreate   bool   // незнакомым аккаунт не заводить: только привязанные
	SSOLinkEmail  bool   // при первом входе привязывать к аккаунту с той же почтой
	SSODays       int    // раз в сколько дней подтверждать вход; 0 — не нужно
	SSOAdminGroup string // группа поставщика входа, чьи люди — администраторы сервиса
}

// Ключи настроек в базе.
const (
	orgName, orgTokenDays, orgTokenDaysMax     = "org_name", "token_days", "token_days_max"
	orgApproveAll, orgNoForward, orgSecretsMin = "approve_all", "no_forward", "secrets_policy"
	orgAuditDays                               = "audit_days"
	orgSSOOnly, orgSSONoCreate, orgSSOLink     = "sso_only", "sso_no_create", "sso_link_email"
	orgSSODays, orgSSOAdmins                   = "sso_days", "sso_admin_group"
	defaultAuditDays                           = 365
	orgCacheTTL                                = 5 * time.Second // CLI меняет настройки мимо процесса сервера
)

type orgCache struct {
	org Org
	at  time.Time
}

// Org — текущие настройки организации.
func (s *Service) Org(ctx context.Context) Org {
	if c, _ := s.org.Load().(orgCache); !c.at.IsZero() && time.Since(c.at) < orgCacheTTL {
		return c.org
	}
	m, err := s.Store.Settings(context.WithoutCancel(ctx))
	if err != nil {
		log.Printf("настройки организации: %v", err)
		c, _ := s.org.Load().(orgCache)
		return c.org // лучше прежние правила, чем никаких
	}
	n := func(k string) int { v, _ := strconv.Atoi(m[k]); return v }
	o := Org{Name: m[orgName], TokenDays: n(orgTokenDays), TokenDaysMax: n(orgTokenDaysMax), ApproveAll: m[orgApproveAll] == "1",
		NoForward: m[orgNoForward] == "1", SecretsPolicy: m[orgSecretsMin], AuditDays: n(orgAuditDays),
		SSOOnly: m[orgSSOOnly] == "1", SSONoCreate: m[orgSSONoCreate] == "1", SSOLinkEmail: m[orgSSOLink] == "1", SSODays: n(orgSSODays), SSOAdminGroup: m[orgSSOAdmins]}
	if o.AuditDays <= 0 {
		o.AuditDays = defaultAuditDays
	}
	s.org.Store(orgCache{o, time.Now()})
	return o
}

// SaveOrg проверяет и записывает настройки организации; изменённые поля попадают в журнал действий.
func (s *Service) SaveOrg(ctx context.Context, o Org, by string) error {
	const maxDays = 3650
	switch {
	case o.TokenDays < 0 || o.TokenDays > maxDays || o.TokenDaysMax < 0 || o.TokenDaysMax > maxDays:
		return fmt.Errorf("срок токена — от 0 (бессрочный) до %d дней", maxDays)
	case o.TokenDaysMax > 0 && (o.TokenDays == 0 || o.TokenDays > o.TokenDaysMax):
		return fmt.Errorf("срок по умолчанию длиннее самого долгого разрешённого (%d дн.): поставь не больше", o.TokenDaysMax)
	case o.SecretsPolicy != "" && o.SecretsPolicy != "warn" && o.SecretsPolicy != "block":
		return fmt.Errorf("политика секретов: warn или block")
	case o.AuditDays < 0 || o.AuditDays > maxDays:
		return fmt.Errorf("журнал хранится от 1 до %d дней", maxDays)
	}
	if o.SSODays < 0 || o.SSODays > maxDays {
		return fmt.Errorf("подтверждать вход — раз в 1–%d дней, 0 — не нужно", maxDays)
	}
	o.SSOAdminGroup = strings.TrimSpace(o.SSOAdminGroup)
	o.Name = strings.Join(strings.Fields(o.Name), " ")
	if len([]rune(o.Name)) > 80 {
		o.Name = string([]rune(o.Name)[:80])
	}
	was, err := s.Store.Settings(ctx)
	if err != nil {
		return err
	}
	num := func(n int) string {
		if n == 0 {
			return ""
		}
		return strconv.Itoa(n)
	}
	flag := func(b bool) string {
		if b {
			return "1"
		}
		return ""
	}
	var changed []string
	for _, kv := range [][2]string{{orgName, o.Name}, {orgTokenDays, num(o.TokenDays)}, {orgTokenDaysMax, num(o.TokenDaysMax)}, {orgApproveAll, flag(o.ApproveAll)},
		{orgNoForward, flag(o.NoForward)}, {orgSecretsMin, o.SecretsPolicy}, {orgAuditDays, num(o.AuditDays)}, {orgSSOOnly, flag(o.SSOOnly)}, {orgSSONoCreate, flag(o.SSONoCreate)},
		{orgSSOLink, flag(o.SSOLinkEmail)}, {orgSSODays, num(o.SSODays)}, {orgSSOAdmins, o.SSOAdminGroup}} {
		if was[kv[0]] == kv[1] {
			continue
		}
		if err := s.Store.SetSetting(ctx, kv[0], kv[1], by); err != nil {
			return err
		}
		changed = append(changed, fmt.Sprintf("%s: «%s» → «%s»", kv[0], was[kv[0]], kv[1]))
	}
	s.org.Store(orgCache{})
	if was[orgSSODays] != num(o.SSODays) {
		if err := s.Store.RecountSSOUntil(ctx, o.SSODays); err != nil {
			return err
		}
	}
	if len(changed) > 0 {
		s.Record(ctx, "settings.update", "", "", strings.Join(changed, "; "))
	}
	return nil
}

// LifeDays — срок нового токена по правилам организации: want < 0 — по умолчанию, 0 — бессрочный.
func (o Org) LifeDays(want int) (int, error) {
	if want < 0 {
		want = o.TokenDays
	}
	if o.TokenDaysMax > 0 && (want == 0 || want > o.TokenDaysMax) {
		return 0, fmt.Errorf("в организации токены живут не дольше %d дней", o.TokenDaysMax)
	}
	return want, nil
}

// stricterSecrets — строже из двух политик секретов в письмах: хаба и организации.
func stricterSecrets(hub, org string) string {
	rank := map[string]int{"allow": 0, "": 1, "warn": 1, "block": 2}
	if org != "" && rank[org] > rank[hub] {
		return org
	}
	return hub
}

// CheckForward — можно ли переслать письмо из хаба from в хаб to.
func (s *Service) CheckForward(ctx context.Context, from, to string) error {
	if from != to && s.Org(ctx).NoForward {
		return &RuleError{Rule: "R16", Msg: "пересылка писем между хабами запрещена правилами организации"}
	}
	return nil
}

// --- журнал действий ----------------------------------------------------------------------------------

type actorKey struct{}

// WithActor называет, кто действует, когда запроса HTTP нет (Telegram, фоновая работа).
func WithActor(ctx context.Context, handle, via string) context.Context {
	return context.WithValue(ctx, actorKey{}, reqlog.Info{Handle: handle, Kind: via})
}

// Record дописывает журнал действий: кто (аккаунт запроса, WithActor или CLI), что, с кем или чем, в каком хабе.
// Секреты и тексты писем сюда не попадают. Сбой записи действие не отменяет, но виден в журнале сервера.
func (s *Service) Record(ctx context.Context, action, target, hub, detail string) {
	if strings.HasPrefix(hub, DirectPrefix+"-") { // с кем человек переписывается лично, журнал не раскрывает
		hub, target = "личная переписка", ""
	}
	a := store.AuditRow{Action: action, Target: target, Hub: hub, Detail: detail}
	in, ok := ctx.Value(actorKey{}).(reqlog.Info)
	if !ok {
		in, ok = reqlog.From(ctx)
	}
	if ok {
		a.Actor, a.IP = in.Handle, in.IP
		switch in.Kind {
		case "web":
			a.Via = "сайт"
		case "device", "bot":
			a.Via = "устройство «" + in.Device + "»"
			if in.Agent != "" {
				a.Via += " @" + in.Agent
			}
		default:
			a.Via = in.Kind
		}
	} else {
		a.Actor, a.Via = "cli", "сервер"
	}
	if r := []rune(a.Detail); len(r) > 1000 {
		a.Detail = string(r[:1000]) + "…"
	}
	if err := s.Store.AddAudit(context.WithoutCancel(ctx), a); err != nil {
		log.Printf("журнал действий: %s %s: %v", action, target, err)
	}
}

// IssueToken выписывает токен по правилам организации (sp.Days < 0 — срок по умолчанию) и пишет журнал.
func (s *Service) IssueToken(ctx context.Context, sp store.TokenSpec) (string, error) {
	days, err := s.Org(ctx).LifeDays(sp.Days)
	if err != nil {
		return "", err
	}
	sp.Days = days
	tok, err := s.Store.IssueToken(ctx, sp)
	if err == nil {
		s.Record(ctx, "token.create", sp.Handle, sp.Hub, TokenDetail(sp))
	}
	return tok, err
}

// TokenDetail — токен словами для журнала: имя, агент, срок.
func TokenDetail(sp store.TokenSpec) string {
	d := "«" + sp.Name + "»"
	if sp.Agent != "" {
		d += ", агент @" + sp.Agent
	}
	if sp.Scope == store.ScopeMCP {
		d += ", ссылка MCP"
	}
	if sp.Days > 0 {
		return d + fmt.Sprintf(", на %d дн.", sp.Days)
	}
	return d + ", бессрочный"
}

// UpdateAccount меняет набор лимитов, квоту, права и отключение; в журнал — только то, что изменилось.
func (s *Service) UpdateAccount(ctx context.Context, handle, plan string, quota int, admin, disabled bool) error {
	was, err := s.Store.GetAccountInfo(ctx, handle)
	if err != nil {
		return fmt.Errorf("аккаунта %s нет", handle)
	}
	if err := s.Store.SetAccount(ctx, handle, plan, quota, admin, disabled); err != nil {
		return err
	}
	if was.Disabled != disabled {
		s.Record(ctx, map[bool]string{true: "account.disable", false: "account.enable"}[disabled], handle, "", "")
		if !disabled {
			s.SyncGroups(ctx, handle)
		}
	}
	if was.IsAdmin != admin {
		s.Record(ctx, map[bool]string{true: "admin.grant", false: "admin.revoke"}[admin], handle, "", "")
	}
	if was.Plan != plan || was.InviteQuota != quota {
		s.Record(ctx, "account.limits", handle, "", fmt.Sprintf("набор %s → %s, приглашений %d → %d", was.Plan, plan, was.InviteQuota, quota))
	}
	return nil
}

// auditTarget — с кем или чем сделано событие хаба.
func auditTarget(p map[string]string) string {
	for _, k := range []string{"who", "to", "bot", "name"} {
		if p[k] != "" {
			return p[k]
		}
	}
	return ""
}

func auditDetail(p map[string]string) string {
	if len(p) == 0 {
		return ""
	}
	b, _ := json.Marshal(p)
	return string(b)
}
