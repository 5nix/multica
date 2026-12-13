"use client";

import { useState, type ReactNode } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api, ApiError, type TeamFallback } from "@multica/core/api";
import { useFeatureEnabled } from "@multica/core/config";
import type { AgentRuntime, MemberWithUser } from "@multica/core/types";
import { workspaceKeys } from "@multica/core/workspace/queries";
import { Button } from "@multica/ui/components/ui/button";
import { Plus } from "@multica/ui/icons";
import { useT } from "../../../i18n";
import { PanelDisclosure } from "../../../layout/panel-nav";
import { isDesktopShell } from "../../../platform/local-directory";
import { FallbackEditor, newFallbackRow } from "./fallback-editor";

type Props = {
  wsId: string;
  agentId: string;
  currentUserId: string | null;
  canEdit: boolean;
  runtimes: AgentRuntime[];
  members: MemberWithUser[];
  settings?: boolean;
  children: ReactNode;
};

export function TeamExecutionFields(props: Props) {
  const enabled = useFeatureEnabled("team_fallback", false);
  const { wsId, agentId, currentUserId, canEdit } = props;
  if (!enabled || !canEdit || !wsId || !agentId || !currentUserId || isDesktopShell()) {
    return props.children;
  }
  return (
    <FallbackFields
      key={JSON.stringify([wsId, agentId, currentUserId])}
      {...props}
      currentUserId={currentUserId}
    />
  );
}

function FallbackFields({
  wsId, agentId, currentUserId, runtimes, members, settings, children,
}: Props & { currentUserId: string }) {
  const { t } = useT("agents");
  const { t: common } = useT("common");
  const client = useQueryClient();
  // Native PATCH and realtime agent invalidations also refresh this snapshot.
  const queryKey = [...workspaceKeys.agents(wsId), "fallback", agentId, currentUserId];
  const query = useQuery({
    queryKey,
    queryFn: () => api.getTeamFallback(wsId, agentId),
    retry: false,
  });
  // Pin the version at the first edit, including when a refetch completes mid-edit.
  const [draft, setDraft] = useState<TeamFallback | null>(null);
  const save = useMutation({
    mutationFn: (config: TeamFallback) => api.updateTeamFallback(wsId, agentId, config),
    retry: false,
    onSuccess: async (config) => {
      await client.cancelQueries({ queryKey });
      client.setQueryData<TeamFallback>(queryKey, (old) =>
        old && old.version > config.version ? old : config,
      );
      setDraft(null);
    },
    onError: async (error) => {
      if (error instanceof ApiError && error.status === 409) {
        await client.invalidateQueries({ queryKey });
      }
    },
    onSettled: () => {
      void client.invalidateQueries({ queryKey: workspaceKeys.agents(wsId), exact: true });
      void client.invalidateQueries({ queryKey: workspaceKeys.agent(wsId, agentId) });
    },
  });

  if (query.isPending) return <span role="status">{common(($) => $.loading)}</span>;
  if (query.isError) {
    return (
      <div role="alert">
        {t(($) => $.inspector.fallback_load_error)}
        <Button size="sm" variant="ghost" disabled={query.isFetching} onClick={() => void query.refetch()}>
          {t(($) => $.inspector.fallback_reload)}
        </Button>
      </div>
    );
  }
  const config = query.data;
  if (settings) return config.rows.length === 1 ? children : null;
  if (!draft && config.rows.length === 1) {
    return (
      <>
        {children}
        <Button
          size="sm"
          variant="ghost"
          disabled={query.isFetching}
          onClick={() => setDraft({
            version: config.version,
            rows: [...config.rows, newFallbackRow(config.rows, runtimes, currentUserId)],
          })}
        >
          <Plus />
          {t(($) => $.inspector.fallback_add)}
        </Button>
      </>
    );
  }

  const current = draft ?? config;
  const conflict = (draft && draft.version !== config.version) ||
    (save.error instanceof ApiError && save.error.status === 409);
  function discard() {
    setDraft(null);
    save.reset();
  }

  return (
    <div className="min-w-0 py-1">
      <FallbackEditor
        key={current.version}
        value={current.rows}
        runtimes={runtimes}
        members={members}
        currentUserId={currentUserId}
        canEdit={!save.isPending && !conflict}
        onChange={(rows) => setDraft({ version: current.version, rows })}
      />
      <PanelDisclosure open={!!draft}>
        {conflict ? (
          <div role="alert">
            {t(($) => $.inspector.fallback_conflict)}
            <Button size="sm" variant="ghost" disabled={save.isPending} onClick={discard}>
              {t(($) => $.inspector.fallback_reload)}
            </Button>
          </div>
        ) : (
          <>
            {save.isError && <div role="alert">{t(($) => $.inspector.fallback_save_error)}</div>}
            <div className="flex justify-end gap-1 pt-1">
              <Button size="sm" variant="ghost" disabled={save.isPending} onClick={discard}>
                {common(($) => $.cancel)}
              </Button>
              <Button
                size="sm"
                disabled={!draft || save.isPending || current.rows.some((row) => !row.runtime_id)}
                onClick={() => draft && save.mutate(draft)}
              >
                {common(($) => $.save)}
              </Button>
            </div>
          </>
        )}
      </PanelDisclosure>
    </div>
  );
}
