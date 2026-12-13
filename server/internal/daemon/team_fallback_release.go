package daemon

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/execenv"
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

// Called only after the original turn has drained and its owned process group
// is gone. A fresh daemon-owned scratch root may be left as history. Shared,
// reused and project directories require a separate writer handoff.
func (d *Daemon) releaseScratchExecution(task Task, result TaskResult, claim *execenv.EnvRootClaim, log *slog.Logger) *protocol.TaskExecutionRelease {
	if !task.ExecutionReleaseSupported || !task.StartClaimSupported || task.RuntimeID == "" ||
		task.IssueID == "" || task.ProjectID != "" || task.ChatSessionID != "" || task.AutopilotRunID != "" ||
		task.DocID != "" || task.SquadID != "" || task.PriorSessionID != "" || task.PriorWorkDir != "" ||
		len(task.ProjectResources)+len(task.Repos)+len(task.RemoteMCPConnections)+len(task.ConnectedApps)+len(task.PluginHookTools) != 0 ||
		task.Agent == nil || len(task.Agent.CustomArgs)+len(task.Agent.CustomEnv) != 0 ||
		!emptyReleaseConfig(task.Agent.McpConfig) || !emptyReleaseConfig(task.Agent.RuntimeConfig) ||
		result.Status != "blocked" || !result.NoToolCallsStarted || result.RetiredSessionID != "" || result.SessionRolloutMissing ||
		result.BranchName != "" || result.DurableWorkDir != "" || result.FailureReason != taskfailure.ReasonAgentProviderNetwork.String() ||
		!taskfailure.IsTraePromptStreamDisconnect(result.Comment) {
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
	meta, ok := gcMetaForTask(task)
	if !ok || execenv.WriteGCMeta(root, meta, log) != nil || !claim.ReleaseConfirmed() {
		return nil
	}
	return &protocol.TaskExecutionRelease{
		RuntimeID: task.RuntimeID, DispatchedAt: task.DispatchedAt, ScratchTaskID: task.ID,
		ProcessStopped: true, WriterReleased: true,
	}
}
