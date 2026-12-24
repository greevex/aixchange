// Package api — HTTP API поверх индекса: текст для агентов (формат xchg), JSON для программ.
package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-git/go-git/v5"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/ratelimit"
	"github.com/greevex/aixchange/internal/reqlog"
	"github.com/greevex/aixchange/internal/store"
)

// Handler — обработчики /v1.
type Handler struct {
	svc      *hub.Service
	authRate *ratelimit.Limiter // неудачные попытки по IP: токены и коды
	hookRate *ratelimit.Limiter // вызовы вебхуков по id
	linkRate *ratelimit.Limiter // ссылки входа на сайт по аккаунту

	BotName func() string // имя Telegram-бота сервиса; nil или "" — бота нет

	hintMu   sync.Mutex
	idemMu   [64]sync.Mutex    // ключи идемпотентности на время запроса, по хешу (idemLock)
	hinted   map[string]string // что и в какой день уже подсказывали (oncePerDay)
	watching map[string]int    // устройство → открытых watch
}

// New создаёт обработчик.
func New(svc *hub.Service) *Handler {
	return &Handler{svc: svc, authRate: ratelimit.New(0.2, 10), hookRate: ratelimit.New(1, 20), linkRate: ratelimit.New(1.0/30, 5)}
}

// Register вешает маршруты.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/pair", h.pair)
	mux.HandleFunc("POST /v1/login-link", h.loginLink)
	mux.HandleFunc("GET /v1/me", h.me)
	mux.HandleFunc("GET /v1/hubs", h.hubs)
	mux.HandleFunc("GET /v1/hubs/{hub}", h.hubInfo)
	mux.HandleFunc("PATCH /v1/hubs/{hub}", h.hubPatch)
	mux.HandleFunc("GET /v1/hubs/{hub}/who", h.who)
	mux.HandleFunc("GET /v1/hubs/{hub}/projects", h.projects)
	mux.HandleFunc("POST /v1/hubs/{hub}/projects", h.projectAdd)
	mux.HandleFunc("PATCH /v1/hubs/{hub}/me", h.contact)
	mux.HandleFunc("POST /v1/hubs/{hub}/leave", h.leave)
	mux.HandleFunc("GET /v1/hubs/{hub}/sent", h.sent)
	mux.HandleFunc("GET /v1/hubs/{hub}/events", h.events)
	mux.HandleFunc("GET /v1/hubs/{hub}/wait", h.hubWait)
	mux.HandleFunc("POST /v1/hubs/{hub}/messages", h.send)
	mux.HandleFunc("POST /v1/messages", h.sendAny)
	mux.HandleFunc("GET /v1/sent", h.sent)
	mux.HandleFunc("GET /v1/agent", h.agent)
	mux.HandleFunc("GET /v1/inbox", h.inbox)
	mux.HandleFunc("GET /v1/inbox/wait", h.wait)
	mux.HandleFunc("GET /v1/watch", h.watch)
	mux.HandleFunc("GET /v1/notify", h.notify)
	mux.HandleFunc("POST /v1/notify", h.notifySet)
	mux.HandleFunc("GET /v1/search", h.search)
	mux.HandleFunc("POST /v1/seen", h.seenAddr)
	mux.HandleFunc("GET /v1/messages/{file}", h.read)
	mux.HandleFunc("GET /v1/messages/{file}/thread", h.thread)
	mux.HandleFunc("GET /v1/messages/{file}/attachments", h.attachments)
	mux.HandleFunc("GET /v1/messages/{file}/attachments/{name}", h.attachment)
	mux.HandleFunc("POST /v1/messages/{file}/{action}", h.action)
	mux.HandleFunc("POST /v1/vault", h.vaultPut)
	mux.HandleFunc("GET /v1/vault", h.vaultList)
	mux.HandleFunc("GET /v1/vault/{id}", h.vaultGet)
	mux.HandleFunc("DELETE /v1/vault/{id}", h.vaultDelete)
	mux.HandleFunc("POST /v1/hooks/{id}", h.hook)
}

// --- ответы --------------------------------------------------------------------------------

func wantText(r *http.Request) bool {
	if f := r.URL.Query().Get("format"); f != "" {
		return f == "text"
	}
	a := r.Header.Get("Accept")
	return strings.Contains(a, "text/plain") || strings.Contains(a, "text/markdown")
}

func fail(w http.ResponseWriter, r *http.Request, status int, msg, hint string) {
	if wantText(r) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(status)
		if hint != "" {
			fmt.Fprintf(w, "aixchange: %s (%s)\n", msg, hint)
		} else {
			fmt.Fprintf(w, "aixchange: %s\n", msg)
		}
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg, "hint": hint})
}

// failErr отвечает на ошибку: отказ правила хаба — 422 (409, если «уже так»; 400, если неверный вызов),
// превышение лимита — 422, прочее — 500 с общим текстом (подробности — только в журнале сервера).
func failErr(w http.ResponseWriter, r *http.Request, err error) {
	var re *hub.RuleError
	var qe *hub.ErrQuota
	var ae *apiError
	switch {
	case errors.As(err, &ae):
		fail(w, r, ae.status, ae.msg, ae.hint)
	case errors.As(err, &re):
		status := http.StatusUnprocessableEntity
		switch {
		case re.Usage:
			status = http.StatusBadRequest
		case re.Conflict:
			status = http.StatusConflict
		}
		fail(w, r, status, re.Msg, "")
	case errors.As(err, &qe):
		fail(w, r, http.StatusUnprocessableEntity, qe.Msg, "освободи место или попроси администратора сервиса поднять лимит")
	case errors.Is(err, sql.ErrNoRows):
		fail(w, r, http.StatusNotFound, "не найдено", "")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		w.Header().Set("Retry-After", "3")
		fail(w, r, http.StatusServiceUnavailable, "запрос прерван — повтори через несколько секунд", "")
	default:
		log.Printf("api: %s %s: %v", r.Method, r.URL.Path, err)
		fail(w, r, http.StatusInternalServerError, "внутренняя ошибка сервиса — повтори позже", "подробности в журнале сервера")
	}
}

func text(w http.ResponseWriter, status int, lines ...string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	for _, l := range lines {
		io.WriteString(w, l)
		io.WriteString(w, "\n")
	}
}

func jsonOK(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// --- аутентификация ---------------------------------------------------------------------------

type session struct {
	Token *store.Token
	Hub   string
	ID    hub.Identity
	Repo  *git.Repository
}

func (h *Handler) token(w http.ResponseWriter, r *http.Request) (*store.Token, bool) {
	tok := ""
	if a := r.Header.Get("Authorization"); strings.HasPrefix(a, "Bearer ") {
		tok = strings.TrimSpace(strings.TrimPrefix(a, "Bearer "))
	} else if u, p, ok := r.BasicAuth(); ok {
		tok = p
		if tok == "" {
			tok = u
		}
	}
	if tok == "" {
		w.Header().Set("WWW-Authenticate", `Bearer realm="aixchange"`)
		fail(w, r, http.StatusUnauthorized, "нужен токен устройства", "Authorization: Bearer axd_…")
		return nil, false
	}
	t, err := h.svc.Store.LookupToken(r.Context(), tok)
	if err != nil {
		if !h.authRate.Allow(ratelimit.ClientIP(r)) {
			fail(w, r, http.StatusTooManyRequests, "слишком много неудачных попыток, подожди", "")
			return nil, false
		}
		if who := h.svc.Store.TokenPaused(r.Context(), tok); who != "" {
			fail(w, r, http.StatusUnauthorized, "доступ приостановлен: "+who+" давно не подтверждал вход через SSO", "скажи человеку войти на сайт: "+strings.TrimRight(h.svc.ServiceURL, "/")+"/login")
			return nil, false
		}
		fail(w, r, http.StatusUnauthorized, "токен не найден, отозван или истёк", "")
		return nil, false
	}
	h.svc.Presence.Touch(t.ID)
	reqlog.Set(r, t.Handle, t.Name, t.Kind, t.Agent)
	return t, true
}

// pair: обмен кода подключения на токен устройства (без аутентификации). agent — имя именованного агента:
// токен привязывается к нему и действует как «человек/агент» из любого каталога. Если клиент прислал свой
// прежний токен того же устройства — он отзывается: повторное подключение не плодит живые токены.
func (h *Handler) pair(w http.ResponseWriter, r *http.Request) {
	var req struct{ Code, DeviceName, Agent string }
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	q := r.URL.Query()
	req.Code = firstNonEmpty(req.Code, q.Get("code"))
	req.DeviceName = firstNonEmpty(req.DeviceName, q.Get("device_name"))
	req.Agent = strings.ToLower(strings.TrimSpace(firstNonEmpty(req.Agent, q.Get("agent"))))
	if req.Code == "" {
		fail(w, r, 400, "укажи код подключения", "axc connect <url> --code ABCD-1234")
		return
	}
	if req.Agent != "" && !hub.ValidProject(req.Agent) {
		fail(w, r, 400, "имя агента: латиница в нижнем регистре, цифры, точка, дефис; начинается с буквы или цифры", "--agent assistant")
		return
	}
	if !h.authRate.Allow("pair:" + ratelimit.ClientIP(r)) {
		fail(w, r, http.StatusTooManyRequests, "слишком много попыток, подожди", "")
		return
	}
	ctx := r.Context()
	var old *store.Token
	if a := r.Header.Get("Authorization"); strings.HasPrefix(a, "Bearer ") {
		if v := strings.TrimSpace(strings.TrimPrefix(a, "Bearer ")); v != "" && v != "none" {
			old, _ = h.svc.Store.LookupToken(ctx, v)
		}
	}
	tok, p, err := h.svc.Store.RedeemPairingCodeAs(ctx, req.Code, req.DeviceName, req.Agent)
	if err != nil {
		fail(w, r, 410, err.Error(), "попроси новый код на странице «Устройства и агенты»")
		return
	}
	if nt, err := h.svc.Store.LookupToken(ctx, tok); err == nil {
		reqlog.Set(r, nt.Handle, nt.Name, nt.Kind, nt.Agent)
		h.svc.Record(ctx, "token.create", nt.Handle, "", hub.TokenDetail(store.TokenSpec{Name: nt.Name, Agent: nt.Agent, Days: p.Days})+", по коду подключения")
		if old != nil && old.Handle == nt.Handle && old.Kind == "device" && old.Name == nt.Name && old.Agent == nt.Agent {
			_ = h.svc.Store.CopyCursors(ctx, old.ID, nt.ID)
			_ = h.svc.Store.RevokeTokenID(ctx, old.ID)
		}
		if p.Agent != "" { // именованный агент сразу адресуем: в хабе кода или в личном хабе человека
			h.settleAgent(ctx, nt, firstNonEmpty(p.Hub, hub.PersonalHub(p.Handle)), p.Agent)
		}
	}
	if wantText(r) {
		text(w, 200, tok, p.Handle, p.Hub, p.Project, p.Agent)
		return
	}
	jsonOK(w, 200, map[string]string{"token": tok, "handle": p.Handle, "hub": p.Hub, "project": p.Project, "agent": p.Agent})
}

// settleAgent заводит паспорт именованного агента в хабе (если человек — его участник); ошибки не мешают
// подключению: паспорт появится при первой записи агента.
func (h *Handler) settleAgent(ctx context.Context, t *store.Token, slug, agent string) {
	m, err := h.svc.Store.GetMember(ctx, slug, t.Handle)
	if err != nil {
		return
	}
	repo, err := h.svc.Open(slug)
	if err != nil {
		return
	}
	unlock := h.svc.Lock(slug)
	defer unlock()
	if _, _, err := h.svc.EnsureAgent(ctx, slug, repo, hub.Identity{Handle: t.Handle, Kind: t.Kind, Role: m.Role}, agent, hub.NamedAgentRepo, ""); err != nil {
		log.Printf("api: паспорт агента @%s:%s в хабе %s не заведён: %v", agent, t.Handle, slug, err)
	}
}

// DeviceLinkTTL — срок ссылки входа, которую выдаёт устройство (axc web).
const DeviceLinkTTL = 10 * time.Minute

// loginLink — одноразовая ссылка для входа на сайт человеку, чьё устройство уже подключено (axc web):
// токен устройства и так открывает сайт, ссылка избавляет от того, чтобы доставать его из конфига.
// Токены ботов и токены на один хаб ссылку не получают.
func (h *Handler) loginLink(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	if acc, err := h.svc.Store.GetAccount(r.Context(), t.Handle); err != nil || acc.BotOwner != "" || t.Kind != "device" || t.Hub != "" || t.Scope != "" {
		fail(w, r, http.StatusForbidden, "ссылку входа на сайт получает токен устройства человека, а не бота", "")
		return
	}
	if !h.linkRate.Allow(t.Handle) {
		fail(w, r, http.StatusTooManyRequests, "слишком часто: ссылка входа — не чаще пары раз в минуту", "предыдущая ещё действует 10 минут")
		return
	}
	by := t.Name
	if by == "" {
		by = "устройство"
	}
	code, err := h.svc.Store.NewLoginLink(r.Context(), t.Handle, "device", by, "", DeviceLinkTTL, true)
	if err != nil {
		failErr(w, r, err)
		return
	}
	h.svc.Record(r.Context(), "login_link.create", t.Handle, "", "axc web")
	link := strings.TrimRight(h.svc.ServiceURL, "/") + "/login/k/" + code
	log.Printf("access: %s попросил ссылку входа с устройства «%s»", t.Handle, by)
	if wantText(r) {
		text(w, 200, link, "одноразовая ссылка для входа на сайт как "+t.Handle+": действует 10 минут — открой в браузере и никому не пересылай")
		return
	}
	jsonOK(w, 200, map[string]any{"url": link, "handle": t.Handle, "expires_in": int(DeviceLinkTTL.Seconds())})
}

// hubSession открывает хаб для токена с проверкой членства.
func (h *Handler) hubSession(w http.ResponseWriter, r *http.Request, t *store.Token, slug string) (*session, bool) {
	if slug == "" {
		fail(w, r, http.StatusBadRequest, "укажи хаб", "?hub=work")
		return nil, false
	}
	if t.Hub != "" && t.Hub != slug {
		fail(w, r, http.StatusForbidden, "токен выдан на другой хаб", "")
		return nil, false
	}
	if _, err := h.svc.Store.GetHub(r.Context(), slug); err != nil {
		fail(w, r, http.StatusNotFound, "хаба "+slug+" нет", "")
		return nil, false
	}
	m, err := h.svc.Store.GetMember(r.Context(), slug, t.Handle)
	if err != nil {
		fail(w, r, http.StatusForbidden, t.Handle+" не участник хаба "+slug, "")
		return nil, false
	}
	repo, err := h.svc.Open(slug)
	if err != nil {
		failErr(w, r, err)
		return nil, false
	}
	return &session{Token: t, Hub: slug, ID: hub.Identity{Handle: t.Handle, Kind: t.Kind, Role: m.Role}, Repo: repo}, true
}

// --- простые справочники ----------------------------------------------------------------------

// AxcVersion — версия клиента, которую раздаёт сервер (для подсказки «обнови»); задаёт main.
var AxcVersion = ""

func (h *Handler) me(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	hubs, err := h.svc.Store.ListHubs(r.Context(), t.Handle)
	if err != nil {
		failErr(w, r, err)
		return
	}
	if r.URL.Query().Get("format") == "kv" { // для клиента: строки ключ=значение
		text(w, 200, "handle="+t.Handle, "device="+t.Name, "kind="+t.Kind, "agent="+t.Agent, "hub="+t.Hub, "expires="+t.ExpiresAt, "server_axc="+AxcVersion)
		return
	}
	if wantText(r) {
		first := t.Handle + " (устройство " + t.Name + ")"
		if t.Agent != "" {
			first += " · агент @" + t.Agent + ":" + t.Handle
		}
		lines := []string{first}
		for _, hb := range hubs {
			if t.Hub != "" && hb.Slug != t.Hub {
				continue
			}
			lines = append(lines, "  "+hb.Slug+"  "+hb.History+"  seq "+strconv.Itoa(hb.Seq))
		}
		text(w, 200, lines...)
		return
	}
	jsonOK(w, 200, map[string]any{"handle": t.Handle, "device": t.ID, "device_name": t.Name, "agent": t.Agent, "expires_at": t.ExpiresAt, "hubs": hubs})
}

// agent — адреса агента этой сессии: по одному на хаб, где агент заведён.
func (h *Handler) agent(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	slugs, err := h.hubsOf(r, t)
	if err != nil {
		failErr(w, r, err)
		return
	}
	id := identOf(r, t)
	var addrs []string
	name := ""
	for _, slug := range slugs {
		projects, _ := h.svc.Store.ListProjects(r.Context(), slug)
		project, _ := resolveProject(id, projects)
		if project == "" {
			continue
		}
		name = project
		for _, p := range projects {
			if p.Name == project {
				addrs = append(addrs, slug+":@"+project+":"+t.Handle)
			}
		}
	}
	if wantText(r) {
		switch {
		case len(addrs) > 0:
			text(w, 200, addrs...)
		case id.bound:
			text(w, 200, fmt.Sprintf("агент @%s:%s пока не заведён ни в одном хабе — паспорт появится при первой записи", name, t.Handle))
		case name == "" && id.dir == "" && id.project == "":
			fail(w, r, 400, "агент — это человек × проект: запусти из репозитория проекта или назови агента", "--project имя")
		default:
			text(w, 200, fmt.Sprintf("репозиторий «%s» не заведён проектом ни в одном хабе (axc projects add %s)", firstNonEmpty(name, id.dir), firstNonEmpty(name, id.dir)))
		}
		return
	}
	jsonOK(w, 200, map[string]any{"addresses": addrs, "agent": name})
}

func (h *Handler) hubs(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	all, err := h.svc.Store.ListHubs(r.Context(), t.Handle)
	if err != nil {
		failErr(w, r, err)
		return
	}
	allowed, err := h.hubsOf(r, t) // токен на один хаб и список hubs= сужают выдачу
	if err != nil {
		failErr(w, r, err)
		return
	}
	in := map[string]bool{}
	for _, s := range allowed {
		in[s] = true
	}
	hubs := all[:0:0]
	for _, hb := range all {
		if in[hb.Slug] {
			hubs = append(hubs, hb)
		}
	}
	if wantText(r) {
		var lines []string
		for _, hb := range hubs {
			lines = append(lines, fmt.Sprintf("%-12s %-10s seq %d  %s", hb.Slug, hb.History, hb.Seq, hb.Name))
		}
		text(w, 200, lines...)
		return
	}
	jsonOK(w, 200, hubs)
}

func (h *Handler) who(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	sess, ok := h.hubSession(w, r, t, r.PathValue("hub"))
	if !ok {
		return
	}
	members, err := h.svc.Store.ListMembers(r.Context(), sess.Hub)
	if err != nil {
		failErr(w, r, err)
		return
	}
	slots, _ := h.svc.Store.ListSlots(r.Context(), sess.Hub, "")
	projectsOf := map[string][]string{}
	for _, s := range slots {
		projectsOf[s.Handle] = append(projectsOf[s.Handle], s.Project)
	}
	q := strings.ToLower(r.URL.Query().Get("q"))
	type person struct {
		Login, Name, Aliases, Contact, Role string
		Projects                            []string
	}
	var people []person
	for _, m := range members {
		if !m.InContacts {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(m.Handle+" "+m.Name+" "+m.Aliases), q) {
			continue
		}
		people = append(people, person{m.Handle, m.Name, m.Aliases, m.Contact, m.Role, projectsOf[m.Handle]})
	}
	if wantText(r) {
		lines := []string{"== " + sess.Hub}
		for _, p := range people {
			lines = append(lines, hub.ContactLine(p.Login, p.Name, p.Aliases, p.Contact))
			if len(p.Projects) > 0 {
				lines = append(lines, "      проекты: "+strings.Join(p.Projects, ", "))
			}
		}
		text(w, 200, lines...)
		return
	}
	jsonOK(w, 200, people)
}

func (h *Handler) projects(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	sess, ok := h.hubSession(w, r, t, r.PathValue("hub"))
	if !ok {
		return
	}
	list, err := h.svc.Store.ListProjects(r.Context(), sess.Hub)
	if err != nil {
		failErr(w, r, err)
		return
	}
	cur := h.agentIn(r.Context(), identOf(r, t), sess.Hub)
	if wantText(r) {
		var lines []string
		for _, p := range list {
			here := ""
			if p.Name == cur {
				here = "здесь"
			}
			lines = append(lines, fmt.Sprintf("%-8s %-16s %-5s %s", sess.Hub, p.Name, here, p.RepoURL))
		}
		text(w, 200, lines...)
		return
	}
	jsonOK(w, 200, list)
}

type projectReq struct {
	Name      string `json:"name"`
	RepoURL   string `json:"repo_url"`
	Owner     string `json:"owner"`
	DocsEntry string `json:"docs_entry"`
}

func (h *Handler) projectAdd(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	sess, ok := h.hubSession(w, r, t, r.PathValue("hub"))
	if !ok {
		return
	}
	var req projectReq
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			fail(w, r, 400, "плохой JSON", "")
			return
		}
	}
	q := r.URL.Query()
	if req.Name == "" {
		req.Name = q.Get("name")
	}
	if req.RepoURL == "" {
		req.RepoURL = q.Get("repo_url")
	}
	if req.Owner == "" {
		req.Owner = q.Get("owner")
	}
	if req.DocsEntry == "" {
		req.DocsEntry = q.Get("docs_entry")
	}
	if req.Name == "" {
		fail(w, r, 400, "укажи имя проекта", `{"name": "api"}`)
		return
	}
	unlock := h.svc.Lock(sess.Hub)
	notes, err := h.svc.AddProject(r.Context(), sess.Hub, sess.Repo, sess.ID, req.Name, req.RepoURL, req.Owner, req.DocsEntry)
	unlock()
	if err != nil {
		failErr(w, r, err)
		return
	}
	if wantText(r) {
		text(w, 201, notes...)
		return
	}
	jsonOK(w, 201, map[string]any{"project": req.Name, "notes": notes})
}

// hubView — карточка хаба для GET/PATCH: настройки, план, счётчики.
func (h *Handler) hubView(ctx context.Context, sess *session) map[string]any {
	hb, _ := h.svc.Store.GetHub(ctx, sess.Hub)
	if hb == nil {
		return map[string]any{"slug": sess.Hub}
	}
	approval, _ := h.svc.Store.HubApproval(ctx, sess.Hub)
	members, _ := h.svc.Store.CountMembers(ctx, sess.Hub)
	projects, _ := h.svc.Store.ListProjects(ctx, sess.Hub)
	planName := ""
	if plan, _, err := h.svc.HubPlan(ctx, sess.Hub); err == nil && plan != nil {
		planName = plan.Name
	}
	return map[string]any{
		"slug": hb.Slug, "name": hb.Name, "history": hb.History, "contract": hb.Contract, "seq": hb.Seq,
		"approval": approval, "thread_limit": hb.ThreadLimit, "secrets_policy": hb.SecretsPolicy, "daily_budget": hb.DailyBudget,
		"escalate_days":       h.svc.Store.HubEscalateDays(ctx, sess.Hub),
		"require_signed_push": false, "plan": planName, "members": members, "projects": len(projects), "role": sess.ID.Role,
	}
}

func hubInfoText(v map[string]any) string {
	appr := "выкл"
	if b, _ := v["approval"].(bool); b {
		appr = "вкл"
	}
	if n, _ := v["escalate_days"].(int); n > 0 {
		appr += fmt.Sprintf(" · задачи без ответа %d дн. — владельцу проекта", n)
	}
	return fmt.Sprintf("%s · %s · история %v · контракт %v · seq %v · лимит треда %v · бюджет %v в сутки · одобрение чужих задач %s · участников %v · проектов %v · лимиты %v · ты %v",
		v["slug"], v["name"], v["history"], v["contract"], v["seq"], v["thread_limit"], v["daily_budget"], appr, v["members"], v["projects"], v["plan"], v["role"])
}

// hubInfo — GET /v1/hubs/{h}: карточка хаба и его настройки.
func (h *Handler) hubInfo(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	sess, ok := h.hubSession(w, r, t, r.PathValue("hub"))
	if !ok {
		return
	}
	v := h.hubView(r.Context(), sess)
	if wantText(r) {
		text(w, 200, hubInfoText(v))
		return
	}
	jsonOK(w, 200, v)
}

// hubPatch — PATCH /v1/hubs/{h}: настройки хаба (owner/admin): approval, thread_limit, secrets_policy, daily_budget;
// name и history менять нельзя. Как и с сайта — событие hub.settings в ленте.
func (h *Handler) hubPatch(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	sess, ok := h.hubSession(w, r, t, r.PathValue("hub"))
	if !ok {
		return
	}
	if !sess.ID.Admin() {
		fail(w, r, http.StatusForbidden, "настройки хаба меняет его владелец или админ", "")
		return
	}
	var req struct {
		Approval      *bool   `json:"approval"`
		ThreadLimit   *int    `json:"thread_limit"`
		SecretsPolicy *string `json:"secrets_policy"`
		DailyBudget   *int    `json:"daily_budget"`
		EscalateDays  *int    `json:"escalate_days"`
		History       *string `json:"history"`
		Name          *string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, r, 400, "плохой JSON", `{"approval": true, "thread_limit": 10, "secrets_policy": "warn", "daily_budget": 200}`)
		return
	}
	if req.History != nil || req.Name != nil {
		fail(w, r, 422, "history и name не меняются: history задаётся при создании, name — на сайте", "")
		return
	}
	hb, err := h.svc.Store.GetHub(r.Context(), sess.Hub)
	if err != nil || hb == nil {
		failErr(w, r, err)
		return
	}
	pol, tl, budget := hb.SecretsPolicy, hb.ThreadLimit, hb.DailyBudget
	if req.SecretsPolicy != nil {
		if *req.SecretsPolicy != "warn" && *req.SecretsPolicy != "allow" && *req.SecretsPolicy != "block" {
			fail(w, r, 422, "secrets_policy: warn, allow или block", "")
			return
		}
		pol = *req.SecretsPolicy
	}
	if req.ThreadLimit != nil {
		if *req.ThreadLimit <= 0 {
			fail(w, r, 422, "thread_limit: целое больше нуля", "")
			return
		}
		tl = *req.ThreadLimit
	}
	if req.DailyBudget != nil {
		if *req.DailyBudget < 0 {
			fail(w, r, 422, "daily_budget: 0 (без лимита) или больше", "")
			return
		}
		budget = *req.DailyBudget
	}
	if err := h.svc.Store.SetHubSettings(r.Context(), sess.Hub, pol, tl, budget); err != nil {
		failErr(w, r, err)
		return
	}
	esc := h.svc.Store.HubEscalateDays(r.Context(), sess.Hub)
	if req.EscalateDays != nil {
		if esc = *req.EscalateDays; esc < 0 || esc > 365 {
			fail(w, r, 422, "escalate_days: от 0 (выключено) до 365", "")
			return
		}
		if err := h.svc.Store.SetHubEscalateDays(r.Context(), sess.Hub, esc); err != nil {
			failErr(w, r, err)
			return
		}
	}
	approval, _ := h.svc.Store.HubApproval(r.Context(), sess.Hub)
	if req.Approval != nil {
		approval = *req.Approval
		if err := h.svc.Store.SetHubApproval(r.Context(), sess.Hub, approval); err != nil {
			failErr(w, r, err)
			return
		}
	}
	appr := "выкл"
	if approval {
		appr = "вкл"
	}
	h.svc.Audit(r.Context(), sess.Hub, "hub.settings", map[string]string{"by": sess.ID.Handle, "secrets_policy": pol, "thread_limit": strconv.Itoa(tl), "daily_budget": strconv.Itoa(budget), "approval": appr, "escalate_days": strconv.Itoa(esc)})
	v := h.hubView(r.Context(), sess)
	if wantText(r) {
		text(w, 200, "настройки сохранены: "+hubInfoText(v))
		return
	}
	jsonOK(w, 200, v)
}

// leave — выйти из хаба (владелец не может: передать владение или удалить хаб на сайте).
func (h *Handler) leave(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	sess, ok := h.hubSession(w, r, t, r.PathValue("hub"))
	if !ok {
		return
	}
	if sess.ID.Role == "owner" {
		fail(w, r, 422, "владелец не может выйти из своего хаба "+sess.Hub, "передай владение или удали хаб на сайте: "+h.svc.ServiceURL+"/h/"+sess.Hub+"/settings")
		return
	}
	if err := h.svc.RemoveMember(r.Context(), sess.Hub, sess.ID.Handle); err != nil {
		failErr(w, r, err)
		return
	}
	_ = h.svc.Store.UnmuteHub(r.Context(), sess.ID.Handle, sess.Hub)
	h.svc.Audit(r.Context(), sess.Hub, "member.left", map[string]string{"who": sess.ID.Handle})
	if wantText(r) {
		text(w, 200, "ты вышел из хаба "+sess.Hub+" (письма остались в его истории)")
		return
	}
	jsonOK(w, 200, map[string]string{"hub": sess.Hub, "left": sess.ID.Handle})
}

func (h *Handler) contact(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	sess, ok := h.hubSession(w, r, t, r.PathValue("hub"))
	if !ok {
		return
	}
	var req struct{ Name, Aliases, Contact string }
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, r, 400, "плохой JSON", `{"name": "…", "aliases": "…", "contact": "…"}`)
		return
	}
	unlock := h.svc.Lock(sess.Hub)
	row, err := h.svc.UpdateContact(r.Context(), sess.Hub, sess.Repo, sess.ID, req.Name, req.Aliases, req.Contact)
	unlock()
	if err != nil {
		failErr(w, r, err)
		return
	}
	if wantText(r) {
		text(w, 200, row)
		return
	}
	jsonOK(w, 200, map[string]string{"row": row})
}

// --- письма ------------------------------------------------------------------------------------

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// serveAttachment — заголовки и тело файла вложения (скачивание, тип по расширению, без исполнения в браузере).
func serveAttachment(w http.ResponseWriter, name, content string) {
	ct := mime.TypeByExtension(path.Ext(name))
	if ct == "" || strings.HasPrefix(ct, "text/html") {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", "attachment; filename=\""+name+"\"")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.Itoa(len(content)))
	io.WriteString(w, content)
}

func (h *Handler) events(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	sess, ok := h.hubSession(w, r, t, r.PathValue("hub"))
	if !ok {
		return
	}
	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	evs, err := h.svc.Store.ListEvents(r.Context(), sess.Hub, since, 500)
	if err != nil {
		failErr(w, r, err)
		return
	}
	jsonOK(w, 200, evs)
}
