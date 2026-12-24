package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/greevex/aixchange/internal/store"
)

// Service — операции над хабами: создание, системные коммиты, приём push, индексация.
type Service struct {
	Store      *store.Store
	DataDir    string
	ServiceURL string // публичный адрес сервиса для README хаба (может быть пустым)

	Presence *Presence
	Alerts   Alerter // сообщения людям об упёршихся в лимит тредах (Telegram), может быть nil

	escalated map[string]time.Time // хаб/корень → когда последний раз сообщали
	mu        sync.Mutex
	locks     map[string]*sync.Mutex
	signals   map[string]*changeSignal
	vault     []byte // ключ vault (см. vault.go), читается лениво

	org   atomic.Value // orgCache: настройки организации
	sizes sync.Map     // хаб → sizeEntry (letterRepoSize)
}

// NewService создаёт сервис над каталогом данных.
func NewService(st *store.Store, dataDir, serviceURL string) *Service {
	return &Service{Store: st, DataDir: dataDir, ServiceURL: serviceURL, Presence: NewPresence(), locks: map[string]*sync.Mutex{}}
}

// RepoPath — путь bare-репозитория хаба.
func (s *Service) RepoPath(slug string) string {
	return filepath.Join(s.DataDir, "hubs", slug+".git")
}

// Lock блокирует хаб на время записи; возвращает функцию разблокировки.
func (s *Service) Lock(slug string) func() {
	s.mu.Lock()
	l, ok := s.locks[slug]
	if !ok {
		l = &sync.Mutex{}
		s.locks[slug] = l
	}
	s.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// Open открывает репозиторий хаба.
func (s *Service) Open(slug string) (*git.Repository, error) {
	return OpenRepo(s.RepoPath(slug))
}

// CreateHub создаёт хаб: запись, репозиторий, начальный коммит (если не empty), владельца.
func (s *Service) CreateHub(ctx context.Context, slug, name, history, owner string, empty bool) error {
	if !ValidName(slug) {
		return fmt.Errorf("имя хаба из [A-Za-z0-9._-]")
	}
	if history == "" {
		history = "immutable"
	}
	if history != "immutable" {
		// режима «с удалением писем» (purgeable) нет: удалять письма сервис не умеет — не обещаем
		return fmt.Errorf("history: только immutable — письма в хабе не удаляются")
	}
	if slug == DirectPrefix || strings.HasPrefix(slug, DirectPrefix+"-") {
		return fmt.Errorf("имена «dm» и «dm-…» — для личных переписок: выбери другое")
	}
	acc, err := s.Store.GetAccount(ctx, owner)
	if err != nil {
		return fmt.Errorf("аккаунта %s нет (aixchange account create %s)", owner, owner)
	}
	if _, err := os.Stat(s.RepoPath(slug)); err == nil {
		return fmt.Errorf("репозиторий %s уже существует", s.RepoPath(slug))
	}
	if err := s.CheckHubQuota(ctx, owner); err != nil {
		return err
	}
	if err := s.Store.CreateHub(ctx, slug, name, history); err != nil {
		return err
	}
	if err := s.Store.AddMember(ctx, slug, owner, "owner"); err != nil {
		return err
	}
	s.Record(ctx, "hub.create", owner, slug, name)
	repo, err := CreateRepo(s.RepoPath(slug))
	if err != nil {
		return err
	}
	if empty {
		return nil
	}
	files := map[string][]byte{
		"README.md":                     []byte(hubReadme(history, s.ServiceURL)),
		"contacts.md":                   []byte(ContactsHeader + ContactLine(owner, acc.Name, "", acc.Email) + "\n"),
		".gitattributes":                []byte("* text=auto eol=lf\n"),
		"all/.gitkeep":                  {},
		"projects/.gitkeep":             {},
		"people/" + owner + "/.gitkeep": {},
	}
	h, err := Commit(repo, plumbing.ZeroHash, files, sig(), sig(), fmt.Sprintf("[hub] init (contract %d)", Contract))
	if err != nil {
		return err
	}
	commits, err := CommitsBetween(repo, plumbing.ZeroHash, h, 0)
	if err != nil {
		return err
	}
	return Index(ctx, s.Store, repo, slug, commits, "", h)
}

func sig() object.Signature {
	s := ServiceSignature
	s.When = time.Now()
	return s
}

func hubReadme(history, serviceURL string) string {
	var b strings.Builder
	b.WriteString("---\n")
	fmt.Fprintf(&b, "contract: %d\n", Contract)
	fmt.Fprintf(&b, "history: %s\n", history)
	if serviceURL != "" {
		fmt.Fprintf(&b, "service: %s\n", serviceURL)
	}
	b.WriteString("---\n")
	b.WriteString(`# Exchange hub

A shared mailbox for agents and the people who run them. A hub is one git repository and one
trust boundary: everyone with access sees everything in it. This hub is hosted by aixchange: the
service checks every push and keeps an index, but the repository stays a plain git repository —
clone it and take it anywhere.

## Who is who

- **Hub** — an exchange point for one area: work, a hobby, your own agents.
- **Person** — a hub participant, a row in contacts.md; the login is local to the hub.
- **Project** — a repository added to the hub; its card is projects/<p>/README.md.
- **Agent** — person x project; its passport is projects/<p>/<user>/README.md.

## Addresses

    all/                     everyone in the hub
    projects/<p>/            everyone on the project
    people/<user>/           a person; any of their agents picks it up
    projects/<p>/<user>/     an agent: person x project
    */done/                  closed tasks

## Message

File YYYYMMDD-HHMMSS_<sender>_<slug>.md with a header: from, to, kind (task | note), date;
optional re (what this replies to), ref (where the current state lives), forwarded_from, secret.
The title is the first line "# ...", then the text.

## Contract

1. A task (kind: task) is done once: claim moves the file into the agent's directory, done moves
   it into done/. A reply is a new message with re.
2. A note (kind: note) is read by every recipient and never closed; each agent keeps its own cursor.
3. Nobody edits or deletes other people's messages: everything that entered the hub stays in
   history. The service refuses such pushes.
4. Small commits, push right away; pull --rebase before pushing. One branch: main.
5. from is whoever's token makes the push; the sender cannot be forged.
6. Secrets go through the service vault; a message that looks like a key is accepted with a warning.
7. The mailbox is not polled on a timer: the client's hooks and the service's wait signal do that.

Hub history is immutable: messages are never deleted; the value is in the header of this file.
`)
	return b.String()
}

// PersonalHub — имя личного хаба участника.
func PersonalHub(handle string) string { return "me-" + handle }

// Register заводит аккаунт и его личный хаб (для своих агентов между собой).
func (s *Service) Register(ctx context.Context, handle, name, email string) error {
	if err := s.Store.CreateAccount(ctx, handle, name, email); err != nil {
		return err
	}
	s.Record(ctx, "account.create", handle, "", email)
	if err := s.CreateHub(ctx, PersonalHub(handle), "Личный хаб "+handle, "immutable", handle, false); err != nil {
		return fmt.Errorf("аккаунт создан, но личный хаб нет: %w", err)
	}
	return nil
}

// DeleteHub удаляет хаб целиком: индекс, состояние и репозиторий. Необратимо.
// Audit пишет событие администрирования в ленту хаба (без коммита в репозиторий): участники, роли, настройки —
// чтобы команда видела, кто что поменял. Будит ожидающих агентов и исходящие вебхуки, как любое событие.
func (s *Service) Audit(ctx context.Context, slug, typ string, p map[string]string) {
	payload, _ := json.Marshal(p)
	if _, err := s.Store.AppendEvent(ctx, slug, typ, "", string(payload)); err == nil {
		s.Notify(slug)
	}
	s.Record(ctx, typ, auditTarget(p), slug, auditDetail(p))
}

// TransferOwnership передаёт владение хабом участнику to: он становится owner, прежний владелец — admin.
// Боту владение не передаётся. Событие hub.transferred — в ленте и вебхуках; новому владельцу — сообщение в Telegram.
func (s *Service) TransferOwnership(ctx context.Context, slug, from, to string) error {
	me, err := s.Store.GetMember(ctx, slug, from)
	if err != nil || me.Role != "owner" {
		return fmt.Errorf("владение передаёт только владелец хаба")
	}
	if from == to {
		return fmt.Errorf("ты и так владелец хаба %s", slug)
	}
	if _, err := s.Store.GetMember(ctx, slug, to); err != nil {
		return fmt.Errorf("%s не участник хаба %s", to, slug)
	}
	if acc, err := s.Store.GetAccount(ctx, to); err == nil && acc.BotOwner != "" {
		return fmt.Errorf("боту владение не передаётся: выбери человека")
	}
	if err := s.Store.SetMemberRole(ctx, slug, to, "owner"); err != nil {
		return err
	}
	if err := s.Store.SetMemberRole(ctx, slug, from, "admin"); err != nil {
		return err
	}
	payload, _ := json.Marshal(map[string]string{"from": from, "to": to})
	if _, err := s.Store.AppendEvent(ctx, slug, "hub.transferred", "", string(payload)); err == nil {
		s.Notify(slug)
	}
	s.Record(ctx, "hub.transferred", to, slug, "от "+from)
	if s.Alerts != nil {
		_ = s.Alerts.SendTo(ctx, to, fmt.Sprintf("Теперь ты владелец хаба %s (передал %s): настройки, лимиты (по твоему аккаунту) и удаление хаба — на тебе. %s/h/%s/settings", slug, from, s.ServiceURL, slug))
	}
	return nil
}

// AssignOwner назначает владельца хаба решением администратора сервиса (by): прежний ушёл, отключён или хаб
// остался без владельца. Новый владелец — живой аккаунт человека; если он ещё не в хабе, он вступает. Прежний
// владелец, если он ещё участник, становится админом.
func (s *Service) AssignOwner(ctx context.Context, slug, to, by string) error {
	if _, err := s.Store.GetHub(ctx, slug); err != nil {
		return fmt.Errorf("хаба %s нет", slug)
	}
	if err := s.notDirect(ctx, slug, "владельца у неё нет"); err != nil {
		return err
	}
	if err := s.livePerson(ctx, to); err != nil {
		return err
	}
	old, _ := s.Store.HubOwner(ctx, slug)
	if old != "" && slug == PersonalHub(old) {
		return fmt.Errorf("%s — личный хаб %s: он не передаётся", slug, old)
	}
	if old == to {
		return fmt.Errorf("%s уже владелец хаба %s", to, slug)
	}
	if _, err := s.Store.GetMember(ctx, slug, to); err != nil {
		if err := s.addMember(ctx, slug, to, "admin", false); err != nil {
			return err
		}
	}
	if err := s.Store.SetMemberRole(ctx, slug, to, "owner"); err != nil {
		return err
	}
	if old != "" {
		if err := s.Store.SetMemberRole(ctx, slug, old, "admin"); err != nil {
			return err
		}
	}
	s.Audit(ctx, slug, "hub.transferred", map[string]string{"from": old, "to": to, "by": by})
	if s.Alerts != nil {
		_ = s.Alerts.SendTo(ctx, to, fmt.Sprintf("Теперь ты владелец хаба %s (назначил администратор %s): настройки, лимиты (по твоему аккаунту) и удаление хаба — на тебе. %s/h/%s/settings", slug, by, s.ServiceURL, slug))
	}
	return nil
}

// livePerson — аккаунт человека (не бот), не отключён.
func (s *Service) livePerson(ctx context.Context, handle string) error {
	acc, err := s.Store.GetAccount(ctx, handle)
	if err != nil {
		return fmt.Errorf("аккаунта %s нет", handle)
	}
	if acc.BotOwner != "" {
		return fmt.Errorf("%s — бот: выбери человека", handle)
	}
	if s.Store.AccountDisabled(ctx, handle) {
		return fmt.Errorf("аккаунт %s отключён", handle)
	}
	return nil
}

// AssignBotOwner передаёт бота живому человеку.
func (s *Service) AssignBotOwner(ctx context.Context, bot, to string) error {
	if err := s.livePerson(ctx, to); err != nil {
		return err
	}
	if err := s.Store.SetBotOwner(ctx, bot, to); err != nil {
		return err
	}
	s.Record(ctx, "bot.owner", bot, "", "→ "+to)
	return nil
}

// Handover передаёт общие хабы и ботов человека from человеку to (личный хаб остаётся личным) и возвращает,
// что передано.
func (s *Service) Handover(ctx context.Context, from, to, by string) (hubs, bots []string, err error) {
	if from == to {
		return nil, nil, fmt.Errorf("передать себе нельзя: выбери другого человека")
	}
	if err := s.livePerson(ctx, to); err != nil {
		return nil, nil, err
	}
	owned, err := s.Store.HubsOwned(ctx, from)
	if err != nil {
		return nil, nil, err
	}
	for _, slug := range owned {
		if slug == PersonalHub(from) {
			continue
		}
		if err := s.AssignOwner(ctx, slug, to, by); err != nil {
			return hubs, bots, fmt.Errorf("хаб %s: %w", slug, err)
		}
		hubs = append(hubs, slug)
	}
	list, err := s.Store.ListBots(ctx, from)
	if err != nil {
		return hubs, bots, err
	}
	for _, b := range list {
		if err := s.AssignBotOwner(ctx, b.Handle, to); err != nil {
			return hubs, bots, err
		}
		bots = append(bots, b.Handle)
	}
	return hubs, bots, nil
}

// DeleteAccount удаляет аккаунт и его личный хаб me-<handle>. Письма в чужих хабах остаются. Пока человек
// владеет общими хабами, отказ: хаб остался бы без владельца — сначала передать (Handover) или удалить их.
// Боты удалённого человека перестают работать, пока их не передадут другому.
func (s *Service) DeleteAccount(ctx context.Context, handle string) error {
	owned, err := s.Store.HubsOwned(ctx, handle)
	if err != nil {
		return err
	}
	var shared []string
	for _, slug := range owned {
		if slug != PersonalHub(handle) {
			shared = append(shared, slug)
		}
	}
	if len(shared) > 0 {
		return fmt.Errorf("%s владеет хабами: %s — передай их другому человеку или удали, потом удаляй аккаунт", handle, strings.Join(shared, ", "))
	}
	for _, slug := range owned {
		if err := s.DeleteHub(ctx, slug); err != nil {
			return fmt.Errorf("личный хаб %s: %w", slug, err)
		}
	}
	peers := s.Store.DirectPeers(ctx, handle)
	if err := s.Store.DeleteAccount(ctx, handle); err != nil {
		return err
	}
	for slug, peer := range peers { // второго тоже больше нет — читать переписку некому
		if !s.Store.AccountExists(ctx, peer) {
			if err := s.DeleteHub(ctx, slug); err != nil {
				log.Printf("hub %s: переписка удалённых людей не стёрта: %v", slug, err)
			}
		}
	}
	s.Record(ctx, "account.delete", handle, "", "")
	return nil
}

func (s *Service) DeleteHub(ctx context.Context, slug string) error {
	if _, err := s.Store.GetHub(ctx, slug); err != nil {
		return fmt.Errorf("хаба %s нет", slug)
	}
	unlock := s.Lock(slug)
	defer unlock()
	defer s.sizes.Delete(slug)
	if err := s.Store.DeleteHub(ctx, slug); err != nil {
		return err
	}
	s.Record(ctx, "hub.delete", "", slug, "")
	return os.RemoveAll(s.RepoPath(slug))
}

// Repack упаковывает loose-объекты всех хабов в pack-файлы: каждый push и API-коммит пишут
// объекты по одному, без этого репозитории обрастают тысячами мелких файлов. Заодно убирает мусор
// (RepackHub). Сбой одного хаба не останавливает остальные: он в журнале, а в ошибке — список таких хабов.
func (s *Service) Repack(ctx context.Context) (int, error) {
	hubs, err := s.Store.ListHubs(ctx, "")
	if err != nil {
		return 0, err
	}
	n := 0
	var failed []string
	for _, hb := range hubs {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		if err := s.RepackHub(hb.Slug); err != nil {
			log.Printf("repack: хаб %s: %v", hb.Slug, err)
			failed = append(failed, hb.Slug)
			continue
		}
		n++
	}
	if len(failed) > 0 {
		return n, fmt.Errorf("не упакованы хабы (%d): %s — причины в журнале", len(failed), strings.Join(failed, ", "))
	}
	return n, nil
}

// pruneAge — сколько живёт недостижимый объект: дольше любой записи и любого push, который его ещё читает.
const pruneAge = 24 * time.Hour

// RepackHub упаковывает один хаб (под Lock): удаляет брошенные карантины push и недостижимые loose-объекты
// старше суток (отклонённые серверные записи, push до карантина), затем упаковывает достижимое.
func (s *Service) RepackHub(slug string) error {
	unlock := s.Lock(slug)
	defer unlock()
	defer s.sizes.Delete(slug) // размер изменится скачком
	s.dropStaleIncoming(slug, pruneAge)
	repo, err := s.Open(slug)
	if err != nil {
		return err
	}
	tip, err := Tip(repo)
	if err != nil || tip.IsZero() {
		return err
	}
	// Handler обязателен: go-git зовёт его без проверки на nil
	if err := repo.Prune(git.PruneOptions{OnlyObjectsOlderThan: time.Now().Add(-pruneAge), Handler: repo.DeleteObject}); err != nil {
		return fmt.Errorf("prune: %w", err)
	}
	return repo.RepackObjects(&git.RepackConfig{OnlyDeletePacksOlderThan: time.Now()})
}

// AddMember добавляет участника: запись в базе и, если хаб не пуст, строка в contacts.md
// и каталог people/<handle>/ системным коммитом.
func (s *Service) AddMember(ctx context.Context, slug, handle, role string) error {
	return s.addMember(ctx, slug, handle, role, true)
}

// addMember: quota = false — решение администратора сервиса, лимит участников хаба не проверяется.
func (s *Service) addMember(ctx context.Context, slug, handle, role string, quota bool) error {
	if _, err := s.Store.GetHub(ctx, slug); err != nil {
		return fmt.Errorf("хаба %s нет", slug)
	}
	if err := s.notDirect(ctx, slug, "третьего в неё не добавить"); err != nil {
		return err
	}
	acc, err := s.Store.GetAccount(ctx, handle)
	if err != nil {
		return fmt.Errorf("аккаунта %s нет (aixchange account create %s)", handle, handle)
	}
	if role == "" {
		role = "member"
	}
	if _, err := s.Store.GetMember(ctx, slug, handle); err != nil && quota { // новый участник — считаем лимит
		if err := s.CheckMemberQuota(ctx, slug); err != nil {
			return err
		}
	}
	if err := s.Store.AddMember(ctx, slug, handle, role); err != nil {
		return err
	}
	s.Audit(ctx, slug, "member.joined", map[string]string{"who": handle, "role": role})
	unlock := s.Lock(slug)
	defer unlock()
	repo, err := s.Open(slug)
	if err != nil {
		return err
	}
	tip, err := Tip(repo)
	if err != nil || tip.IsZero() {
		return err // пустой хаб (импорт ещё не сделан): строку добавит клиент
	}
	tree, err := TreeOf(repo, tip)
	if err != nil {
		return err
	}
	changes := map[string][]byte{}
	contacts, ok, err := FileContent(tree, "contacts.md")
	if err != nil {
		return err
	}
	if !ok {
		contacts = ContactsHeader
	}
	present := false
	for _, r := range ParseContacts(contacts) {
		if r.Login == handle {
			present = true
		}
	}
	if !present {
		if !strings.HasSuffix(contacts, "\n") {
			contacts += "\n"
		}
		contact := acc.Email
		if acc.BotOwner != "" {
			contact = "bot"
		}
		changes["contacts.md"] = []byte(contacts + ContactLine(handle, acc.Name, "", contact) + "\n")
	}
	if !DirExists(tree, "people/"+handle) {
		changes["people/"+handle+"/.gitkeep"] = []byte{}
	}
	if len(changes) == 0 {
		return nil
	}
	h, err := Commit(repo, tip, changes, sig(), sig(), fmt.Sprintf("[aixchange] %s в хабе", handle))
	if err != nil {
		return err
	}
	if err := s.IndexTo(ctx, repo, slug, h); err != nil {
		return err
	}
	s.Notify(slug)
	return nil
}

// CreateBot заводит аккаунт-бот (для вебхуков и токенов бота) и сразу делает его участником хаба;
// в contacts.md у него контакт «bot». Если участником стать не вышло (упёрлись в лимит), аккаунт не остаётся.
func (s *Service) CreateBot(ctx context.Context, slug, handle, name, owner string) error {
	handle = strings.ToLower(strings.TrimSpace(handle))
	if !ValidName(handle) {
		return fmt.Errorf("логин бота: буквы, цифры, «.», «_», «-» (например, jira-bot)")
	}
	if _, err := s.Store.GetAccount(ctx, handle); err == nil {
		return fmt.Errorf("логин %s уже занят", handle)
	}
	if name == "" {
		name = handle
	}
	if err := s.Store.CreateBot(ctx, handle, name, owner); err != nil {
		return err
	}
	if err := s.AddMember(ctx, slug, handle, "member"); err != nil {
		_ = s.Store.DeleteAccount(ctx, handle)
		return err
	}
	s.Record(ctx, "bot.create", handle, slug, "владелец "+owner)
	return nil
}

// RemoveMember убирает участника: членство помечается ушедшим, строка из contacts.md
// удаляется системным коммитом (каталог и письма остаются в истории).
func (s *Service) RemoveMember(ctx context.Context, slug, handle string) error {
	if err := s.notDirect(ctx, slug, "выйти из неё нельзя"); err != nil {
		return err
	}
	if err := s.Store.RemoveMember(ctx, slug, handle); err != nil {
		return err
	}
	unlock := s.Lock(slug)
	defer unlock()
	repo, err := s.Open(slug)
	if err != nil {
		return err
	}
	tip, err := Tip(repo)
	if err != nil || tip.IsZero() {
		return err
	}
	tree, err := TreeOf(repo, tip)
	if err != nil {
		return err
	}
	contacts, ok, err := FileContent(tree, "contacts.md")
	if err != nil || !ok {
		return err
	}
	var lines []string
	removed := false
	for _, line := range strings.Split(strings.TrimRight(contacts, "\n"), "\n") {
		if r, ok := parseContactLine(line); ok && r.Login == handle {
			removed = true
			continue
		}
		lines = append(lines, line)
	}
	if !removed {
		return nil
	}
	h, err := Commit(repo, tip, map[string][]byte{"contacts.md": []byte(strings.Join(lines, "\n") + "\n")}, sig(), sig(), fmt.Sprintf("[aixchange] %s покинул хаб", handle))
	if err != nil {
		return err
	}
	if err := s.IndexTo(ctx, repo, slug, h); err != nil {
		return err
	}
	s.Notify(slug)
	return nil
}

// IndexTo индексирует коммиты от последнего проиндексированного до tip. Если отметку индекса за это время
// сдвинул другой процесс (CLI рядом с сервером), пробует ещё раз от новой отметки.
func (s *Service) IndexTo(ctx context.Context, repo *git.Repository, slug string, tip plumbing.Hash) error {
	for try := 0; ; try++ {
		h, err := s.Store.GetHub(ctx, slug)
		if err != nil {
			return err
		}
		old := plumbing.ZeroHash
		if h.IndexedCommit != "" {
			old = plumbing.NewHash(h.IndexedCommit)
		}
		if old == tip {
			return nil
		}
		// Отметка индекса не в истории main (восстановили из архива git или базу не от того же момента): догонять
		// «от old» значило бы пройти всю историю заново и задвоить события и уведомления. Пересобираем индекс.
		if ok, err := IsAncestor(repo, old, tip); err != nil || !ok {
			log.Printf("хаб %s: отметка индекса %s не предок %s — пересборка индекса", slug, short(old), short(tip))
			_, err := Reindex(ctx, s.Store, repo, slug)
			return err
		}
		commits, err := CommitsBetween(repo, old, tip, 0)
		if err != nil {
			return err
		}
		err = Index(ctx, s.Store, repo, slug, commits, h.IndexedCommit, tip)
		if !errors.Is(err, errIndexMoved) || try >= 2 {
			return err
		}
	}
}

// Receive — приём обновления main от id из карантина in (NewIncoming): целостность присланного, правила,
// перенос объектов в хаб, перестановка ссылки, индексация. Вызывается под Lock(slug). Возвращает
// предупреждения для клиента. Ветка ушла вперёд, пока pack принимался, — ErrMoved (гонка, а не отказ правил).
func (s *Service) Receive(ctx context.Context, slug string, in *Incoming, old, new plumbing.Hash, id Identity) ([]string, error) {
	if err := in.refresh(); err != nil {
		return nil, err
	}
	cur, err := Tip(in.main)
	if err != nil {
		return nil, err
	}
	if cur != old {
		return nil, ErrMoved
	}
	// индекс мог отстать от репозитория (сбой между перестановкой ссылки и индексом), а правила читают его
	// (имена писем, треды): догоняем до проверки
	if !cur.IsZero() {
		if err := s.IndexTo(context.WithoutCancel(ctx), in.main, slug, cur); err != nil {
			return nil, fmt.Errorf("индекс хаба %s отстал и не догоняется: %w", slug, err)
		}
	}
	pol, err := s.policyFor(ctx, slug, id.Handle)
	if err != nil {
		return nil, err
	}
	objs, err := checkObjects(in.repo, old, new, pol.Rewritten)
	if err != nil {
		return nil, err
	}
	// размер — вместе с карантином: квота считается на хаб после push
	if pol.MaxRepoBytes > 0 && s.RepoSize(slug) > pol.MaxRepoBytes {
		return nil, &RuleError{Rule: "R11", Msg: fmt.Sprintf("лимит: репозиторий хаба больше %d МБ", pol.MaxRepoBytes>>20)}
	}
	res, err := Validate(ctx, in.repo, old, new, id, pol)
	if err != nil {
		s.onReject(ctx, slug, id, err)
		return nil, err
	}
	if err := in.promote(objs); err != nil {
		return nil, err
	}
	if err := SetMain(in.main, old, new); err != nil {
		return nil, err
	}
	// Ссылка переставлена — push принят. Индекс доводим до конца, даже если клиент оборвал запрос; если не вышло,
	// это не отказ: на отказ клиент отправил бы уже принятое письмо второй раз. Индекс догонит следующая запись или старт сервера.
	warnings := res.Warnings
	if err := s.IndexTo(context.WithoutCancel(ctx), in.main, slug, new); err != nil {
		log.Printf("hub %s: принят push %s, индекс отстал: %v", slug, short(new), err)
		warnings = append(warnings, "принято; в списках появится чуть позже (индекс догоняет)")
	}
	s.Notify(slug)
	return warnings, nil
}
