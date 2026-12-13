"use client";

import { useId } from "react";
import { useMutation, useQuery } from "@tanstack/react-query";
import { api, ApiError, type TeamTemplateChange } from "@multica/core/api";
import { useFeatureEnabled } from "@multica/core/config";
import type { Agent, MemberWithUser } from "@multica/core/types";
import { Button } from "@multica/ui/components/ui/button";
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle, DialogTrigger,
} from "@multica/ui/components/ui/dialog";
import { useT } from "../../i18n";
import { isDesktopShell } from "../../platform/local-directory";

export function TeamTemplateReview({ agent, wsId, userId, members }: {
  agent: Agent;
  wsId: string;
  userId: string | null;
  members: MemberWithUser[];
}) {
  const enabled = useFeatureEnabled("team_templates", false);
  const { t } = useT("agents");
  if (!enabled || isDesktopShell() || !wsId || !userId || !agent.id ||
    agent.workspace_id !== wsId || agent.permission_mode !== "public_to") return null;
  const me = members.find((member) => member.workspace_id === wsId && member.user_id === userId);
  if (me?.role !== "owner" && me?.role !== "admin") return null;

  return (
    <Dialog key={JSON.stringify([wsId, userId, agent.id])}>
      <DialogTrigger render={<Button size="sm" variant="ghost" className="w-full justify-start px-2" />}>
        {t(($) => $.web.template.review)}
      </DialogTrigger>
      <DialogContent className="sm:max-w-xl">
        <DialogHeader>
          <DialogTitle className="break-all">{t(($) => $.web.template.review)} · {agent.name}</DialogTitle>
          <DialogDescription>{t(($) => $.web.template.privacy)}</DialogDescription>
        </DialogHeader>
        <TemplateSnapshot wsId={wsId} userId={userId} agentId={agent.id} />
      </DialogContent>
    </Dialog>
  );
}

function TemplateSnapshot({ wsId, userId, agentId }: {
  wsId: string; userId: string; agentId: string;
}) {
  const { t } = useT("agents");
  const { t: common } = useT("common");
  // A second reviewer window must never replace the snapshot under a pending decision.
  const reviewId = useId();
  const query = useQuery({
    queryKey: ["team-template", wsId, userId, agentId, reviewId],
    queryFn: ({ signal }) => api.getTeamTemplate(wsId, agentId, signal),
    gcTime: 0,
    // Keep long instructions readable. The server checks version and fingerprint on approval.
    staleTime: Infinity,
    retry: false,
    networkMode: "always",
    refetchOnMount: "always",
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
  });
  const change = useMutation({
    mutationFn: (input: TeamTemplateChange) => api.setTeamTemplate(wsId, agentId, input),
    retry: false,
    gcTime: 0,
    networkMode: "always",
  });

  if (query.isFetching || !query.isFetchedAfterMount) {
    return <p role="status" className="animate-skeleton">{common(($) => $.loading)}</p>;
  }
  if (change.isSuccess || change.isError || !query.isSuccess || query.isStale) {
    const conflict = change.error instanceof ApiError && change.error.status === 409;
    const message = change.isSuccess
      ? change.variables.approved ? t(($) => $.web.template.approved) : t(($) => $.web.template.withdrawn)
      : conflict || (query.isSuccess && query.isStale)
        ? t(($) => $.web.template.conflict) : t(($) => $.web.template.failed);
    return (
      <div className="flex items-center justify-between gap-2">
        <p role={change.isSuccess ? "status" : "alert"}>{message}</p>
        <Button size="sm" variant="outline" disabled={change.isPending} onClick={() => {
          change.reset();
          void query.refetch();
        }}>{t(($) => $.inspector.fallback_reload)}</Button>
      </div>
    );
  }

  const data = query.data;
  const decision = { expected_user_id: userId, version: data.version };
  return (
    <>
      {data.eligible ? (
        <div className="min-w-0 space-y-3">
          <p role="status" className="font-medium">
            {data.approved ? t(($) => $.web.template.approved) : t(($) => $.web.template.pending)}
          </p>
          <h3 className="text-caption text-muted-foreground">{t(($) => $.tabs.instructions)}</h3>
          <pre className="whitespace-pre-wrap break-words rounded-md border p-3 text-body">
            {data.instructions}
          </pre>
          <table className="w-full table-fixed text-left text-caption">
            <thead>
              <tr>
                <th>{t(($) => $.inspector.prop_runtime)}</th>
                <th>{t(($) => $.inspector.prop_model)}</th>
                <th>{t(($) => $.inspector.prop_thinking)}</th>
              </tr>
            </thead>
            <tbody>
              {data.rows.map((row, index) => (
                <tr key={index} className="border-t break-all align-top">
                  <td className="py-2 pr-2">
                    <div>{row.runtime_name}</div>
                    <div className="font-mono text-muted-foreground">{row.runtime_id}</div>
                  </td>
                  <td className="py-2 pr-2">{row.model || t(($) => $.pickers.model_default)}</td>
                  <td className="py-2">{row.thinking_level || t(($) => $.pickers.thinking_default)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : <p role="status">{t(($) => $.web.template.unavailable)}</p>}
      <DialogFooter>
        {data.version > 0 && (
          <Button variant="outline" disabled={change.isPending}
            onClick={() => change.mutate({ ...decision, approved: false })}>
            {t(($) => $.web.template.withdraw)}
          </Button>
        )}
        {data.eligible && !data.approved && (
          <Button disabled={change.isPending}
            onClick={() => change.mutate({ ...decision, approved: true, fingerprint: data.fingerprint })}>
            {t(($) => $.web.template.approve)}
          </Button>
        )}
      </DialogFooter>
    </>
  );
}
