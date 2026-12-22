package hub

import (
	"context"
	"fmt"
	"log"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/greevex/aixchange/internal/store"
)

// Личная переписка двух людей — отдельный скрытый хаб на двоих (вид store.KindDirect): граница доступа у писем
// одна — хаб, поэтому личное письмо не могут прочесть ни участники общих хабов, ни администратор сервиса на
// сайте. Владельца и админов у такого хаба нет, третьего в него не добавить, выйти нельзя. Заводится сам при
// первом письме на адрес dm:<логин>. (Тот, у кого есть доступ к диску сервера, прочтёт и его: шифрования нет.)

// DirectPrefix — «хаб» в адресе личного письма: dm:bob.
const DirectPrefix = "dm"

// canonical — логин так, как он записан в аккаунте: «kdoe» → «KDoe»; незнакомый — как есть.
func (s *Service) canonical(ctx context.Context, handle string) string {
	if h := s.Store.AccountLike(ctx, handle); h != "" {
		return h
	}
	return handle
}

// DirectHub — хаб личной переписки me и with; нет — заводит. Писать можно тому, с кем есть общий хаб.
func (s *Service) DirectHub(ctx context.Context, me, with string) (string, error) {
	with = s.canonical(ctx, with)
	if with == "" || with == me || with == "me" {
		return "", &RuleError{Rule: "R5", Msg: "dm: — письмо другому человеку: dm:bob; себе — в личный хаб, адрес me"}
	}
	acc, err := s.Store.GetAccount(ctx, with)
	if err != nil {
		return "", &RuleError{Rule: "R5", Msg: "человека " + with + " нет"}
	}
	a, b := me, with
	if b < a {
		a, b = b, a
	}
	if slug := s.Store.DirectHub(ctx, a, b); slug != "" {
		return slug, nil
	}
	if acc.BotOwner != "" {
		return "", &RuleError{Rule: "R5", Msg: with + " — бот: личных писем он не читает"}
	}
	if !s.Store.ShareHub(ctx, me, with) {
		return "", &RuleError{Rule: "R5", Msg: "человека " + with + " нет ни в одном из твоих хабов: личное письмо — тому, с кем есть общий хаб"}
	}
	if info, err := s.Store.GetAccountInfo(ctx, with); err != nil || info.Disabled {
		return "", &RuleError{Rule: "R5", Msg: "аккаунт " + with + " отключён"}
	}
	unlock := s.Lock("dm:" + a + ":" + b)
	defer unlock()
	if slug := s.Store.DirectHub(ctx, a, b); slug != "" { // завёл встречный запрос
		return slug, nil
	}
	slug := "dm-" + a + "-" + b
	for i := 2; ; i++ { // «a-b» + «c» и «a» + «b-c» дают одно имя
		if _, err := s.Store.GetHub(ctx, slug); err != nil {
			break
		}
		slug = fmt.Sprintf("dm-%s-%s-%d", a, b, i)
	}
	peer, err := s.Store.GetAccount(ctx, me)
	if err != nil {
		return "", err
	}
	repo, err := CreateRepo(s.RepoPath(slug))
	if err != nil {
		return "", err
	}
	files := map[string][]byte{
		"README.md":                  []byte(hubReadme("immutable", s.ServiceURL)),
		"contacts.md":                []byte(ContactsHeader + ContactLine(me, peer.Name, "", "") + "\n" + ContactLine(with, acc.Name, "", "") + "\n"),
		".gitattributes":             []byte("* text=auto eol=lf\n"),
		"all/.gitkeep":               {},
		"projects/.gitkeep":          {},
		"people/" + me + "/.gitkeep": {}, "people/" + with + "/.gitkeep": {},
	}
	h, err := Commit(repo, plumbing.ZeroHash, files, sig(), sig(), fmt.Sprintf("[hub] init (contract %d)", Contract))
	if err != nil {
		return "", err
	}
	if err := s.Store.CreateDirectHub(ctx, slug, "Личное: "+a+" и "+b, a, b); err != nil {
		return "", err
	}
	commits, err := CommitsBetween(repo, plumbing.ZeroHash, h, 0)
	if err != nil {
		return "", err
	}
	if err := Index(context.WithoutCancel(ctx), s.Store, repo, slug, commits, "", h); err != nil {
		log.Printf("hub %s: заведён, индекс отстал: %v", slug, err)
	}
	return slug, nil
}

// DirectAddr разбирает адрес личного письма без «dm:»: bob или @api:bob. Агент собеседника получит письмо, только
// если уже писал в эту переписку сам; иначе оно придёт человеку — его увидят все его агенты.
func (s *Service) DirectAddr(ctx context.Context, me, to string) (slug, addr string, err error) {
	a, err := ParseAddr(to, me, func(name string) (string, bool) { return s.canonical(ctx, name), true }, func(string) bool { return true })
	if err != nil {
		return "", "", &RuleError{Rule: "R5", Msg: err.Error()}
	}
	if a.User == "" {
		return "", "", &RuleError{Rule: "R5", Msg: "личное письмо — человеку: dm:bob"}
	}
	if slug, err = s.DirectHub(ctx, me, a.User); err != nil {
		return "", "", err
	}
	if a.Project != "" && s.Store.HasSlot(ctx, slug, a.Project, a.User) {
		return slug, "@" + a.Project + ":" + a.User, nil
	}
	return slug, a.User, nil
}

// notDirect — отказ для действий, которых у личной переписки нет.
func (s *Service) notDirect(ctx context.Context, slug, what string) error {
	if h, err := s.Store.GetHub(ctx, slug); err == nil && h.Kind == store.KindDirect {
		return &RuleError{Rule: "R17", Msg: "это личная переписка двух людей: " + what}
	}
	return nil
}

// HubLabel — как назвать хаб человеку: у личной переписки имя служебное, показывать его незачем.
func HubLabel(slug string) string {
	if strings.HasPrefix(slug, DirectPrefix+"-") {
		return "лично"
	}
	return slug
}
