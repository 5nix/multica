"use client";

import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api, ApiError, type TeamFile, type TeamFileTask } from "@multica/core/api";
import { Button } from "@multica/ui/components/ui/button";
import { Checkbox } from "@multica/ui/components/ui/checkbox";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@multica/ui/components/ui/dialog";
import { useT } from "../i18n";

type Props = { file: TeamFile; wsId: string; userId: string; onClosed: () => void };

export function FileTaskDialog({ file, wsId, userId, onClosed }: Props) {
  const { t } = useT("layout");
  const { t: common } = useT("common");
  const [open, setOpen] = useState(true);
  const client = useQueryClient();
  const queryKey = ["team-file-tasks", wsId, userId, file.id] as const;
  const tasks = useQuery({
    queryKey,
    queryFn: ({ signal }) => api.listTeamFileTasks(wsId, file.id, signal),
    gcTime: 0,
    staleTime: 60_000,
    retry: false,
    networkMode: "always",
    refetchOnMount: "always",
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
  });
  const change = useMutation({
    mutationFn: (task: TeamFileTask) => api.setTeamFileTask(wsId, file.id, task.id, {
      expected_user_id: userId,
      version: task.version,
      selected: !task.selected,
    }),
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
          <DialogTitle className="break-all">{t(($) => $.web.files.use_in_task)} {file.name}</DialogTitle>
          <DialogDescription>{t(($) => $.web.files.task_access)}</DialogDescription>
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
