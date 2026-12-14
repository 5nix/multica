package teamquota

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

type Binding struct {
	// Read-only snapshot identity for rechecking subsequent summary and usage queries.
	SnapshotOwner pgtype.UUID `json:"-"`
	Fingerprint   [32]byte    `json:"-"`
	// Explicitly authorize the collector to report subscription login state.
	LoginOwnerID pgtype.UUID `json:"login_owner_id"`
	WorkspaceID  pgtype.UUID `json:"workspace_id"`
	RuntimeID    pgtype.UUID `json:"runtime_id"`
	Alias        string      `json:"alias"`
	Provider     string      `json:"provider"`
	Worker       string      `json:"worker"`
	Generation   int64       `json:"generation"`
	Since        time.Time   `json:"since"`
	Groups       []string    `json:"groups"`
	ShareSummary bool        `json:"share_summary"`
	Samples      []Sample    `json:"-"`
}

type Report struct {
	Worker     string `json:"worker"`
	Generation int64  `json:"generation"`
	Sample
}

type bindingKey struct {
	host   [32]byte
	worker string
}

// Registry indexes trusted bindings or an immutable workspace read view.
// Since fences native reports from earlier accounts.
type Registry struct {
	mu           sync.RWMutex
	bindings     []Binding
	hosts        map[[32]byte]bool
	index        map[bindingKey]int
	runtimeIndex map[pgtype.UUID]int
	conflicts    map[pgtype.UUID]pgtype.UUID
}

var label = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N} ._+-]{0,47}$`)
var errConfig = errors.New("invalid quota bindings")

func NewRegistry(raw []byte) (*Registry, error) {
	var hosts []struct {
		TokenHash string    `json:"token_sha256"`
		Bindings  []Binding `json:"bindings"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&hosts) != nil || dec.Decode(new(any)) != io.EOF || len(hosts) == 0 {
		return nil, errConfig
	}
	r := &Registry{hosts: make(map[[32]byte]bool), index: make(map[bindingKey]int), runtimeIndex: make(map[pgtype.UUID]int)}
	for _, host := range hosts {
		hash, err := hex.DecodeString(host.TokenHash)
		if err != nil || len(hash) != 32 || len(host.Bindings) == 0 {
			return nil, errConfig
		}
		digest := [32]byte(hash)
		if r.hosts[digest] {
			return nil, errConfig
		}
		r.hosts[digest] = true
		for _, b := range host.Bindings {
			if b.LoginOwnerID.Valid && (!b.ShareSummary || b.LoginOwnerID.Bytes == [16]byte{}) {
				return nil, errConfig
			}
			key := bindingKey{digest, b.Worker}
			_, duplicateRuntime := r.runtimeIndex[b.RuntimeID]
			if _, dup := r.index[key]; dup || !b.WorkspaceID.Valid || !b.RuntimeID.Valid || duplicateRuntime || b.Generation <= 0 || b.Since.IsZero() || !label.MatchString(b.Worker) || !label.MatchString(b.Alias) || !label.MatchString(b.Provider) || len(b.Groups) > 32 {
				return nil, errConfig
			}
			for _, g := range b.Groups {
				if !label.MatchString(g) {
					return nil, errConfig
				}
			}
			for _, existing := range r.bindings {
				if existing.WorkspaceID == b.WorkspaceID && existing.Alias == b.Alias {
					return nil, errConfig
				}
			}
			// A changed collector or subscription configuration must not inherit
			// samples, even when a generation was accidentally reused.
			canonical, err := json.Marshal(b)
			if err != nil {
				return nil, errConfig
			}
			b.Fingerprint = sha256.Sum256(append(digest[:], canonical...))
			r.runtimeIndex[b.RuntimeID] = len(r.bindings)
			r.index[key] = len(r.bindings)
			r.bindings = append(r.bindings, b)
		}
	}
	return r, nil
}

func (r *Registry) Authenticate(header string) ([32]byte, bool) {
	token, ok := strings.CutPrefix(header, "Bearer ")
	digest := sha256.Sum256([]byte(token))
	return digest, ok && len(token) >= 32 && r.hosts[digest]
}

// NewView takes ownership of a workspace snapshot. It cannot authenticate
// collectors or accept reports. For conflicts, retain only the runtime and
// workspace IDs so routing can distinguish them from unregistered runtimes.
func NewView(bindings []Binding, conflicts ...Binding) *Registry {
	r := &Registry{bindings: bindings, runtimeIndex: make(map[pgtype.UUID]int, len(bindings))}
	if len(conflicts) != 0 {
		r.conflicts = make(map[pgtype.UUID]pgtype.UUID, len(conflicts))
		for _, b := range conflicts {
			r.conflicts[b.RuntimeID] = b.WorkspaceID
		}
	}
	for i, b := range bindings {
		r.runtimeIndex[b.RuntimeID] = i
	}
	return r
}

func (b *Binding) merge(s Sample) {
	i := slices.IndexFunc(b.Samples, func(old Sample) bool { return old.Group == s.Group && old.Kind == s.Kind })
	if i < 0 {
		b.Samples = append(b.Samples, s)
	} else if newer(s, b.Samples[i]) {
		b.Samples[i] = s
	}
}

// MergePrior preserves first receipt on ties across concurrent writers.
// Validate persisted windows against the current public group list too.
func (b *Binding) MergePrior(raw []byte) error {
	var prior []Sample
	if json.Unmarshal(raw, &prior) != nil || len(prior) > 5*(len(b.Groups)+1) {
		return errConfig
	}
	incoming := b.Samples
	b.Samples = nil
	for _, s := range prior {
		if s.Source != "probe" || s.ObservedAt.Before(b.Since) || !ValidSample(s, s.ObservedAt) || s.Group != "" && !slices.Contains(b.Groups, s.Group) {
			return errConfig
		}
		b.merge(s)
	}
	for _, s := range incoming {
		b.merge(s)
	}
	return nil
}

// Prepare validates all workers before a transaction touches any runtime.
// Do not publish a sample to process-local readers before commit.
func (r *Registry) Prepare(host [32]byte, reports []Report, now time.Time) ([]Binding, bool) {
	if len(reports) == 0 || len(reports) > 512 {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	indices := map[int]int{}
	var batch []Binding
	for _, report := range reports {
		i, ok := r.index[bindingKey{host, report.Worker}]
		if !ok {
			return nil, false
		}
		b := r.bindings[i]
		if report.Generation != b.Generation || report.ObservedAt.Before(b.Since) || !ValidSample(report.Sample, now) || (report.Source != "" && report.Source != "probe") || (report.Group != "" && !slices.Contains(b.Groups, report.Group)) {
			return nil, false
		}
		j, found := indices[i]
		if !found {
			j = len(batch)
			indices[i] = j
			b.Samples = nil
			b.Groups = slices.Clone(b.Groups)
			batch = append(batch, b)
		}
		s := cloneSample(report.Sample)
		s.Source = "probe"
		batch[j].merge(s)
	}
	return batch, true
}

// Apply is the in-memory equivalent for standalone consumers.
func (r *Registry) Apply(host [32]byte, reports []Report, now time.Time) bool {
	batch, ok := r.Prepare(host, reports, now)
	if !ok {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, b := range batch {
		dest := &r.bindings[r.runtimeIndex[b.RuntimeID]]
		for _, s := range b.Samples {
			dest.merge(s)
		}
	}
	return true
}

// Samples stored in the registry are immutable. Copy pointer fields on
// ingress and whenever a sample leaves this package.
func cloneSample(s Sample) Sample {
	if s.UsedPercent != nil {
		percent := *s.UsedPercent
		s.UsedPercent = &percent
	}
	if s.ResetsAt != nil {
		reset := *s.ResetsAt
		s.ResetsAt = &reset
	}
	return s
}

func (r *Registry) Snapshot(workspace pgtype.UUID) []Binding {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []Binding
	for _, b := range r.bindings {
		if b.WorkspaceID == workspace {
			b.Groups = slices.Clone(b.Groups)
			b.Samples = slices.Clone(b.Samples)
			for i, sample := range b.Samples {
				b.Samples[i] = cloneSample(sample)
			}
			out = append(out, b)
		}
	}
	return out
}

// LoginBinding never confers authority through a reported runtime ID.
func (r *Registry) LoginBinding(host [32]byte, worker string, generation int64) (Binding, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	i, ok := r.index[bindingKey{host, worker}]
	if !ok {
		return Binding{}, false
	}
	b := r.bindings[i]
	b.Samples = nil
	b.Groups = slices.Clone(b.Groups)
	return b, b.Generation == generation && b.LoginOwnerID.Valid
}

// LoginMonitor is absent for ordinary runtimes and quota-only collectors.
func (r *Registry) LoginMonitor(ws, id pgtype.UUID, provider string) (Binding, bool) {
	if r == nil {
		return Binding{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	b, ok := r.lookupLocked(ws, id, provider)
	if !ok || !b.LoginOwnerID.Valid {
		return Binding{}, false
	}
	b.Samples = nil
	b.Groups = slices.Clone(b.Groups)
	return b, true
}

func (r *Registry) lookupLocked(ws, id pgtype.UUID, provider string) (Binding, bool) {
	i, ok := r.runtimeIndex[id]
	if !ok {
		return Binding{}, false
	}
	b := r.bindings[i]
	if b.WorkspaceID != ws || b.Provider != provider {
		return Binding{}, false
	}
	return b, true
}

func (r *Registry) routingBinding(ws, id pgtype.UUID, provider string) (Binding, bool) {
	if r == nil {
		return Binding{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	b, ok := r.lookupLocked(ws, id, provider)
	// Apply replaces sample entries under the lock. Routing reads the
	// immutable fields and may append native observations to its own slice.
	if b.ShareSummary {
		b.Samples = slices.Clone(b.Samples)
	} else {
		b.Samples = nil
	}
	return b, ok
}
