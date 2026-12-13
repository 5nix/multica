// Package teamfallback makes per-task routing decisions without scheduling work.
package teamfallback

import (
	"time"

	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

const maxRetries = 2

func retryDelay(retry int) time.Duration {
	return time.Second << (retry - 1)
}

func unavailableFor(code string, node Candidate) bool {
	switch taskfailure.Reason(code) {
	case taskfailure.ReasonAgentProviderQuotaLimit, "provider_quota_limit":
		// A stale or missing quota sample also clears Exhausted. Only
		// a confirmed recovery for this generation can reopen the row.
		return false
	case "login_expired":
		return node.LoginExpired
	default:
		return !node.Online
	}
}

type Row struct {
	RuntimeID     string `json:"runtime_id"`
	Model         string `json:"model"`
	ThinkingLevel string `json:"thinking_level"`
}

type Candidate struct {
	Row                      Row
	Authorized, Online, Busy bool
	// Only confirmed exhaustion counts. Unknown, stale and predicted usage leave this false.
	Exhausted    bool
	LoginExpired bool
}

// Select scans forward from the task's zero-based cursor. A fresh task starts
// at zero. Running out of rows does not imply that all access was revoked.
func Select(candidates []Candidate, start int) (index int, decision string) {
	if start < 0 {
		return -1, "deny"
	}
	decision = "deny"
	for i, c := range candidates {
		if !c.Authorized {
			continue
		}
		decision = "wait"
		if i < start || !c.Online || c.Exhausted || c.LoginExpired {
			continue
		}
		if c.Busy {
			return i, "queue"
		}
		return i, "dispatch"
	}
	return -1, decision
}

type Failure struct {
	Code                                               string
	Retries                                            int // Completed retries on this row, excluding the initial attempt.
	NoRetry, Stopped, WriterReleased, OutcomeUncertain bool
}

// AfterFailure requires confirmation that the previous process stopped and
// released its writer before allowing any successor.
func AfterFailure(f Failure) string {
	if f.NoRetry || f.Retries < 0 {
		return "stop"
	}
	decision := failureAction(f.Code, f.Retries)
	if decision == "stop" {
		return decision
	}
	if !f.Stopped || !f.WriterReleased || f.OutcomeUncertain {
		return "pause"
	}
	return decision
}

func failureAction(code string, retries int) string {
	decision := "advance"
	switch taskfailure.Reason(code) {
	case taskfailure.ReasonAgentProviderQuotaLimit, "provider_quota_limit",
		taskfailure.ReasonRuntimeOffline, "offline", "login_expired":
		// Login expiry needs independent confirmation. A generic provider
		// auth or access error can also mean permission was denied.
	case taskfailure.ReasonAgentProviderNetwork, taskfailure.ReasonAgentProviderServerError,
		taskfailure.ReasonAgentProviderCapacityOrRateLimit:
		if retries < maxRetries {
			decision = "retry"
		}
	default:
		return "stop"
	}
	return decision
}
