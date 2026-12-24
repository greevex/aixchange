package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash/fnv"
	"net/http"
	"sort"
	"strings"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/store"
)

// apiError — отказ с кодом ответа: для вспомогательных функций, которые не пишут ответ сами.
type apiError struct {
	status    int
	msg, hint string
}

func (e *apiError) Error() string { return e.msg }

// ident — кто делает запрос: человек и, если известно, его агент (человек × проект).
//
// Агент определяется так: токен, привязанный к агенту, — всегда этот агент; иначе проект, названный явно
// (--project, переменная окружения, git config); иначе проект, в карточке которого записан origin клона;
// иначе имя каталога репозитория. Вне репозитория и без привязки агента нет — это человек.
type ident struct {
	project  string // назван явно или привязан к токену
	dir      string // имя каталога репозитория
	repo     string // origin репозитория, без учётных данных
	docs     string // точка входа в документацию репозитория (для паспорта)
	auto     bool   // агента можно завести в хабе при первой записи (клиент в репозитории или токен агента)
	bound    bool   // токен привязан к агенту
	asPerson bool   // подписать человеком нарочно
	strict   bool   // отказать, если агент не определён, а не подписывать молча человеком
}

func identOf(r *http.Request, t *store.Token) ident {
	q := r.URL.Query()
	if t.Agent != "" {
		return ident{project: t.Agent, bound: true, auto: true, strict: q.Get("strict") == "1"}
	}
	if q.Get("as_person") == "1" {
		return ident{asPerson: true}
	}
	return ident{
		project: strings.TrimSpace(q.Get("project")), dir: strings.TrimSpace(q.Get("dir")),
		repo: hub.StripCreds(strings.TrimSpace(q.Get("repo"))), docs: strings.TrimSpace(q.Get("docs")),
		auto: q.Get("auto") == "1", strict: q.Get("strict") == "1",
	}
}

// resolveProject — проект запроса среди проектов хаба; warn — что сказать клиенту (репозиторий назван в
// нескольких карточках).
func resolveProject(id ident, projects []store.Project) (project, warn string) {
	if id.asPerson {
		return "", ""
	}
	if id.project != "" {
		return id.project, ""
	}
	if want := hub.NormRepo(id.repo); want != "" {
		found, n := "", 0
		for _, p := range projects {
			if hub.NormRepo(p.RepoURL) == want {
				found = p.Name
				n++
			}
		}
		if n == 1 {
			return found, ""
		}
		if n > 1 {
			warn = "этот репозиторий назван в карточках нескольких проектов хаба — закрепи один: git config aixchange.project <имя>"
		}
	}
	if hub.ValidProject(id.dir) {
		return id.dir, warn
	}
	return "", warn
}

// agentIn — агент запроса в хабе slug (только чтение: ничего не заводит).
func (h *Handler) agentIn(ctx context.Context, id ident, slug string) string {
	if id.asPerson {
		return ""
	}
	if id.project != "" {
		return id.project
	}
	if id.repo == "" && id.dir == "" {
		return ""
	}
	projects, _ := h.svc.Store.ListProjects(ctx, slug)
	p, _ := resolveProject(id, projects)
	return p
}

// signer — от чьего имени записать письмо в хаб сессии: проект-агент и предупреждения клиенту.
// Агента заводит сам (карточка проекта и паспорт), когда клиент работает в репозитории или токен привязан
// к агенту. fallback — проект, которому адресовано исходное письмо (для ответа вне репозитория).
// Вызывать под Lock хаба.
func (h *Handler) signer(ctx context.Context, sess *session, id ident, fallback string) (string, []string, error) {
	if id.asPerson {
		return "", nil, nil
	}
	projects, _ := h.svc.Store.ListProjects(ctx, sess.Hub)
	project, warn := resolveProject(id, projects)
	var notes []string
	if warn != "" {
		notes = append(notes, warn)
	}
	if project == "" {
		project = fallback
	}
	me := sess.ID.Handle
	if project == "" {
		if id.strict && sess.Token.Kind == "device" {
			return "", nil, &hub.RuleError{Rule: "R6", Usage: true, Msg: "письмо подписал бы только человек: запусти из репозитория проекта, назови агента (--project имя) или подпиши человеком нарочно (--as-person)"}
		}
		return "", notes, nil
	}
	if h.svc.Store.HasSlot(ctx, sess.Hub, project, me) {
		return project, notes, nil
	}
	exists := false
	for _, p := range projects {
		if p.Name == project {
			exists = true
		}
	}
	if !(id.bound || id.auto || exists) {
		if id.strict {
			return "", nil, &hub.RuleError{Rule: "R6", Usage: true, Msg: fmt.Sprintf("проекта %s нет в хабе %s: заведи его (axc projects add %s --hub %s) или подпиши человеком (--as-person)", project, sess.Hub, project, sess.Hub)}
		}
		return "", append(notes, fmt.Sprintf("проекта %s нет в хабе %s: письмо подписано только человеком (axc projects add %s)", project, sess.Hub, project)), nil
	}
	repoURL := id.repo
	if id.bound && repoURL == "" {
		repoURL = hub.NamedAgentRepo
	}
	_, added, err := h.svc.EnsureAgent(ctx, sess.Hub, sess.Repo, sess.ID, project, repoURL, id.docs)
	if err != nil {
		if exists {
			return project, append(notes, "паспорт агента не заведён: "+err.Error()), nil
		}
		return "", append(notes, fmt.Sprintf("агент @%s:%s в хабе не заведён (%s): письмо подписано только человеком", project, me, err.Error())), nil
	}
	return project, append(notes, added...), nil
}

// hubsOf — хабы запроса: хабы участника в пределах токена (токен на один хаб) и списка hubs=a,b;
// ?hub= выбирает один из них. Хаб вне этих пределов — отказ, а не тихий обход привязки токена.
func (h *Handler) hubsOf(r *http.Request, t *store.Token) ([]string, error) {
	list, err := h.svc.Store.ListHubs(r.Context(), t.Handle)
	if err != nil {
		return nil, err
	}
	q := r.URL.Query()
	only := map[string]bool{}
	for _, s := range strings.Split(q.Get("hubs"), ",") {
		if s = strings.TrimSpace(s); s != "" {
			only[s] = true
		}
	}
	var out []string
	for _, hb := range list {
		if t.Hub != "" && hb.Slug != t.Hub {
			continue
		}
		if len(only) > 0 && !only[hb.Slug] {
			continue
		}
		out = append(out, hb.Slug)
	}
	if one := q.Get("hub"); one != "" {
		for _, s := range out {
			if s == one {
				return []string{one}, nil
			}
		}
		if t.Hub != "" && t.Hub != one {
			return nil, &apiError{http.StatusForbidden, "токен выдан на другой хаб", ""}
		}
		if len(only) > 0 && !only[one] {
			return nil, &apiError{http.StatusForbidden, "хаб " + one + " вне списка хабов этой сессии", "AIXCHANGE_HUBS"}
		}
		return nil, &apiError{http.StatusForbidden, t.Handle + " не участник хаба " + one, "axc hubs"}
	}
	return out, nil
}

// fileSession открывает хаб письма file: названный в ?hub= или единственный хаб участника, где такой файл есть.
// Имя письма уникально в хабе, а между хабами почти не повторяется — клиенту не нужно угадывать хаб.
func (h *Handler) fileSession(w http.ResponseWriter, r *http.Request, t *store.Token, file string) (*session, bool) {
	if slug := r.URL.Query().Get("hub"); slug != "" {
		return h.hubSession(w, r, t, slug)
	}
	allowed, err := h.hubsOf(r, t)
	if err != nil {
		failErr(w, r, err)
		return nil, false
	}
	in := map[string]bool{}
	for _, s := range allowed {
		in[s] = true
	}
	found, err := h.svc.Store.HubsWithFile(r.Context(), t.Handle, file)
	if err != nil {
		failErr(w, r, err)
		return nil, false
	}
	var hubs []string
	for _, s := range found {
		if in[s] {
			hubs = append(hubs, s)
		}
	}
	switch len(hubs) {
	case 0:
		fail(w, r, http.StatusNotFound, "нет файла "+file+" ни в одном из твоих хабов", "axc inbox")
		return nil, false
	case 1:
		return h.hubSession(w, r, t, hubs[0])
	}
	fail(w, r, http.StatusConflict, "файл "+file+" есть в хабах "+strings.Join(hubs, ", ")+": укажи хаб", hubs[0]+":"+file)
	return nil, false
}

// addrHub выбирает хаб для адреса to, когда клиент его не назвал: префикс «хаб:» в самом адресе; иначе
// единственный хаб, где адрес существует; all и me без префикса идут в хаб по умолчанию (для me — в личный).
// При неоднозначности — отказ со списком хабов и тем, кто прочитает письмо в каждом.
// directHub — хаб личной переписки по адресу без «dm:». Токену на один хаб она недоступна.
func (h *Handler) directHub(ctx context.Context, t *store.Token, to string) (slug, addr string, err error) {
	if t.Hub != "" || t.Kind == "bot" {
		return "", "", &apiError{http.StatusForbidden, "личное письмо — от человека или его агента: этот токен выдан на один хаб", ""}
	}
	return h.svc.DirectAddr(ctx, t.Handle, to)
}

func (h *Handler) addrHub(r *http.Request, t *store.Token, to, defaultHub string) (slug, addr string, err error) {
	allowed, err := h.hubsOf(r, t)
	if err != nil {
		return "", "", err
	}
	if len(allowed) == 0 {
		return "", "", &apiError{http.StatusForbidden, "у " + t.Handle + " нет ни одного хаба", "тебя ещё никуда не пригласили"}
	}
	if rest, ok := strings.CutPrefix(to, hub.DirectPrefix+":"); ok {
		return h.directHub(r.Context(), t, rest)
	}
	if i := strings.Index(to, ":"); i > 0 {
		for _, s := range allowed {
			if s == to[:i] {
				return s, to[i+1:], nil
			}
		}
	}
	ctx := r.Context()
	direct := h.svc.Store.DirectPeers(ctx, t.Handle) // личная переписка — только по адресу dm:<логин>, сама не выбирается
	common := allowed[:0:0]
	for _, s := range allowed {
		if direct[s] == "" {
			common = append(common, s)
		}
	}
	if allowed = common; len(allowed) == 1 {
		return allowed[0], to, nil
	}
	type cand struct {
		slug    string
		readers int
	}
	var cands []cand
	var firstErr error
	for _, s := range allowed {
		repo, err := h.svc.Open(s)
		if err != nil {
			continue
		}
		tree, _, err := hub.TipTree(repo)
		if err != nil {
			continue
		}
		a, err := hub.ParseAddr(to, t.Handle, hub.ResolverFromContacts(hub.ContactsOf(tree)), func(p string) bool { return hub.HasProject(tree, p) })
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		_ = a
		n, _ := h.svc.Store.CountMembers(ctx, s)
		cands = append(cands, cand{s, n})
	}
	if len(cands) == 0 {
		if firstErr != nil {
			return "", "", &hub.RuleError{Rule: "R5", Msg: firstErr.Error()}
		}
		return "", "", &apiError{http.StatusUnprocessableEntity, "адрес " + to + " не найден ни в одном из твоих хабов", "axc who"}
	}
	if len(cands) == 1 {
		return cands[0].slug, to, nil
	}
	pick := func(want string) bool {
		for _, c := range cands {
			if c.slug == want {
				slug = want
				return true
			}
		}
		return false
	}
	// all и me без префикса — в хаб по умолчанию из конфига клиента; без него me — в личный хаб
	low := strings.ToLower(to)
	if (low == "all" || low == "me") && defaultHub != "" && pick(defaultHub) {
		return slug, to, nil
	}
	if low == "me" && pick(hub.PersonalHub(t.Handle)) {
		return slug, to, nil
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].slug < cands[j].slug })
	var parts []string
	for _, c := range cands {
		who := fmt.Sprintf("%d %s", c.readers, plural(c.readers, "участник", "участника", "участников"))
		if c.readers <= 1 {
			who = "только ты"
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", c.slug, who))
	}
	return "", "", &apiError{http.StatusConflict, "адрес " + to + " есть в нескольких хабах: " + strings.Join(parts, ", "), "уточни: " + cands[0].slug + ":" + to}
}

// --- идемпотентность ---------------------------------------------------------------------------

// idemKey — заголовок Idempotency-Key (до 200 символов); повтор записи с тем же ключом отдаёт первый результат.
func idemKey(r *http.Request) string {
	k := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(k) > 200 {
		k = k[:200]
	}
	return k
}

// fingerprint — отпечаток запроса на запись: тот же ключ с другим письмом — ошибка клиента, а не повтор.
func fingerprint(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:8])
}

// idemLock держит ключ идемпотентности до конца запроса: повтор, пришедший во время первой записи, ждёт её
// и получает её результат, а не пишет второе письмо. Замков фиксированное число, ключи делят их по хешу.
// Порядок всегда «ключ, потом замок хаба», поэтому взаимной блокировки нет.
func (h *Handler) idemLock(r *http.Request, handle string) func() {
	key := idemKey(r)
	if key == "" {
		return func() {}
	}
	f := fnv.New32a()
	_, _ = f.Write([]byte(handle + "\x00" + key))
	m := &h.idemMu[f.Sum32()%uint32(len(h.idemMu))]
	m.Lock()
	return m.Unlock
}

// idemHit — если ключ уже отработал, отвечает сохранённым результатом и возвращает true.
func (h *Handler) idemHit(w http.ResponseWriter, r *http.Request, handle, verb, fp string) bool {
	key := idemKey(r)
	if key == "" {
		return false
	}
	it, err := h.svc.Store.GetIdem(r.Context(), handle, key)
	if err != nil || it == nil {
		return false
	}
	if it.Fingerprint != "" && fp != "" && it.Fingerprint != fp {
		fail(w, r, http.StatusUnprocessableEntity, "этот ключ идемпотентности уже использован для другого письма", "для нового письма — новый ключ")
		return true
	}
	if wantText(r) {
		text(w, 200, verb+": "+it.Hub+":"+it.Path+" (повтор: ключ уже отработал)")
		return true
	}
	jsonOK(w, 200, map[string]any{"hub": it.Hub, "path": it.Path, "file": it.File, "repeat": true})
	return true
}

func (h *Handler) idemStore(r *http.Request, handle, hubSlug, path, file, fp string) {
	if key := idemKey(r); key != "" {
		_ = h.svc.Store.PutIdemFP(context.WithoutCancel(r.Context()), handle, key, hubSlug, path, file, fp)
	}
}
