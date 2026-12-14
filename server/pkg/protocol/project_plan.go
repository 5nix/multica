package protocol

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/multica-ai/multica/server/pkg/redact"
)

const DaemonCapabilityProjectPlanV1 = "project-plan-v1"

// ProjectPlan is the latest explicit work list for the entire task. It is
// advisory, never evidence of completed actions or authority to run a tool.
type ProjectPlan []ProjectPlanEntry

type ProjectPlanEntry struct {
	Content  string `json:"content"`
	Status   string `json:"status"`
	Priority string `json:"priority"`
}

func (plan ProjectPlan) Valid() bool {
	if len(plan) > 16 {
		return false
	}
	for _, entry := range plan {
		switch entry.Status {
		case "pending", "in_progress", "completed":
		default:
			return false
		}
		switch entry.Priority {
		case "low", "medium", "high":
		default:
			return false
		}
		s := entry.Content
		if len(s) > 512 || !utf8.ValidString(s) || strings.TrimSpace(s) == "" ||
			strings.IndexFunc(s, unicode.IsControl) >= 0 || redact.Text(s) != s {
			return false
		}
	}
	return true
}
