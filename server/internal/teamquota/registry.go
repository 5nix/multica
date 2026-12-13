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

// Registry holds a bounded, process-local cache. Replacing the configuration
// drops previous samples. Since fences native reports from earlier accounts.
type Registry struct {
	mu       sync.RWMutex
	bindings []Binding
	hosts    map[[32]byte]bool
	index    map[bindingKey]int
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
	r := &Registry{hosts: make(map[[32]byte]bool), index: make(map[bindingKey]int)}
	seen := make(map[pgtype.UUID]bool)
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
			if _, dup := r.index[key]; dup || !b.WorkspaceID.Valid || !b.RuntimeID.Valid || seen[b.RuntimeID] || b.Generation <= 0 || b.Since.IsZero() || !label.MatchString(b.Worker) || !label.MatchString(b.Alias) || !label.MatchString(b.Provider) || len(b.Groups) > 32 {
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
			seen[b.RuntimeID] = true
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

// Validate the complete batch before updating any window. The authenticated
// collector can address only its registered workers and public group names.
func (r *Registry) Apply(host [32]byte, reports []Report, now time.Time) bool {
	if len(reports) == 0 || len(reports) > 512 {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, report := range reports {
		i, ok := r.index[bindingKey{host, report.Worker}]
		if !ok {
			return false
		}
		b := r.bindings[i]
		if report.Generation != b.Generation || report.ObservedAt.Before(b.Since) || !ValidSample(report.Sample, now) || (report.Source != "" && report.Source != "probe") || (report.Group != "" && !slices.Contains(b.Groups, report.Group)) {
			return false
		}
	}
	for _, report := range reports {
		b := &r.bindings[r.index[bindingKey{host, report.Worker}]]
		s := report.Sample
		s.Source = "probe"
		i := slices.IndexFunc(b.Samples, func(old Sample) bool { return old.Group == s.Group && old.Kind == s.Kind })
		if i < 0 {
			b.Samples = append(b.Samples, s)
		} else if newer(s, b.Samples[i]) {
			b.Samples[i] = s
		}
	}
	return true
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
			b.Samples = slices.Clone(b.Samples)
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
	return b, b.Generation == generation && b.LoginOwnerID.Valid
}

// LoginMonitor is absent for ordinary runtimes and quota-only collectors.
func (r *Registry) LoginMonitor(ws, id pgtype.UUID, provider string) (Binding, bool) {
	if r == nil {
		return Binding{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, b := range r.bindings {
		if b.WorkspaceID == ws && b.RuntimeID == id && b.Provider == provider && b.LoginOwnerID.Valid {
			b.Samples = nil
			return b, true
		}
	}
	return Binding{}, false
}
