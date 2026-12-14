package daemon

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/execenv"
	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/pkg/protocol"
	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

func emptyReleaseConfig(raw []byte) bool {
	switch strings.TrimSpace(string(raw)) {
	case "", "null", "{}":
		return true
	}
	return false
}

// Snapshot only after the owned process group has exited and before releasing
// the execution lock. Shared or reused roots cannot certify a single writer.
func (d *Daemon) releaseTaskExecution(ctx context.Context, task Task, result TaskResult, claim *execenv.EnvRootClaim, checkout string, log *slog.Logger) *protocol.TaskExecutionRelease {
	scratch := task.ProjectID == "" && len(task.ProjectResources)+len(task.Repos) == 0 && task.ProjectHandoff == nil && checkout == ""
	if !scratch && (checkout == "" || filepath.Dir(checkout) != result.WorkDir || !task.ProjectHandoff.Valid()) {
		return nil
	}
	if !task.ExecutionReleaseSupported || !task.StartClaimSupported || task.RuntimeID == "" ||
		task.IssueID == "" || task.ChatSessionID != "" || task.AutopilotRunID != "" ||
		task.DocID != "" || task.SquadID != "" || task.PriorSessionID != "" || task.PriorWorkDir != "" ||
		len(task.RemoteMCPConnections)+len(task.ConnectedApps)+len(task.PluginHookTools) != 0 ||
		task.Agent == nil || len(task.Agent.CustomArgs)+len(task.Agent.CustomEnv) != 0 ||
		!emptyReleaseConfig(task.Agent.McpConfig) || !emptyReleaseConfig(task.Agent.RuntimeConfig) ||
		result.Status != "blocked" || !result.NoToolCallsStarted || result.RetiredSessionID != "" || result.SessionRolloutMissing ||
		result.BranchName != "" || result.DurableWorkDir != "" || result.FailureReason != taskfailure.ReasonAgentProviderNetwork.String() ||
		!taskfailure.IsSingleTraePromptDisconnect(result.Comment) {
		return nil
	}
	if _, err := time.Parse(time.RFC3339Nano, task.DispatchedAt); err != nil {
		return nil
	}
	root := claim.RootDir()
	if root == "" || root != result.EnvRoot || result.WorkDir != filepath.Join(root, "workdir") {
		return nil
	}
	owner, err := execenv.ReadEnvRootOwner(root)
	if err != nil || owner.WorkspaceID != task.WorkspaceID || owner.TaskID != task.ID ||
		execenv.ValidateEnvRootOwnerPath(d.cfg.WorkspacesRoot, root, *owner) != nil {
		return nil
	}
	for _, path := range []string{filepath.Dir(root), root, result.WorkDir} {
		if info, err := os.Lstat(path); err != nil || !info.IsDir() {
			return nil
		}
	}
	var work *protocol.ProjectHandoff
	if !scratch {
		grant := task.ProjectHandoff.Checkout
		work, err = repocache.CaptureProjectWork(ctx, d.repoCache.Lookup(task.WorkspaceID, grant.URL), checkout, grant)
		if err != nil || ctx.Err() != nil {
			return nil
		}
	}
	meta, ok := gcMetaForTask(task)
	if !ok || execenv.WriteGCMeta(root, meta, log) != nil || !claim.ReleaseConfirmed() {
		return nil
	}
	return &protocol.TaskExecutionRelease{
		RuntimeID: task.RuntimeID, DispatchedAt: task.DispatchedAt, ScratchTaskID: task.ID,
		ProcessStopped: true, WriterReleased: true, ProjectHandoff: work,
	}
}
