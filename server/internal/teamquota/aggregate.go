// Package teamquota summarizes observations for one authorized subscription.
package teamquota

import (
	"cmp"
	"slices"
	"time"
)

const MaxAge = 15 * time.Minute

type Sample struct {
	Group       string     `json:"group"`
	Kind        string     `json:"kind"`
	UsedPercent *float64   `json:"used_percent,omitempty"`
	Status      string     `json:"status,omitempty"`
	ObservedAt  time.Time  `json:"observed_at"`
	ResetsAt    *time.Time `json:"resets_at,omitempty"`
	Source      string     `json:"source"`
}

type Window struct {
	Group            string     `json:"group"`
	Kind             string     `json:"kind"`
	State            string     `json:"state"`
	RemainingPercent *float64   `json:"remaining_percent,omitempty"`
	ObservedAt       time.Time  `json:"observed_at"`
	ResetsAt         *time.Time `json:"resets_at,omitempty"`
	ExpiresAt        time.Time  `json:"expires_at"`
}

// ValidSample checks observation fields. The caller authorizes the source and
// maps Group to a public name. Stale observations can still describe a window.
func ValidSample(s Sample, now time.Time) bool {
	switch s.Kind {
	case "session", "weekly", "weekly_opus", "weekly_sonnet", "other":
	default:
		return false
	}
	switch s.Status {
	case "", "allowed", "warning", "rejected", "unknown", "not_started":
	default:
		return false
	}
	switch s.Source {
	case "", "native", "probe", "runtime", "event":
	default:
		return false
	}
	if s.ObservedAt.IsZero() || s.ObservedAt.After(now) {
		return false
	}
	return s.UsedPercent == nil || (*s.UsedPercent >= 0 && *s.UsedPercent <= 100)
}

// Aggregate takes existing observations first so equal timestamps cannot
// overwrite them. Failed reads never refresh the last actual observation.
func Aggregate(samples []Sample, now time.Time) []Window {
	type key struct{ group, kind string }
	latest := make(map[key]Sample)
	for _, s := range samples {
		if !ValidSample(s, now) {
			continue
		}
		k := key{s.Group, s.Kind}
		if prev, ok := latest[k]; ok && !newer(s, prev) {
			continue
		}
		latest[k] = s
	}
	windows := make([]Window, 0, len(latest))
	for _, s := range latest {
		windows = append(windows, s.window(now))
	}
	slices.SortFunc(windows, func(a, b Window) int {
		return cmp.Or(cmp.Compare(a.Group, b.Group), cmp.Compare(a.Kind, b.Kind))
	})
	return windows
}

func newer(s, prev Sample) bool {
	if s.unread() != prev.unread() {
		return !s.unread()
	}
	return s.ObservedAt.After(prev.ObservedAt)
}

func (s Sample) unread() bool {
	return s.Status == "unknown" || (s.UsedPercent == nil && s.Status != "rejected" && s.Status != "not_started")
}

func (s Sample) window(now time.Time) Window {
	w := Window{
		Group: s.Group, Kind: s.Kind, State: "unknown",
		ObservedAt: s.ObservedAt.UTC(), ExpiresAt: s.ObservedAt.UTC().Add(MaxAge),
	}
	if s.ResetsAt != nil {
		reset := s.ResetsAt.UTC()
		w.ResetsAt = &reset
		if reset.Before(w.ExpiresAt) {
			w.ExpiresAt = reset
		}
	}
	switch {
	case !now.Before(w.ExpiresAt), s.unread():
	case s.Status == "not_started":
		w.State = "not_started"
	case s.Status == "rejected":
		w.State = "exhausted"
	default:
		remaining := 100 - *s.UsedPercent
		w.RemainingPercent = &remaining
		w.State = "available"
		if remaining == 0 {
			w.State = "exhausted"
		}
	}
	return w
}
