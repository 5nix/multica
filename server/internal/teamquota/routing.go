package teamquota

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

// Exhausted reports only confirmed exhaustion. The caller scopes the native
// snapshot to the current runtime and workspace independently of probe access.
func (r *Registry) Exhausted(workspace, runtime pgtype.UUID, provider, model string, nativeJSON []byte, received, now time.Time) bool {
	for _, w := range r.routingWindows(workspace, runtime, provider, model, nativeJSON, received, now) {
		if w.State == "exhausted" {
			return true
		}
	}
	return false
}

// QuotaHold records an observed limit, not a duration or predicted reset.
type QuotaHold struct {
	Kind       string    `json:"kind"`
	Group      string    `json:"group,omitempty"`
	ObservedAt time.Time `json:"observed_at"`
}

// PendingQuota releases each hold only on a strictly newer positive reading
// for that same window. A new request has no holds, so unknown remains usable.
func (r *Registry) PendingQuota(workspace, runtime pgtype.UUID, provider, model string, nativeJSON []byte, received, now time.Time, prior []QuotaHold) []QuotaHold {
	holds := slices.Clone(prior)
	for _, w := range r.routingWindows(workspace, runtime, provider, model, nativeJSON, received, now) {
		i := slices.IndexFunc(holds, func(h QuotaHold) bool { return h.Kind == w.Kind && h.Group == w.Group })
		if i >= 0 && !w.ObservedAt.After(holds[i].ObservedAt) {
			continue
		}
		switch w.State {
		case "exhausted":
			if i < 0 {
				holds = append(holds, QuotaHold{Kind: w.Kind, Group: w.Group, ObservedAt: w.ObservedAt})
			} else {
				holds[i].ObservedAt = w.ObservedAt
			}
		case "available", "not_started":
			if i >= 0 {
				holds = slices.Delete(holds, i, i+1)
			}
		}
	}
	return holds
}

func (r *Registry) routingWindows(workspace, runtime pgtype.UUID, provider, model string, nativeJSON []byte, received, now time.Time) []Window {
	// Native snapshots carry no generation. A conflicting registration
	// leaves neither a trustworthy start time nor a known subscription.
	if r != nil {
		if ws, conflict := r.conflicts[runtime]; conflict && ws == workspace {
			return nil
		}
	}
	var samples []Sample
	var since time.Time
	var group string
	model = strings.TrimSpace(model)
	if b, ok := r.routingBinding(workspace, runtime, provider); ok {
		since = b.Since
		if b.ShareSummary {
			samples = b.Samples
			// Only an unambiguous public label can identify a group.
			if provider == "agy" {
				for _, name := range b.Groups {
					if strings.EqualFold(name, model) {
						if group != "" && group != name {
							group = ""
							break
						}
						group = name
					}
				}
			}
		}
	}
	if len(nativeJSON) != 0 && !received.Before(since) {
		samples = appendRoutingNative(samples, nativeJSON, since, received, now)
	}
	return slices.DeleteFunc(Aggregate(samples, now), func(w Window) bool {
		return !appliesToModel(w, provider, model, group)
	})
}

var claudeFamily = regexp.MustCompile(`^(?:claude-)?(?:[0-9]+[.-])*(opus|sonnet)(?:[.-][0-9]+)*(?:\[1m\])?$`)

func appliesToModel(w Window, provider, model, group string) bool {
	if w.Group != "" && w.Group != group {
		return false
	}
	switch w.Kind {
	case "weekly_opus", "weekly_sonnet":
		family := claudeFamily.FindStringSubmatch(strings.ToLower(model))
		return provider == "claude" && family != nil && w.Kind == "weekly_"+family[1]
	default:
		return true
	}
}

// Mirror the native summary's read-time clock and overage caps. The stored
// protocol has no group field and only a single window can inherit rejection.
func appendRoutingNative(samples []Sample, raw []byte, since, received, now time.Time) []Sample {
	var snap struct {
		Source     string    `json:"source"`
		ObservedAt time.Time `json:"observed_at"`
		Status     string    `json:"status"`
		Windows    []Sample  `json:"windows"`
	}
	if json.Unmarshal(raw, &snap) != nil || snap.ObservedAt.Before(since) || (snap.Source != "" && snap.Source != "native") {
		return samples
	}
	switch snap.Status {
	case "", "allowed", "warning", "rejected":
	default:
		return samples
	}
	if received.After(now) {
		received = now
	}
	if snap.ObservedAt.After(received) {
		snap.ObservedAt = received
	}
	for _, s := range snap.Windows {
		if s.Group != "" || (s.Source != "" && s.Source != "native") {
			continue
		}
		if s.UsedPercent != nil && *s.UsedPercent > 100 {
			if *s.UsedPercent > 1000 {
				continue
			}
			limit := 100.0
			s.UsedPercent = &limit
		}
		if len(snap.Windows) == 1 && snap.Status == "rejected" && s.Status == "" {
			s.Status = "rejected"
		}
		s.Source = "native"
		s.ObservedAt = snap.ObservedAt
		samples = append(samples, s)
	}
	return samples
}
