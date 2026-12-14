"use client";

import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api, ApiError, type ManagedTask } from "@multica/core/api";
import { Button } from "@multica/ui/components/ui/button";
import { Checkbox } from "@multica/ui/components/ui/checkbox";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@multica/ui/components/ui/dialog";
import { useT } from "../i18n";

type Resource =
  | { kind: "file"; id: string; name: string }
  | { kind: "repository"; installationId: number; id: number; name: string };

type Props = { resource: Resource; wsId: string; userId: string; onClosed: () => void };

export function ManagedTaskDialog({ resource, wsId, userId, onClosed }: Props) {
  const { t: settings } = useT("settings");
  const { t } = useT("layout");
  const { t: common } = useT("common");
  const [open, setOpen] = useState(true);
  const client = useQueryClient();
  const queryKey = resource.kind === "file"
    ? ["team-file-tasks", wsId, userId, resource.id]
    : ["team-repository-tasks", wsId, userId, resource.installationId, resource.id];
  const tasks = useQuery({
    queryKey,
    queryFn: ({ signal }) => resource.kind === "file"
      ? api.listTeamFileTasks(wsId, resource.id, signal)
      : api.listTeamRepositoryTasks(wsId, resource.installationId, resource.id, signal),
    gcTime: 0,
    staleTime: 60_000,
    retry: false,
    networkMode: "always",
    refetchOnMount: "always",
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
  });
  const change = useMutation({
    mutationFn: (task: ManagedTask) => {
      const input = { expected_user_id: userId, version: task.version, selected: !task.selected };
      return resource.kind === "file"
        ? api.setTeamFileTask(wsId, resource.id, task.id, input)
        : api.setTeamRepositoryTask(wsId, resource.installationId, resource.id, task.id, input);
    },
    retry: false,
    networkMode: "always",
    gcTime: 0,
    onSuccess: () => client.refetchQueries({ queryKey, exact: true, type: "active" }),
  });
  const conflict = change.error instanceof ApiError && change.error.status === 409;
  const loading = tasks.isFetching || !tasks.isFetchedAfterMount;
  return (
    <Dialog open={open} onOpenChange={(next) => { if (!change.isPending) setOpen(next); }}
      onOpenChangeComplete={(next) => { if (!next) onClosed(); }}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle className="break-all">
            {resource.kind === "file" ? t(($) => $.web.files.use_in_task) : settings(($) => $.team_repos.managed_only)} {resource.name}
          </DialogTitle>
          <DialogDescription>{resource.kind === "file"
            ? t(($) => $.web.files.task_access)
            : settings(($) => $.team_repos.task_access)}</DialogDescription>
        </DialogHeader>
        {loading ? <p role="status" className="animate-skeleton">{common(($) => $.loading)}</p>
          : change.isError || !tasks.isSuccess || tasks.isStale ? (
            <div role="alert" className="flex items-center justify-between gap-2">
              {conflict || (tasks.isSuccess && tasks.isStale)
                ? t(($) => $.web.files.tasks_changed) : t(($) => $.web.files.tasks_failed)}
              <Button size="sm" variant="outline" onClick={() => {
                change.reset();
                void tasks.refetch();
              }}>{t(($) => $.web.files.retry)}</Button>
            </div>
          ) : tasks.data.length === 0 ? (
            <p role="status" className="text-muted-foreground">{t(($) => $.web.files.no_tasks)}</p>
          ) : (
            <ul className="divide-y" aria-busy={change.isPending}>
              {tasks.data.map((task) => (
                <li key={task.id}>
                  <label className="flex items-center gap-3 py-2">
                    <Checkbox checked={task.selected} disabled={!open || change.isPending}
                      onCheckedChange={() => change.mutate(task)} />
                    <span className="min-w-0 flex-1 truncate">{task.agent_name}</span>
                    <span className="font-mono text-caption text-muted-foreground" title={task.id}>{task.id.slice(0, 8)}</span>
                  </label>
                </li>
              ))}
            </ul>
          )}
      </DialogContent>
    </Dialog>
  );
}
