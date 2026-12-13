//go:build darwin || linux

package teamexec

import (
	"errors"
	"sync"
)

type templateSource struct{ workspace, agent string }
type personalInstance struct {
	source templateSource
	user   string
}

type reviewedTemplate struct {
	version      uint64
	instructions string
	candidate    node
	limit        int
}

// Only the trusted fixture supplies reviews, authenticated identities and
// current grants. No task input can select a repository or its audience.
type templateGrant struct {
	instance          personalInstance
	version           uint64
	contextOwner      string
	exclusive         bool
	candidateAllowed  bool
	repositoryAllowed bool
}

type templateRun struct {
	instance personalInstance
	version  uint64
	worker   *node
	attempt  *attempt
}

// One local authority per synthetic broker. Serialize policy changes with
// broker I/O, including the final read through an already issued handle.
type templateGate struct {
	mu      sync.Mutex
	b       *broker
	reviews map[templateSource]reviewedTemplate
	shares  map[personalInstance]bool
	grants  map[binding]templateGrant
	active  map[*templateRun]bool
}

func newTemplateGate(b *broker) *templateGate {
	return &templateGate{
		b:       b,
		reviews: make(map[templateSource]reviewedTemplate),
		shares:  make(map[personalInstance]bool),
		grants:  make(map[binding]templateGrant),
		active:  make(map[*templateRun]bool),
	}
}

// Import only the reviewed instruction text. The candidate and limit come
// from the reviewer, never from the author's runtime configuration.
func (g *templateGate) review(s templateSource, version uint64, fields map[string]string, candidate node, limit int) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if s.workspace == "" || s.agent == "" || version <= g.reviews[s].version ||
		len(fields) != 1 || fields["instructions"] == "" || limit <= 0 {
		return denied
	}
	g.reviews[s] = reviewedTemplate{version, fields["instructions"], candidate, limit}
	return g.retireInvalid()
}

func (g *templateGate) setShared(instance personalInstance, shared bool) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.shares[instance] = shared
	return g.retireInvalid()
}

func (g *templateGate) setGrant(id binding, p templateGrant) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if old, ok := g.grants[id]; ok && old.instance != p.instance {
		return denied
	}
	g.grants[id] = p
	return g.retireInvalid()
}

func (g *templateGate) allowed(id binding, user string, instance personalInstance, version uint64, worker *node) bool {
	p := g.grants[id]
	r, reviewed := g.reviews[instance.source]
	n, registered := g.b.registered[worker]
	return reviewed && registered && worker != nil && n == *worker && n == r.candidate &&
		user != "" && user == id.User && user == instance.user && instance.source.workspace == id.Workspace &&
		p.instance == instance && p.version == version && version == r.version &&
		p.contextOwner == user && p.exclusive && g.shares[instance] && p.candidateAllowed && p.repositoryAllowed
}

func (g *templateGate) retireInvalid() error {
	var result error
	for run := range g.active {
		id := run.attempt.issued.Binding
		if !g.allowed(id, id.User, run.instance, run.version, run.worker) {
			result = errors.Join(result, g.stopLocked(run))
		}
	}
	return result
}

func (g *templateGate) start(user, entry string, id binding, source templateSource, version uint64, worker *node, generation uint64) (*templateRun, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	instance := personalInstance{source, user}
	if entry != "personal" || !g.allowed(id, user, instance, version, worker) {
		return nil, denied
	}
	remaining := g.reviews[source].limit
	for run := range g.active {
		if run.instance.source == source {
			remaining--
		}
	}
	if remaining <= 0 {
		return nil, denied
	}
	a, err := g.b.start(id, worker, generation)
	if err != nil {
		return nil, err
	}
	run := &templateRun{instance, version, worker, a}
	g.active[run] = true
	return run, nil
}

func (g *templateGate) finish(run *templateRun) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.stopLocked(run)
}

func (g *templateGate) stopLocked(run *templateRun) error {
	if _, ok := g.active[run]; !ok {
		return denied
	}
	// A failed stop blocks reads but still occupies a source slot.
	g.active[run] = false
	if err := run.attempt.transition("ready"); err != nil {
		return err
	}
	delete(g.active, run)
	return nil
}

// The synthetic fixture stores output in a task file and logs in the
// attempt's provider scope. Never pass the underlying attempt to a client.
func (g *templateGate) read(user string, run *templateRun, q request) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.active[run] || !g.allowed(run.attempt.issued.Binding, user, run.instance, run.version, run.worker) || q.Data != "" {
		return "", denied
	}
	switch q.Op {
	case "output":
		q = request{Op: "read", Name: "output"}
	case "log", "read":
	default:
		return "", denied
	}
	return run.attempt.tool(q)
}
