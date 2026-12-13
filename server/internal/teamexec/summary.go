//go:build darwin || linux

package teamexec

import (
	"encoding/json"
	"strings"
)

// Untrusted model data only. Never interpret these fields as tool requests.
type taskSummary struct {
	Goal      string `json:"goal"`
	Actions   string `json:"actions"`
	Result    string `json:"result"`
	Remaining string `json:"remaining"`
}

type handoff struct {
	Generation uint64
	Summary    taskSummary
}

func (h handoff) valid(current uint64) bool {
	if h.Generation == 0 || h.Generation > current || current-h.Generation > 1 {
		return false
	}
	s := h.Summary
	for _, v := range []string{s.Goal, s.Actions, s.Result, s.Remaining} {
		if !validLabel(v) || strings.TrimSpace(v) == "" || strings.ContainsRune(v, 0) {
			return false
		}
	}
	return true
}

func (a *attempt) saveHandoff(q request) error {
	if q.Name != "" || len(q.Data) > maxToolLine {
		return denied
	}
	h := handoff{Generation: a.issued.Generation}
	s := &h.Summary
	if !decodeStringFields([]byte(q.Data), map[string]*string{
		"goal": &s.Goal, "actions": &s.Actions, "result": &s.Result, "remaining": &s.Remaining,
	}) || !h.valid(a.issued.Generation) {
		return denied
	}
	err := a.broker.update(a.issued.Binding, func(r *record) error {
		if r.claim() != a.issued || r.Status != "active" {
			return denied
		}
		r.Handoff = h
		return nil
	})
	if err != nil {
		return denied
	}
	return nil
}

func (r record) readHandoff(q request) (string, error) {
	if q.Name != "" || q.Data != "" || r.Handoff.Generation == 0 || r.Handoff.Generation != r.Generation-1 {
		return "", denied
	}
	data, err := json.Marshal(r.Handoff.Summary)
	return string(data), err
}
