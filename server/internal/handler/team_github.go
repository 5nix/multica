package handler

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/teamrepos"
)

type PersonalGrants interface {
	Registrations() []teamrepos.GitHubRegistration
	ConnectPersonal(context.Context, teamrepos.GitHubRegistration, string, string) error
	Disconnect(context.Context, teamrepos.GitHubRegistration) error
}

type personalGitHub struct {
	grants           PersonalGrants
	client, redirect string
	connections      map[int64]*personalConnection
}

type personalInstallation struct {
	ID        int64  `json:"id"`
	Account   string `json:"account"`
	Connected bool   `json:"connected"`
}

type personalConnection struct {
	registration teamrepos.GitHubRegistration
	mu           sync.Mutex
	pending      pendingAuthorization
}

type pendingAuthorization struct {
	session, state, verifier string
	expires                  time.Time
}

// Only configured registrations can start a grant. State never contains a
// user identifier, installation, credential or return URL.
func (a *TeamRepoAdapter) EnablePersonalGitHub(directory []teamrepos.GitHubRegistration, grants PersonalGrants, client, redirect string) error {
	u, err := url.Parse(redirect)
	if grants == nil || client == "" || err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.EscapedPath() != "/auth/team-github" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return teamrepos.ErrDenied
	}
	g := &personalGitHub{grants: grants, client: client, redirect: redirect, connections: make(map[int64]*personalConnection)}
	for _, r := range directory {
		if r.Source != teamrepos.Personal {
			continue
		}
		if r.Workspace == "" || r.User == "" || r.InstallationID <= 0 || g.connections[r.InstallationID] != nil {
			return teamrepos.ErrDenied
		}
		g.connections[r.InstallationID] = &personalConnection{registration: r}
	}
	a.github = g
	return nil
}

func (c *personalConnection) begin(actor teamrepos.Actor, now time.Time) (string, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var nonce [64]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", "", err
	}
	p := pendingAuthorization{session: actor.Session, state: base64.RawURLEncoding.EncodeToString(nonce[:32]), verifier: base64.RawURLEncoding.EncodeToString(nonce[32:]), expires: now.Add(10 * time.Minute)}
	digest := sha256.Sum256([]byte(p.verifier))
	c.pending = p
	return p.state, base64.RawURLEncoding.EncodeToString(digest[:]), nil
}

// Serialize exchange and disconnect for one installation. Consume the state
// before contacting the provider, even when its response is lost.
func (c *personalConnection) finish(ctx context.Context, actor teamrepos.Actor, state string, now time.Time, exchange func(context.Context, string) error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.pending
	if p.session != actor.Session || p.state == "" || subtle.ConstantTimeCompare([]byte(state), []byte(p.state)) != 1 || !now.Before(p.expires) {
		return teamrepos.ErrStale
	}
	c.pending = pendingAuthorization{}
	return exchange(ctx, p.verifier)
}

func (h *Handler) TeamGitHubRequest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	if h.TeamRepos == nil || h.TeamRepos.github == nil || !h.FeatureFlags.IsEnabled(r.Context(), featureflags.TeamRepos, false) {
		http.NotFound(w, r)
		return
	}
	actor, ok := h.teamRepoActor(w, r)
	if !ok {
		return
	}
	g := h.TeamRepos.github
	allowed := func(c *personalConnection) bool {
		return c != nil && c.registration.Workspace == actor.Workspace && c.registration.User == actor.User
	}
	if r.Method == http.MethodGet {
		active := map[teamrepos.GitHubRegistration]bool{}
		for _, v := range g.grants.Registrations() {
			active[v] = true
		}
		list := []personalInstallation{}
		for _, c := range g.connections {
			if allowed(c) {
				reg := c.registration
				list = append(list, personalInstallation{reg.InstallationID, reg.Account, active[reg]})
			}
		}
		sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
		writeJSON(w, 200, map[string]any{"installations": list})
		return
	}
	param := chi.URLParam(r, "installationId")
	id, err := strconv.ParseInt(param, 10, 64)
	c := g.connections[id]
	if r.Method != http.MethodPost || err != nil || strconv.FormatInt(id, 10) != param || !allowed(c) {
		http.NotFound(w, r)
		return
	}
	var input *struct {
		State string `json:"state"`
		Code  string `json:"code"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	action := chi.URLParam(r, "action")
	if dec.Decode(&input) != nil || input == nil || dec.Decode(new(any)) != io.EOF || (action == "complete" && (input.State == "" || strings.TrimSpace(input.Code) == "")) || (action != "complete" && (input.State != "" || input.Code != "")) {
		writeError(w, 400, "invalid authorization request")
		return
	}
	switch action {
	case "connect":
		state, challenge, err := c.begin(actor, time.Now())
		if err != nil {
			writeError(w, 500, "authorization unavailable")
			return
		}
		q := url.Values{"client_id": {g.client}, "redirect_uri": {g.redirect}, "state": {state}, "code_challenge": {challenge}, "code_challenge_method": {"S256"}}
		writeJSON(w, 200, map[string]string{"url": "https://github.com/login/oauth/authorize?" + q.Encode()})
		return
	case "complete":
		err = c.finish(r.Context(), actor, input.State, time.Now(), func(ctx context.Context, verifier string) error {
			return h.TeamRepos.service.ChangeGrant(c.registration.Principal, func() error { return g.grants.ConnectPersonal(ctx, c.registration, input.Code, verifier) })
		})
		if err != nil {
			teamRepoError(w, err)
			return
		}
	case "disconnect":
		c.mu.Lock()
		c.pending = pendingAuthorization{}
		err = h.TeamRepos.service.ChangeGrant(c.registration.Principal, func() error { return g.grants.Disconnect(r.Context(), c.registration) })
		c.mu.Unlock()
		if err != nil {
			writeError(w, 502, "revocation unconfirmed")
			return
		}
	default:
		http.NotFound(w, r)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
