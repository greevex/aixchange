package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/greevex/aixchange/internal/hub"
	"github.com/greevex/aixchange/internal/store"
)

// Vault v1: POST /v1/vault — положить, GET /v1/vault/{id} — прочитать (считается чтением),
// GET /v1/vault — список живых, DELETE /v1/vault/{id} — отозвать.

type vaultReq struct {
	Hub, To, Label, Value, TTL, Project string
	Once                                *bool
}

func (h *Handler) vaultPut(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	req := hub.SecretRequest{To: q.Get("to"), Label: q.Get("label"), Once: q.Get("once") != "0"}
	slug, ttl := q.Get("hub"), q.Get("ttl")
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		var j vaultReq
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&j); err != nil {
			fail(w, r, 400, "плохой JSON", `{"hub":"work","to":"@api:bob","label":"STRIPE_KEY","value":"…","ttl":"7d","once":true}`)
			return
		}
		slug, ttl = firstNonEmpty(j.Hub, slug), firstNonEmpty(j.TTL, ttl)
		req.To, req.Label, req.Project = firstNonEmpty(j.To, req.To), firstNonEmpty(j.Label, req.Label), firstNonEmpty(j.Project, req.Project)
		req.Value = []byte(j.Value)
		if j.Once != nil {
			req.Once = *j.Once
		}
	} else {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			fail(w, r, 400, "не прочитано тело", "")
			return
		}
		req.Value = raw
	}
	if req.To == "" {
		fail(w, r, 400, "укажи адресата", "to=@api:bob")
		return
	}
	d, err := hub.ParseTTL(ttl)
	if err != nil {
		fail(w, r, 400, err.Error(), "")
		return
	}
	req.TTL = d
	if rest, ok := strings.CutPrefix(req.To, hub.DirectPrefix+":"); ok && slug == "" {
		slug, req.To = hub.DirectPrefix, rest
	}
	if slug == hub.DirectPrefix {
		if slug, req.To, err = h.directHub(r.Context(), t, req.To); err != nil {
			failErr(w, r, err)
			return
		}
	}
	sess, ok := h.hubSession(w, r, t, slug)
	if !ok {
		return
	}
	if req.Project == "" {
		req.Project = h.agentIn(r.Context(), identOf(r, t), sess.Hub)
	}
	sec, err := h.svc.PutSecret(r.Context(), sess.Hub, sess.Repo, sess.ID, req)
	if err != nil {
		failVault(w, r, err)
		return
	}
	if wantText(r) {
		text(w, 201, secretLine(sec))
		return
	}
	jsonOK(w, 201, secretJSON(sec))
}

func (h *Handler) vaultGet(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	sec, err := h.svc.Store.GetSecret(r.Context(), r.PathValue("id"))
	if err != nil || !h.secretHubVisible(r, t, sec.Hub) { // чужому хабу — как несуществующий: ни секрета, ни имени хаба
		fail(w, r, http.StatusNotFound, "секрета "+r.PathValue("id")+" нет", "")
		return
	}
	sess, ok := h.hubSession(w, r, t, sec.Hub)
	if !ok {
		return
	}
	value, err := h.svc.ReadSecret(r.Context(), sess.ID, t.ID, sec)
	if err != nil {
		failVault(w, r, err)
		return
	}
	if wantText(r) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(value)
		return
	}
	out := secretJSON(sec)
	out["value"] = string(value)
	jsonOK(w, 200, out)
}

func (h *Handler) vaultList(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	slugs, err := h.hubsOf(r, t)
	if err != nil {
		failErr(w, r, err)
		return
	}
	var lines []string
	var items []map[string]any
	for _, slug := range slugs {
		m, err := h.svc.Store.GetMember(r.Context(), slug, t.Handle)
		if err != nil {
			continue
		}
		id := hub.Identity{Handle: t.Handle, Kind: t.Kind, Role: m.Role}
		list, err := h.svc.Store.ListSecrets(r.Context(), slug)
		if err != nil {
			failErr(w, r, err)
			return
		}
		for i := range list {
			sec := &list[i]
			if sec.FromHandle != t.Handle && !h.svc.CanReadSecret(r.Context(), id, sec) {
				continue
			}
			lines = append(lines, secretLine(sec))
			items = append(items, secretJSON(sec))
		}
	}
	if wantText(r) {
		if len(lines) == 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		text(w, 200, lines...)
		return
	}
	if items == nil {
		items = []map[string]any{}
	}
	jsonOK(w, 200, map[string]any{"secrets": items})
}

func (h *Handler) vaultDelete(w http.ResponseWriter, r *http.Request) {
	t, ok := h.token(w, r)
	if !ok {
		return
	}
	sec, err := h.svc.Store.GetSecret(r.Context(), r.PathValue("id"))
	if err != nil || !h.secretHubVisible(r, t, sec.Hub) { // чужому хабу — как несуществующий: ни секрета, ни имени хаба
		fail(w, r, http.StatusNotFound, "секрета "+r.PathValue("id")+" нет", "")
		return
	}
	sess, ok := h.hubSession(w, r, t, sec.Hub)
	if !ok {
		return
	}
	if sec.FromHandle != t.Handle && !sess.ID.Admin() {
		fail(w, r, http.StatusForbidden, "отозвать может автор или админ хаба", "")
		return
	}
	if err := h.svc.RevokeSecret(r.Context(), sec); err != nil {
		failErr(w, r, err)
		return
	}
	if wantText(r) {
		text(w, 200, "секрет "+sec.ID+" отозван")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func failVault(w http.ResponseWriter, r *http.Request, err error) {
	var ve *hub.ErrVault
	var qe *hub.ErrQuota
	switch {
	case errors.As(err, &ve):
		fail(w, r, ve.Status, ve.Msg, "")
	case errors.As(err, &qe):
		fail(w, r, http.StatusUnprocessableEntity, qe.Msg, "")
	default:
		failErr(w, r, err)
	}
}

func secretLine(sec *store.Secret) string {
	mode := "одноразовый"
	if !sec.Once {
		mode = "постоянный"
	}
	label := sec.Label
	if label == "" {
		label = "-"
	}
	return fmt.Sprintf("%s\t%s\t%s\t%s\tот %s\tдо %s\t%s\tчтений %d", sec.ID, sec.Hub, sec.ToLabel, label, sec.From(), sec.ExpiresAt, mode, sec.Reads)
}

func secretJSON(sec *store.Secret) map[string]any {
	return map[string]any{"id": sec.ID, "hub": sec.Hub, "to": sec.ToLabel, "label": sec.Label, "from": sec.From(),
		"created_at": sec.CreatedAt, "expires_at": sec.ExpiresAt, "once": sec.Once, "reads": sec.Reads}
}

// secretHubVisible — секрет из этого хаба можно хотя бы назвать: токен не ограничен другим хабом и его
// владелец — участник хаба. Иначе ответ — 404, как на несуществующий id (403 выдал бы, что секрет есть и где).
func (h *Handler) secretHubVisible(r *http.Request, t *store.Token, slug string) bool {
	if t.Hub != "" && t.Hub != slug {
		return false
	}
	_, err := h.svc.Store.GetMember(r.Context(), slug, t.Handle)
	return err == nil
}
