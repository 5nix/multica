"use client";

import { useIsMutating, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Loader2, Play, RotateCcw } from "@multica/ui/icons";
import { toast } from "sonner";
import { api, ApiError, dispatchReasonCode } from "@multica/core/api";
import { useFeatureEnabled } from "@multica/core/config";
import { issueDetailOptions } from "@multica/core/issues/queries";
import { useWorkspaceSlug } from "@multica/core/paths";
import type { AgentTask } from "@multica/core/types";
import { workspaceBySlugOptions } from "@multica/core/workspace/queries";
import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from "@multica/ui/components/ui/tooltip";
import { useT } from "../../i18n";
import { isDesktopShell } from "../../platform/local-directory";

/** Retry only makes sense for terminal-but-not-success runs that weren't switched away. */
export function canRetryRun(task: AgentTask): boolean {
  return (task.status === "failed" || task.status === "cancelled") && !task.reassigned_to_task_id;
}

type Retry = { mode: "retry" } | { mode: "fresh"; workspaceId: string };

const buttonClass = "flex items-center justify-center rounded-xs p-1 text-muted-foreground transition-colors hover:bg-accent/50 hover:text-foreground disabled:cursor-not-allowed disabled:opacity-50";

export function RetryRunButton({ task, issueId }: { task: AgentTask; issueId: string }) {
  const { t } = useT("issues");
  const enabled = useFeatureEnabled("team_fallback", false);
  const client = useQueryClient();
  const mutationKey = ["rerun", issueId, task.id];
  const busy = useIsMutating({ mutationKey }) > 0;
  const retry = useMutation({
    mutationKey,
    retry: false,
    networkMode: "always",
    mutationFn: (action: Retry) => action.mode === "fresh"
      ? api.rerunTaskFresh(action.workspaceId, task.id)
      : api.rerunIssue(issueId, task.id),
    onError: (error, action) => {
      const reason = dispatchReasonCode(error);
      if (reason === "invocation_not_allowed") {
        toast.error(t(($) => $.execution_log.retry_blocked));
      } else if (action.mode === "fresh" && reason === "project_access_blocked") {
        toast.error(t(($) => $.web.fresh_rerun_blocked));
      } else if (action.mode === "fresh") {
        toast.error(error instanceof ApiError && error.status >= 400 && error.status < 500
          ? t(($) => $.execution_log.retry_failed)
          : t(($) => $.web.fresh_rerun_unknown));
      } else {
        toast.error(error instanceof Error ? error.message : t(($) => $.execution_log.retry_failed));
      }
    },
  });

  function submit(action: Retry) {
    // The log and dialog can both display this run before React repaints.
    if (!client.isMutating({ mutationKey })) retry.mutate(action);
  }

  const pending = retry.isPending ? retry.variables.mode : null;
  return (
    <>
      <RetryAction action={{ mode: "retry" }} busy={busy} pending={pending === "retry"} submit={submit} />
      {enabled && !isDesktopShell() && task.issue_id && task.issue_id === issueId && (
        <FreshRerunButton issueId={issueId} busy={busy} pending={pending === "fresh"} submit={submit} />
      )}
    </>
  );
}

type RetryActionProps = {
  busy: boolean;
  pending: boolean;
  submit: (action: Retry) => void;
};

function FreshRerunButton({ issueId, ...props }: RetryActionProps & { issueId: string }) {
  const slug = useWorkspaceSlug();
  const { data: workspace } = useQuery({ ...workspaceBySlugOptions(slug ?? ""), enabled: false });
  // A subtree row may belong to a different project. Only use its own cached detail.
  const { data: issue } = useQuery({
    ...issueDetailOptions(workspace?.id ?? "", issueId),
    enabled: false,
  });
  if (!workspace || issue?.id !== issueId || issue.workspace_id !== workspace.id || !issue.project_id?.trim()) {
    return null;
  }

  return <RetryAction {...props} action={{ mode: "fresh", workspaceId: workspace.id }} />;
}

function RetryAction({ action, busy, pending, submit }: RetryActionProps & { action: Retry }) {
  const { t } = useT("issues");
  const fresh = action.mode === "fresh";
  const Icon = fresh ? Play : RotateCcw;
  return (
    <Tooltip>
      <TooltipTrigger
        render={
          <button
            type="button"
            data-fresh-rerun={fresh ? "" : undefined}
            onClick={(event) => {
              if (event.detail <= 1) submit(action);
            }}
            disabled={busy}
            aria-label={fresh ? t(($) => $.web.fresh_rerun) : t(($) => $.execution_log.retry_task_aria)}
          />
        }
        className={buttonClass}
      >
        {pending ? (
          <Loader2 className="h-3.5 w-3.5 animate-spin motion-reduce:animate-none" />
        ) : (
          <Icon className="h-3.5 w-3.5" />
        )}
      </TooltipTrigger>
      <TooltipContent>
        {fresh ? t(($) => $.web.fresh_rerun_tooltip) : t(($) => $.execution_log.retry_task_tooltip)}
      </TooltipContent>
    </Tooltip>
  );
}
