// Package teamrepos models repository policy. It holds no credentials.
package teamrepos

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"sync"
	"time"
)

var (
	ErrDenied    = errors.New("repository access denied")
	ErrStale     = errors.New("expired or superseded repository change")
	ErrExpand    = errors.New("installation needs all repositories")
	ErrUncertain = errors.New("write outcome requires reconciliation")
	ErrDuplicate = errors.New("write already completed")
)

type Source string

const (
	Personal     Source = "personal"
	Organization Source = "organization"
)

type Scope struct {
	Workspace                 string
	Source                    Source
	AccountID, InstallationID int64
}

type Actor struct {
	Workspace, User, Session string
	GitHubID                 int64
	Member, Admin            bool
}

// Identity resolves authenticated sessions and active claims from server state.
// Current must verify the workspace binding to the requested installation.
// Resolve must verify project access, agent, runtime, generation, output visibility,
// and the exact permitted operation. Never infer the initiator from a daemon.
type Identity interface {
	Current(context.Context, Scope) (Actor, error)
	Resolve(context.Context, Claim, Operation) (Binding, error)
}

// Principal selects user authorization for personal calls and an explicitly
// approved installation for organization calls. Adapters must never switch.
type Principal struct {
	Scope
	User string
}

type Installation struct {
	Scope
	Active, All bool
}

type Repository struct {
	Scope
	ID         int64
	Name       string
	ProjectURL string
}

// GitHub checks current effective permissions for every request. Only ErrDenied
// means definitive loss of access. Transient failures must return other errors.
type GitHub interface {
	Installation(context.Context, Principal) (Installation, error)
	Repository(context.Context, Principal, int64, Operation) (Repository, error)
	Search(context.Context, Principal, string, string) ([]Repository, string, error)
	Write(context.Context, Binding, Operation) error
}

type Policy struct {
	Version  uint64
	All      bool
	Selected []int64
}

type pending struct {
	actor   Actor
	token   string
	expires time.Time
	next    Policy
}

type Service struct {
	identity  Identity
	github    GitHub
	mu        sync.Mutex
	local     *localStore
	closed    bool
	closeOnce sync.Once
	closeErr  error
	inFlight  sync.WaitGroup
	policies  map[Principal]Policy
	changes   map[Principal]*pending
	grants    map[Principal]grantGeneration
	writes    map[effect]effectState
}

func New(identity Identity, github GitHub) *Service {
	return &Service{identity: identity, github: github, policies: make(map[Principal]Policy), changes: make(map[Principal]*pending), grants: make(map[Principal]grantGeneration), writes: make(map[effect]effectState)}
}

func (s *Service) principal(ctx context.Context, scope Scope, manage bool) (Principal, Actor, error) {
	if scope.Workspace == "" || scope.AccountID <= 0 || scope.InstallationID <= 0 {
		return Principal{}, Actor{}, ErrDenied
	}
	a, err := s.identity.Current(ctx, scope)
	if err != nil {
		return Principal{}, Actor{}, err
	}
	return principalFor(scope, a, manage)
}

func principalFor(scope Scope, a Actor, manage bool) (Principal, Actor, error) {
	p := Principal{Scope: scope}
	if scope.Workspace == "" || scope.AccountID <= 0 || scope.InstallationID <= 0 || a.Workspace != scope.Workspace || !a.Member || a.User == "" || (manage && a.Session == "") {
		return Principal{}, Actor{}, ErrDenied
	}
	switch scope.Source {
	case Personal:
		if a.GitHubID != scope.AccountID {
			return Principal{}, Actor{}, ErrDenied
		}
		p.User = a.User
	case Organization:
		if manage && !a.Admin {
			return Principal{}, Actor{}, ErrDenied
		}
	default:
		return Principal{}, Actor{}, ErrDenied
	}
	return p, a, nil
}

func (s *Service) installation(ctx context.Context, p Principal) (Installation, error) {
	i, err := s.github.Installation(ctx, p)
	if err != nil {
		return Installation{}, err
	}
	if !i.Active || i.Scope != p.Scope {
		return Installation{}, ErrDenied
	}
	return i, nil
}

func (s *Service) check(ctx context.Context, p Principal, id int64, op Operation) error {
	if id <= 0 {
		return ErrDenied
	}
	r, err := s.github.Repository(ctx, p, id, op)
	if err != nil {
		return err
	}
	if r.ID != id || r.Scope != p.Scope {
		return ErrDenied
	}
	return nil
}

func (s *Service) snapshot(p Principal) Policy {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Policy{}
	}
	v := s.policies[p]
	v.Selected = slices.Clone(v.Selected)
	return v
}

// Settings returns saved choices and the live installation range separately.
func (s *Service) Settings(ctx context.Context, scope Scope) (Policy, Installation, error) {
	p, _, err := s.principal(ctx, scope, true)
	if err != nil {
		return Policy{}, Installation{}, err
	}
	gen, ok := s.grant(p)
	if !ok {
		return Policy{}, Installation{}, ErrDenied
	}
	i, err := s.installation(ctx, p)
	if err != nil {
		return Policy{}, Installation{}, err
	}
	v := s.snapshot(p)
	// Local settings expose only readable choices, without pruning history.
	if s.local != nil {
		v.Selected, err = s.readable(ctx, p, v.Selected, true)
		if err != nil {
			return Policy{}, Installation{}, err
		}
	}
	if !s.currentGrant(p, gen) {
		return Policy{}, Installation{}, ErrDenied
	}
	return v, i, nil
}

// Search is the manager's picker, including candidates not yet selected.
func (s *Service) Search(ctx context.Context, scope Scope, query, cursor string) ([]Repository, string, error) {
	p, _, err := s.principal(ctx, scope, true)
	if err != nil {
		return nil, "", err
	}
	gen, ok := s.grant(p)
	if !ok {
		return nil, "", ErrDenied
	}
	if _, err = s.installation(ctx, p); err != nil {
		return nil, "", err
	}
	page, next, err := s.github.Search(ctx, p, query, cursor)
	if err != nil {
		return nil, "", err
	}
	policy := s.snapshot(p)
	for i, r := range page {
		if r.Scope != scope || r.ID <= 0 {
			return nil, "", ErrDenied
		}
		if scope.Source != Personal || (!policy.All && !slices.Contains(policy.Selected, r.ID)) {
			page[i].ProjectURL = ""
		}
	}
	if !s.currentGrant(p, gen) {
		return nil, "", ErrDenied
	}
	return page, next, nil
}

type Change string

const (
	Select  Change = "select"
	Enable  Change = "enable"
	Disable Change = "disable"
)

// Begin stages a versioned change. ErrExpand with a token means the caller
// should request broader installation access before finishing the change.
func (s *Service) Begin(ctx context.Context, scope Scope, version uint64, change Change, ids []int64) (string, error) {
	p, a, err := s.principal(ctx, scope, true)
	if err != nil {
		return "", err
	}
	gen, ok := s.grant(p)
	if !ok {
		return "", ErrDenied
	}
	i, err := s.installation(ctx, p)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.policies[p]
	if s.closed || s.grants[p].version != gen || version != v.Version || version == ^uint64(0) {
		return "", ErrStale
	}
	if change != Select && len(ids) != 0 {
		return "", ErrDenied
	}
	switch change {
	case Select:
		if v.All {
			return "", ErrDenied
		}
		v.Selected = slices.Clone(ids)
		slices.Sort(v.Selected)
		if len(ids) > 0 && v.Selected[0] <= 0 {
			return "", ErrDenied
		}
		v.Selected = slices.Compact(v.Selected)
	case Enable:
		v.All = true
	case Disable:
		v.All = false
	default:
		return "", ErrDenied
	}
	token := rand.Text()
	s.changes[p] = &pending{a, token, time.Now().Add(10 * time.Minute), v}
	if v.All && !i.All {
		return token, ErrExpand
	}
	return token, nil
}

// Finish consumes the challenge before checking live access, including on
// cancellation or failure. A newer intent supersedes any in-flight callback.
func (s *Service) Finish(ctx context.Context, scope Scope, token string, confirmed bool) error {
	p, a, err := s.principal(ctx, scope, true)
	if err != nil {
		return err
	}
	s.mu.Lock()
	c, ok := s.changes[p]
	if !ok || token == "" || c.token != token || c.actor != a {
		s.mu.Unlock()
		return ErrStale
	}
	c.token = ""
	old := s.policies[p]
	s.mu.Unlock()
	if !time.Now().Before(c.expires) || old.Version != c.next.Version {
		return ErrStale
	}
	if !confirmed {
		return nil
	}
	i, err := s.installation(ctx, p)
	if err != nil {
		return err
	}
	v := c.next
	if v.All && !i.All {
		return ErrExpand
	}
	if !v.All {
		v.Selected, err = s.readable(ctx, p, v.Selected, old.All)
		if err != nil {
			return err
		}
	}
	_, current, err := s.principal(ctx, scope, true)
	if err != nil {
		return err
	}
	if current != a {
		return ErrDenied
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.changes[p] != c || !time.Now().Before(c.expires) || s.policies[p].Version != v.Version {
		return ErrStale
	}
	v.Version++
	if s.local != nil {
		if err := s.save(&record{p, v}); err != nil {
			return err
		}
	}
	s.policies[p] = v
	return nil
}

func (s *Service) readable(ctx context.Context, p Principal, ids []int64, skipDenied bool) ([]int64, error) {
	// An installation listing can validate the entire selection in one pass.
	if batch, ok := s.github.(interface {
		readableBatch(context.Context, Principal, []int64, bool) ([]int64, error)
	}); ok && len(ids) > 0 {
		return batch.readableBatch(ctx, p, ids, skipDenied)
	}
	var valid []int64
	for _, id := range ids {
		err := s.check(ctx, p, id, Read)
		if skipDenied && errors.Is(err, ErrDenied) {
			continue
		}
		if err != nil {
			return nil, err
		}
		valid = append(valid, id)
	}
	return valid, nil
}

// SelectedRepositories resolves a verified owner's current choices without
// creating a user session or exposing the unselected catalog to a task.
func (s *Service) SelectedRepositories(ctx context.Context, p Principal) ([]Repository, error) {
	if p.Source != Personal || p.User == "" {
		return nil, ErrDenied
	}
	gen, ok := s.grant(p)
	if !ok {
		return nil, ErrDenied
	}
	policy := s.snapshot(p)
	if !policy.All && len(policy.Selected) == 0 {
		return nil, nil
	}
	var selected []Repository
	cursor := ""
	for {
		page, next, err := s.github.Search(ctx, p, "", cursor)
		if err != nil {
			return nil, err
		}
		for _, repo := range page {
			if repo.Scope != p.Scope || repo.ID <= 0 {
				return nil, ErrDenied
			}
			if repo.ProjectURL != "" && (policy.All || slices.Contains(policy.Selected, repo.ID)) {
				selected = append(selected, repo)
			}
		}
		if next == "" {
			break
		}
		cursor = next
	}
	if !s.currentGrant(p, gen) || s.snapshot(p).Version != policy.Version {
		return nil, ErrStale
	}
	return selected, nil
}
