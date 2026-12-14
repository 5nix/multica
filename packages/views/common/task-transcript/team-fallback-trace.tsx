"use client";

import { useEffect, useMemo, type ReactNode } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "@multica/core/api";
import { useFeatureEnabled } from "@multica/core/config";
import { useOptionalWS } from "@multica/core/realtime";
import { runtimeDisplayName } from "@multica/core/runtimes";
import type { AgentTask } from "@multica/core/types/agent";
import { useT } from "../../i18n";
import { isDesktopShell } from "../../platform/local-directory";

type Props = {
  wsId: string;
  userId: string | null;
  task: Pick<AgentTask, "id" | "status">;
  children: ReactNode;
};

// Mounted by the run details popover, never by the transcript list.
export function TeamFallbackTrace(props: Props) {
  const enabled = useFeatureEnabled("team_fallback", false);
  if (!enabled || !props.userId || !props.wsId || !props.task.id || isDesktopShell()) {
    return props.children;
  }
  return <Trace {...props} />;
}

function canChangeRuntime(status: string | undefined) {
  return status === "queued" || status === "deferred";
}

const lifecycleEvents = [
  "task:queued", "task:dispatch", "task:waiting_local_directory", "task:running",
  "task:completed", "task:failed", "task:cancelled",
] as const;

function Trace({ wsId, userId, task, children }: Props) {
  const { t } = useT("agents");
  const ws = useOptionalWS();
  const client = useQueryClient();
  const queryKey = useMemo(
    () => ["team-fallback-trace", wsId, userId, task.id, task.status] as const,
    [wsId, userId, task.id, task.status],
  );
  const query = useQuery({
    queryKey,
    queryFn: ({ signal }) => api.getTeamFallbackTrace(wsId, task.id, signal),
    retry: false,
    gcTime: 0,
    staleTime: 0,
    refetchInterval: ({ state }) =>
      state.status === "success" && canChangeRuntime(state.data?.attempts[0]?.status) ? 15_000 : false,
  });
  useEffect(() => {
    if (!ws) return;
    // The transcript can keep a snapshot of the task even after it finishes.
    const refresh = async () => {
      const filters = { queryKey, exact: true, type: "active" } as const;
      // A plain refetch can reuse the first request sent before the event.
      await client.cancelQueries(filters);
      await client.refetchQueries(filters);
    };
    const onTask = (payload: unknown) => {
      if (payload && typeof payload === "object" && "task_id" in payload && payload.task_id === task.id) {
        void refresh();
      }
    };
    const unsubscribe = lifecycleEvents.map((event) => ws.subscribe(event, onTask));
    unsubscribe.push(ws.onReconnect(refresh));
    return () => unsubscribe.forEach((off) => off());
  }, [client, queryKey, task.id, ws]);

  if (query.isPending || query.isError || !query.data) return null;
  if (!query.data.attempts.length) return children;
  const reasons = {
    quota: t(($) => $.task_failure.reasons.agent_error_provider_quota_limit),
    offline: t(($) => $.task_failure.reasons.runtime_offline),
    login_expired: t(($) => $.transcript.trace_login_expired),
    transient: t(($) => $.transcript.trace_transient),
  };
  const labels = {
    queued: t(($) => $.transcript.status_queued),
    deferred: t(($) => $.transcript.trace_deferred),
    dispatched: t(($) => $.transcript.status_dispatched),
    waiting_local_directory: t(($) => $.transcript.status_waiting),
    running: t(($) => $.transcript.status_running),
    completed: t(($) => $.transcript.status_completed),
    failed: t(($) => $.transcript.status_failed),
    cancelled: t(($) => $.transcript.status_cancelled),
    unknown: "",
  };
  return (
    <ol className="max-h-48 space-y-2 overflow-y-auto break-words">
      {query.data.attempts.map(({ attempt, status, waiting, waiting_for_upgrade, selection, reason }) => (
        <li key={attempt}>
          <div className="font-medium">
            {[t(($) => $.transcript.trace_attempt, { attempt }), labels[status]].filter(Boolean).join(" · ")}
          </div>
          <div className="text-muted-foreground">
            {waiting ? (
              canChangeRuntime(status) && t(($) => $.transcript.trace_waiting)
            ) : selection ? (
              <>
                <div>{t(($) => $.transcript.trace_row, { row: selection.row })} · {runtimeDisplayName(selection)}</div>
                <div>
                  {selection.model || t(($) => $.pickers.model_default)} · {selection.thinking_level
                    ? t(($) => $.pickers.thinking_tooltip, { value: selection.thinking_level })
                    : t(($) => $.pickers.thinking_default)}
                </div>
                {status === "queued" && waiting_for_upgrade && <div>{t(($) => $.transcript.trace_upgrade)}</div>}
                {status === "failed" && reason && <div>{reasons[reason]}</div>}
              </>
            ) : t(($) => $.transcript.trace_hidden)}
          </div>
        </li>
      ))}
    </ol>
  );
}
