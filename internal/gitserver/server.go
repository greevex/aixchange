// Package gitserver — git smart HTTP поверх go-git: clone/fetch/push хабов с проверкой
// каждого push в процессе сервера (без внешних хуков и без бинарника git).
package gitserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/revlist"

	"github.com/greevex/aixchange/internal/hub"
)

// Agent — строка agent в capabilities.
const Agent = "aixchange/0.1"

// Server — обработчики smart HTTP.
type Server struct {
	svc       *hub.Service
	clones    chan struct{} // семафор отдачи pack: сборка pack'а — память и процессор
	cloneWait time.Duration // сколько ждать свободного места, прежде чем ответить 503
}

const (
	maxClones = 4      // одновременных отдач pack на процесс
	maxHaves  = 10_000 // have в одном запросе upload-pack: остальные не учитываются
)

// New создаёт сервер над сервисом хабов.
func New(svc *hub.Service) *Server {
	return &Server{svc: svc, clones: make(chan struct{}, maxClones), cloneWait: 10 * time.Second}
}

// Register вешает маршруты /git/{hub}.git/… на mux.
func (s *Server) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /git/{repo}/info/refs", s.infoRefs)
	mux.HandleFunc("POST /git/{repo}/git-upload-pack", s.uploadPack)
	mux.HandleFunc("POST /git/{repo}/git-receive-pack", s.receivePack)
}

// Session — аутентифицированный доступ к хабу.
type Session struct {
	Slug string
	ID   hub.Identity
	Repo *git.Repository
}

// Authenticate — Basic auth: пароль (или логин, если пароль пуст) = токен; проверяет членство в хабе.
func (s *Server) Authenticate(w http.ResponseWriter, r *http.Request, slug string) (*Session, bool) {
	ctx := r.Context()
	user, pass, ok := r.BasicAuth()
	tok := pass
	if tok == "" {
		tok = user
	}
	if !ok || tok == "" {
		w.Header().Set("WWW-Authenticate", `Basic realm="aixchange"`)
		http.Error(w, "aixchange: нужен токен устройства (пароль в URL или credential helper)", http.StatusUnauthorized)
		return nil, false
	}
	t, err := s.svc.Store.LookupToken(ctx, tok)
	if err != nil {
		w.Header().Set("WWW-Authenticate", `Basic realm="aixchange"`)
		http.Error(w, "aixchange: токен не найден или отозван", http.StatusUnauthorized)
		return nil, false
	}
	if t.Hub != "" && t.Hub != slug {
		http.Error(w, "aixchange: токен выдан на другой хаб", http.StatusForbidden)
		return nil, false
	}
	if _, err := s.svc.Store.GetHub(ctx, slug); err != nil {
		http.Error(w, "aixchange: хаба "+slug+" нет", http.StatusNotFound)
		return nil, false
	}
	m, err := s.svc.Store.GetMember(ctx, slug, t.Handle)
	if err != nil {
		http.Error(w, "aixchange: "+t.Handle+" не участник хаба "+slug, http.StatusForbidden)
		return nil, false
	}
	repo, err := s.svc.Open(slug)
	if err != nil {
		log.Printf("hub %s: open: %v", slug, err)
		http.Error(w, "aixchange: репозиторий хаба недоступен", http.StatusInternalServerError)
		return nil, false
	}
	s.svc.Presence.Touch(t.ID)
	return &Session{Slug: slug, ID: hub.Identity{Handle: t.Handle, Kind: t.Kind, Role: m.Role}, Repo: repo}, true
}

func slugOf(r *http.Request) (string, bool) {
	repo := r.PathValue("repo")
	if !strings.HasSuffix(repo, ".git") {
		return "", false
	}
	return strings.TrimSuffix(repo, ".git"), true
}

// --- info/refs ------------------------------------------------------------------------------

func (s *Server) infoRefs(w http.ResponseWriter, r *http.Request) {
	slug, ok := slugOf(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	service := r.URL.Query().Get("service")
	if service != "git-upload-pack" && service != "git-receive-pack" {
		http.Error(w, "aixchange: только smart HTTP (git ≥ 1.6.6)", http.StatusForbidden)
		return
	}
	sess, ok := s.Authenticate(w, r, slug)
	if !ok {
		return
	}
	ar, err := advertise(sess.Repo, service)
	if err != nil {
		log.Printf("hub %s: advertise: %v", slug, err)
		http.Error(w, "aixchange: не удалось прочитать ссылки", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/x-"+service+"-advertisement")
	w.Header().Set("Cache-Control", "no-cache")
	enc := pktline.NewEncoder(w)
	_ = enc.EncodeString("# service=" + service + "\n")
	_ = enc.Flush()
	if err := ar.Encode(w); err != nil {
		log.Printf("hub %s: advertise encode: %v", slug, err)
	}
}

func advertise(repo *git.Repository, service string) (*packp.AdvRefs, error) {
	ar := packp.NewAdvRefs()
	_ = ar.Capabilities.Set(capability.Agent, Agent)
	_ = ar.Capabilities.Set(capability.OFSDelta)
	if service == "git-upload-pack" { // переговоры: клиент узнаёт общие коммиты и шлёт done, не перебирая всю историю
		_ = ar.Capabilities.Set(capability.MultiACKDetailed)
		_ = ar.Capabilities.Set(capability.MultiACK)
		_ = ar.Capabilities.Set(capability.NoDone)
	}
	if service == "git-receive-pack" {
		_ = ar.Capabilities.Set(capability.ReportStatus)
		_ = ar.Capabilities.Set(capability.Sideband64k) // причины отказа человеку: remote: aixchange: …
		_ = ar.Capabilities.Set(capability.DeleteRefs)  // без него git не шлёт удаление: вложение убирает админ
	}
	iter, err := repo.References()
	if err != nil {
		return nil, err
	}
	err = iter.ForEach(func(ref *plumbing.Reference) error {
		if ref.Type() == plumbing.HashReference {
			ar.References[ref.Name().String()] = ref.Hash()
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if head, err := repo.Reference(plumbing.HEAD, true); err == nil {
		h := head.Hash()
		ar.Head = &h
		_ = ar.Capabilities.Set(capability.SymRef, "HEAD:"+hub.MainRef.String())
	}
	return ar, nil
}

// --- upload-pack (clone, fetch, pull) -------------------------------------------------------

type uploadReq struct {
	wants, haves []plumbing.Hash
	done         bool
	caps         *capability.List
}

// readyFor — «ok_to_give_up»: от каждого want по родителям доходим до общего коммита (common); если все
// want-ы покрыты, серверу хватает общих коммитов и клиент может слать done.
func readyFor(repo *git.Repository, wants []plumbing.Hash, common map[plumbing.Hash]bool) bool {
	if len(common) == 0 {
		return false
	}
	seen := map[plumbing.Hash]bool{}
	for _, w := range wants {
		if common[w] {
			continue
		}
		stack := []plumbing.Hash{w}
		found := false
		for len(stack) > 0 && !found {
			h := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if seen[h] {
				continue
			}
			seen[h] = true
			c, err := object.GetCommit(repo.Storer, h)
			if err != nil {
				continue
			}
			for _, p := range c.ParentHashes {
				if common[p] {
					found = true
					break
				}
				stack = append(stack, p)
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// parseUploadRequest читает want/have/done из тела запроса (протокол v0, stateless). Повторные want
// схлопываются, have сверх maxHaves не учитываются (клиент получит pack чуть больше, а не отказ).
func parseUploadRequest(r io.Reader) (*uploadReq, error) {
	req := &uploadReq{caps: capability.NewList()}
	sc := pktline.NewScanner(r)
	first := true
	wanted := map[plumbing.Hash]bool{}
	for sc.Scan() {
		line := bytes.TrimSuffix(sc.Bytes(), []byte("\n"))
		fields := strings.Fields(string(line))
		if len(fields) == 0 {
			continue // flush между want и have / в конце; строка из пробелов
		}
		switch fields[0] {
		case "want":
			if len(fields) < 2 || !plumbing.IsHash(fields[1]) {
				return nil, fmt.Errorf("плохая строка want")
			}
			if h := plumbing.NewHash(fields[1]); !wanted[h] {
				wanted[h] = true
				req.wants = append(req.wants, h)
			}
			if first && len(fields) > 2 {
				_ = req.caps.Decode([]byte(strings.Join(fields[2:], " ")))
			}
			first = false
		case "have":
			if len(fields) >= 2 && plumbing.IsHash(fields[1]) && len(req.haves) < maxHaves {
				req.haves = append(req.haves, plumbing.NewHash(fields[1]))
			}
		case "done":
			req.done = true
		case "shallow", "deepen", "deepen-since", "deepen-not":
			return nil, fmt.Errorf("shallow clone не поддерживается: клонируй без --depth")
		}
	}
	if err := sc.Err(); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return req, nil
}

// checkWants — want только на вершины объявленных ссылок или на коммиты, достижимые из main: в stateless
// HTTP между объявлением ссылок и запросом main мог уйти вперёд (так же поступает git upload-pack). По
// произвольному хешу не отдаётся ничего: ни объекты, до которых не дойти по ссылкам, ни чужие вложения.
func checkWants(repo *git.Repository, wants []plumbing.Hash) error {
	tips := map[plumbing.Hash]bool{}
	iter, err := repo.References()
	if err != nil {
		return err
	}
	_ = iter.ForEach(func(ref *plumbing.Reference) error {
		if ref.Type() == plumbing.HashReference {
			tips[ref.Hash()] = true
		}
		return nil
	})
	need := map[plumbing.Hash]bool{}
	for _, w := range wants {
		if !tips[w] {
			need[w] = true
		}
	}
	if len(need) == 0 {
		return nil
	}
	tip, err := hub.Tip(repo)
	if err != nil {
		return err
	}
	seen := map[plumbing.Hash]bool{}
	for stack := []plumbing.Hash{tip}; len(stack) > 0 && len(need) > 0; {
		h := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if h.IsZero() || seen[h] {
			continue
		}
		seen[h] = true
		delete(need, h)
		if c, err := object.GetCommit(repo.Storer, h); err == nil {
			stack = append(stack, c.ParentHashes...)
		}
	}
	for h := range need {
		return &limitError{msg: "want " + h.String()[:8] + " — не вершина ссылки хаба и не её история: git fetch заново"}
	}
	return nil
}

func (s *Server) uploadPack(w http.ResponseWriter, r *http.Request) {
	slug, ok := slugOf(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	sess, ok := s.Authenticate(w, r, slug)
	if !ok {
		return
	}
	rd, err := body(r, nil, maxUploadBody)
	if err != nil {
		http.Error(w, "aixchange: плохое тело запроса", http.StatusBadRequest)
		return
	}
	req, err := parseUploadRequest(rd)
	if err != nil {
		http.Error(w, "aixchange: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(req.wants) == 0 {
		http.Error(w, "aixchange: пустой запрос", http.StatusBadRequest)
		return
	}
	if err := checkWants(sess.Repo, req.wants); err != nil {
		http.Error(w, "aixchange: "+err.Error(), http.StatusBadRequest)
		return
	}
	detailed := req.caps.Supports(capability.MultiACKDetailed)
	multi := detailed || req.caps.Supports(capability.MultiACK)
	noDone := req.caps.Supports(capability.NoDone)
	// общие коммиты: have, которые есть у нас (в stateless-режиме клиент повторяет все подтверждённые have)
	var haves []plumbing.Hash
	commonSet := map[plumbing.Hash]bool{}
	gotOther := false
	for _, h := range req.haves {
		if sess.Repo.Storer.HasEncodedObject(h) != nil {
			gotOther = true
			continue
		}
		haves = append(haves, h)
		commonSet[h] = true
	}
	// ready — ровно «в этом ответе уйдёт строка ACK … ready»: только detailed, раунд без done и без have,
	// которых у нас нет. Без done клиент ждёт pack лишь после ready; pack без него git принимает за мусор
	// в переговорах (fetch падает без текста или виснет), поэтому pack решается по этому же признаку.
	ready := detailed && !req.done && !gotOther && readyFor(sess.Repo, req.wants, commonSet)
	sendPack := req.done || (noDone && ready)
	// Сборка pack'а — память и процессор, поэтому одновременных отдач не больше maxClones; лишний клиент
	// ждёт cloneWait, потом получает 503.
	if sendPack {
		if !s.acquireClone(r) {
			w.Header().Set("Retry-After", "10")
			http.Error(w, "aixchange: сервер занят отдачей других клонов, повтори через несколько секунд", http.StatusServiceUnavailable)
			return
		}
		defer func() { <-s.clones }()
	}
	w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
	w.Header().Set("Cache-Control", "no-cache")
	enc := pktline.NewEncoder(w)
	for _, h := range haves {
		if detailed {
			_ = enc.EncodeString("ACK " + h.String() + " common\n")
		} else if multi {
			_ = enc.EncodeString("ACK " + h.String() + " continue\n")
		}
	}
	last := ""
	if len(haves) > 0 {
		last = haves[len(haves)-1].String()
	}
	if !req.done {
		if ready {
			_ = enc.EncodeString("ACK " + last + " ready\n")
		}
		if len(haves) == 0 || multi {
			_ = enc.EncodeString("NAK\n")
		}
		if !sendPack {
			return // клиент пришлёт следующую порцию have (и done)
		}
		// no-done: клиенту не нужен ещё один запрос с done — подтверждаем и сразу шлём пакет
		_ = enc.EncodeString("ACK " + last + "\n")
	} else if multi && len(haves) > 0 {
		_ = enc.EncodeString("ACK " + last + "\n")
	} else {
		_ = enc.EncodeString("NAK\n")
	}
	ignore, err := revlist.Objects(sess.Repo.Storer, haves, nil)
	if err != nil {
		log.Printf("hub %s: upload-pack haves: %v", slug, err)
		return
	}
	objs, err := revlist.Objects(sess.Repo.Storer, req.wants, ignore)
	if err != nil {
		log.Printf("hub %s: upload-pack wants: %v", slug, err)
		return
	}
	useRefDeltas := !req.caps.Supports(capability.OFSDelta)
	e := packfile.NewEncoder(w, sess.Repo.Storer, useRefDeltas)
	if _, err := e.Encode(objs, 10); err != nil {
		log.Printf("hub %s: upload-pack encode: %v", slug, err)
	}
}

// acquireClone занимает место в семафоре отдачи pack; ждёт не дольше cloneWait.
func (s *Server) acquireClone(r *http.Request) bool {
	select {
	case s.clones <- struct{}{}:
		return true
	default:
	}
	t := time.NewTimer(s.cloneWait)
	defer t.Stop()
	select {
	case s.clones <- struct{}{}:
		return true
	case <-t.C:
	case <-r.Context().Done():
	}
	return false
}

// --- receive-pack (push) --------------------------------------------------------------------

func (s *Server) receivePack(w http.ResponseWriter, r *http.Request) {
	slug, ok := slugOf(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	sess, ok := s.Authenticate(w, r, slug)
	if !ok {
		return
	}
	idle := &idleReader{r: r.Body, rc: http.NewResponseController(w), idle: readIdle}
	defer idle.clear()
	rd, err := body(r, idle, maxPushBody)
	if err != nil {
		http.Error(w, "aixchange: плохое тело запроса", http.StatusBadRequest)
		return
	}
	req := packp.NewReferenceUpdateRequest()
	if err := req.Decode(rd); err != nil {
		http.Error(w, "aixchange: не разобран запрос push: "+err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
	w.Header().Set("Cache-Control", "no-cache")

	in, err := s.svc.NewIncoming(slug)
	if err != nil {
		log.Printf("hub %s: карантин push: %v", slug, err)
		http.Error(w, "aixchange: не удалось принять push", http.StatusInternalServerError)
		return
	}
	defer in.Close()

	// side-band-64k: band 2 — строки человеку («remote: aixchange: отказ — причина» — правило хаба, повтор не
	// поможет; «remote: aixchange: …» — предупреждения и сбои), band 1 — report-status.
	sb := &sideband{enc: pktline.NewEncoder(w), on: req.Capabilities.Supports(capability.Sideband64k)}
	rs := packp.NewReportStatus()
	rs.UnpackStatus = "ok"
	// Pack принимается в карантин без замка хаба: медленный клиент держит только свой запрос, а не все записи
	// в хаб (API, веб, Telegram ждут тот же замок).
	err = unpack(in, req.Packfile)
	idle.clear()
	if err != nil {
		var le *limitError
		if errors.As(err, &le) {
			rs.UnpackStatus = le.msg
			sb.say("aixchange: отказ — " + le.msg)
		} else {
			log.Printf("hub %s: распаковка push от %s: %v", slug, sess.ID.Handle, err)
			rs.UnpackStatus = "unpack failed"
			sb.say("aixchange: push не распакован (" + err.Error() + "): повтори позже")
		}
		for _, cmd := range req.Commands {
			rs.CommandStatuses = append(rs.CommandStatuses, &packp.CommandStatus{ReferenceName: cmd.Name, Status: "unpack failed"})
		}
		if err := sb.report(w, rs); err != nil {
			log.Printf("hub %s: report-status: %v", slug, err)
		}
		return
	}
	// замок — только на проверку, перенос объектов из карантина, перестановку ссылки и индекс
	unlock := s.svc.Lock(slug)
	results := make([]cmdResult, len(req.Commands))
	for i, cmd := range req.Commands {
		results[i] = s.update(r.Context(), slug, in, sess, cmd)
	}
	unlock()
	for i, res := range results {
		for _, line := range res.say {
			sb.say(line)
		}
		rs.CommandStatuses = append(rs.CommandStatuses, &packp.CommandStatus{ReferenceName: req.Commands[i].Name, Status: res.status})
	}
	if err := sb.report(w, rs); err != nil {
		log.Printf("hub %s: report-status: %v", slug, err)
	}
}

// cmdResult — итог одной команды push: статус для report-status («ok» или причина) и строки sideband.
type cmdResult struct {
	status string
	say    []string
}

// refused — отказ правил хаба: повтор не поможет («remote: aixchange: отказ — …»).
func refused(msg string) cmdResult {
	return cmdResult{status: "aixchange: " + msg, say: []string{"aixchange: отказ — " + msg}}
}

// update применяет одну команду push. Вызывается под Lock(slug).
func (s *Server) update(ctx context.Context, slug string, in *hub.Incoming, sess *Session, cmd *packp.Command) cmdResult {
	var warnings []string
	var err error
	if cmd.Name == hub.MainRef {
		warnings, err = s.svc.Receive(ctx, slug, in, cmd.Old, cmd.New, sess.ID)
	} else if _, att := hub.IsAttRef(cmd.Name); att {
		warnings, err = s.svc.ReceiveAtt(ctx, slug, in, cmd.Name, cmd.Old, cmd.New, sess.ID)
	} else {
		return refused("в хабе одна ветка — main; теги и другие ветки не принимаются")
	}
	res := cmdResult{status: "ok"}
	for _, wmsg := range warnings {
		log.Printf("hub %s: %s: %s", slug, sess.ID.Handle, wmsg)
		res.say = append(res.say, "aixchange: "+wmsg)
	}
	if err == nil {
		return res
	}
	var re *hub.RuleError
	switch {
	case errors.Is(err, hub.ErrMoved):
		// гонка: кто-то записал раньше. Обычный отказ git, а не правило хаба: pull --rebase и повторить.
		res.status = "non-fast-forward"
		res.say = append(res.say, "aixchange: "+err.Error())
	case errors.As(err, &re):
		r := refused(re.Msg)
		r.say = append(res.say, r.say...)
		return r
	default:
		// сбой сервера, а не отказ правил: коммит остаётся у клиента, push можно повторить
		log.Printf("hub %s: receive от %s: %v", slug, sess.ID.Handle, err)
		res.status = "aixchange: сбой сервера при приёме push"
		res.say = append(res.say, "aixchange: сбой сервера при приёме push ("+err.Error()+"): коммит остался у тебя, повтори git push позже")
	}
	return res
}

// sideband — ответ receive-pack в side-band-64k, если клиент его запросил; иначе как есть.
type sideband struct {
	enc *pktline.Encoder
	on  bool
}

func (sb *sideband) say(msg string) {
	if sb.on {
		_ = sb.enc.Encode(append([]byte{2}, []byte(msg+"\n")...))
	}
}

func (sb *sideband) report(w io.Writer, rs *packp.ReportStatus) error {
	if !sb.on {
		return rs.Encode(w)
	}
	var buf bytes.Buffer
	if err := rs.Encode(&buf); err != nil {
		return err
	}
	data := buf.Bytes()
	for len(data) > 0 {
		n := len(data)
		if n > pktline.MaxPayloadSize-1 {
			n = pktline.MaxPayloadSize - 1
		}
		if err := sb.enc.Encode(append([]byte{1}, data[:n]...)); err != nil {
			return err
		}
		data = data[n:]
	}
	return sb.enc.Flush()
}
