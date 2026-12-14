"use client";

import { useRef, useState, type ReactNode } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { AnimatePresence, motion, useIsPresent } from "motion/react";
import { useReducedMotion } from "@multica/core/appearance";
import { UI_EASE_OUT, UI_MOTION_DURATION } from "@multica/ui/lib/motion";
import { toast } from "sonner";
import { api, ApiError, type TeamFile, type TeamFileScope } from "@multica/core/api";
import { useAuthStore } from "@multica/core/auth";
import { FileName, FilePreview, type Preview } from "./file-preview";
import { FileTaskDialog } from "./file-task-dialog";
import { useTeamFilesAvailable } from "./use-team-files-available";
import { useWorkspaceId } from "@multica/core/hooks";
import { isProjectArchived } from "@multica/core/projects";
import { projectListOptions } from "@multica/core/projects/queries";
import { memberListOptions } from "@multica/core/workspace/queries";
import { Button } from "@multica/ui/components/ui/button";
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle } from "@multica/ui/components/ui/dialog";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@multica/ui/components/ui/select";
import { Download, FileText, FolderInput, Trash2, Upload } from "@multica/ui/icons";
import { formatBytes } from "../common/format-bytes";
import { SegmentedToggle } from "../common/segmented-toggle";
import { downloadBlob } from "../editor/utils/mermaid-export";
import { useT } from "../i18n";
import { PAGE_GUTTER, PageHeader } from "../layout/page-header";

type Identity = { wsId: string; userId: string };
type Choice = { value: string; label: string; archived?: boolean; scope: TeamFileScope };

function LocationSelect({ items, value, label, onChange }: {
  items: Choice[];
  value: string | null;
  label: string;
  onChange: (value: string | null) => void;
}) {
  return (
    <Select items={items} value={value} onValueChange={onChange}>
      <SelectTrigger size="sm" aria-label={label} className="max-w-full">
        <SelectValue placeholder={label} />
      </SelectTrigger>
      <SelectContent>
        {items.map((item) => <SelectItem key={item.value} value={item.value}>{item.label}</SelectItem>)}
      </SelectContent>
    </Select>
  );
}

export function FilesPage() {
  const wsId = useWorkspaceId();
  const enabled = useTeamFilesAvailable(wsId);
  const userId = useAuthStore((s) => s.user?.id);
  const { t } = useT("layout");
  if (!enabled || !userId) return <PageHeader>{t(($) => $.tab.unknown)}</PageHeader>;
  return <WorkspaceFiles key={wsId + "/" + userId} wsId={wsId} userId={userId} />;
}

function WorkspaceFiles({ wsId, userId }: Identity) {
  const { t } = useT("layout");
  const { t: common } = useT("common");
  const [kind, setKind] = useState<TeamFileScope["kind"]>("personal");
  const [projectId, setProjectId] = useState<string | null>(null);
  const projects = useQuery(projectListOptions(wsId));
  const members = useQuery(memberListOptions(wsId));
  const role = members.isSuccess && members.data.find((member) => member.user_id === userId)?.role;
  const admin = role === "owner" || role === "admin";
  const personal: Choice = { value: "personal", label: t(($) => $.web.files.personal), scope: { kind: "personal" } };
  const shared: Choice = { value: "public", label: t(($) => $.web.files.public), scope: { kind: "public" } };
  const choices: Choice[] = projects.isSuccess
    ? projects.data.map((p) => ({
        value: p.id, label: p.title, archived: isProjectArchived(p), scope: { kind: "project", project_id: p.id },
      }))
    : [];
  const current = kind === "project" ? choices.find((p) => p.value === projectId) : kind === "public" ? shared : personal;
  const targets = [personal, ...choices, ...(admin ? [shared] : [])].filter((item) => !item.archived && item.value !== current?.value);
  return (
    <div className="flex h-full min-h-0 flex-col">
      <PageHeader><h1 className="text-body font-medium">{t(($) => $.nav.files)}</h1></PageHeader>
      <div className={PAGE_GUTTER + " flex flex-wrap items-center gap-3 border-b py-3"}>
        <SegmentedToggle
          value={kind}
          options={[["personal", personal.label], ["project", t(($) => $.web.files.project)], ["public", shared.label]]}
          onChange={setKind}
        />
        {kind === "project" && (
          projects.isError ? <Button variant="outline" size="sm" onClick={() => void projects.refetch()}>{t(($) => $.web.files.retry)}</Button>
          : projects.isPending ? common(($) => $.loading)
          : choices.length === 0 ? t(($) => $.web.files.no_projects)
          : <LocationSelect items={choices} value={current?.value ?? null} label={t(($) => $.web.files.choose)} onChange={setProjectId} />
        )}
      </div>
      {current && (
        <FileList key={current.value} wsId={wsId} userId={userId} scope={current.scope}
          targets={targets} writable={!current.archived && (kind !== "public" || admin)} />
      )}
    </div>
  );
}

type Action =
  | { kind: "upload"; file: File }
  | { kind: "download" | "delete"; file: TeamFile }
  | { kind: "move"; file: TeamFile; destination: TeamFileScope };

function FileRow({ children }: { children: ReactNode }) {
  const present = useIsPresent();
  const reduced = useReducedMotion();
  return (
    <motion.li
      inert={!present}
      initial={{ opacity: 0, y: 4 }}
      animate={{ opacity: 1, y: 0 }}
      exit={{ opacity: 0, height: 0, overflow: "hidden" }}
      transition={{ duration: reduced ? 0 : UI_MOTION_DURATION.fast, ease: UI_EASE_OUT }}
    >
      <div className="flex items-center gap-2 py-2">{children}</div>
    </motion.li>
  );
}

function FileList({ wsId, userId, scope, targets, writable }: Identity & {
  scope: TeamFileScope;
  targets: Choice[];
  writable: boolean;
}) {
  const { t } = useT("layout");
  const { t: common } = useT("common");
  const client = useQueryClient();
  const input = useRef<HTMLInputElement>(null);
  const [dialog, setDialog] = useState<{ kind: "move" | "delete"; file: TeamFile } | null>(null);
  const [preview, setPreview] = useState<Preview | null>(null);
  const [taskFileId, setTaskFileId] = useState<string | null>(null);
  const [open, setOpen] = useState(false);
  const [destination, setDestination] = useState<string | null>(null);
  const target = targets.find((item) => item.value === destination);
  const prefix = ["team-files", wsId, userId] as const;
  const list = useQuery({
    queryKey: [...prefix, scope],
    queryFn: () => api.listTeamFiles(wsId, scope),
    retry: false,
    gcTime: 0,
    refetchOnMount: "always",
  });
  function denyPreview() {
    setPreview(null);
    toast.error(t(($) => $.web.files.failed));
    void client.resetQueries({ queryKey: ["team-files", wsId, userId] });
  }
  if (preview && (!list.isSuccess || !list.isFetchedAfterMount || !list.data.files.includes(preview.file))) {
    setPreview(null);
  }
  const operation = useMutation({
    mutationFn: async (action: Action) => {
      switch (action.kind) {
        case "upload": await api.uploadTeamFile(wsId, scope, action.file); break;
        case "download": downloadBlob(await api.downloadTeamFile(wsId, action.file.id), action.file.name); break;
        case "move": await api.moveTeamFile(wsId, action.file.id, action.destination); break;
        case "delete": await api.deleteTeamFile(wsId, action.file.id); break;
      }
    },
    onSuccess: (_, action) => {
      if (action.kind === "download") return;
      setOpen(false);
      return client.invalidateQueries({ queryKey: prefix });
    },
    onError: async (error) => {
      toast.error(t(($) => $.web.files.failed));
      if (error instanceof ApiError && [401, 403, 404].includes(error.status)) {
        setOpen(false);
        await client.resetQueries({ queryKey: prefix });
      }
    },
  });
  if (list.isError) {
    return (
      <div role="alert" className="flex items-center justify-center gap-2 py-8 text-body">
        {t(($) => $.web.files.failed)}
        <Button variant="outline" size="sm" onClick={() => void list.refetch()}>{t(($) => $.web.files.retry)}</Button>
      </div>
    );
  }
  if (!list.isSuccess || !list.isFetchedAfterMount) return <div className="animate-skeleton m-4 h-8 rounded-md bg-muted" />;
  const taskFile = list.data.files.find((file) => file.id === taskFileId);
  const useInTask = t(($) => $.web.files.use_in_task);
  const canWrite = writable && list.data.can_write;
  const busy = operation.isPending;
  const move = t(($) => $.web.files.move);
  const remove = common(($) => $.delete);
  const download = t(($) => $.web.files.download);
  function show(kind: "delete" | "move", file: TeamFile) {
    setDestination(null);
    setDialog({ kind, file });
    setOpen(true);
  }
  return (
    <div className={PAGE_GUTTER + " min-h-0 flex-1 overflow-y-auto text-body"}>
      <div className="flex h-12 items-center justify-end">
        {canWrite ? (
          <>
            <input ref={input} type="file" hidden onChange={(event) => {
              const file = event.target.files?.[0];
              event.target.value = "";
              if (file && !busy) operation.mutate({ kind: "upload", file });
            }} />
            <Button size="sm" disabled={busy} onClick={() => input.current?.click()}>
              <Upload />{t(($) => $.web.files.upload)}
            </Button>
          </>
        ) : <span className="text-caption text-muted-foreground">{t(($) => $.web.files.read_only)}</span>}
      </div>
      {list.data.files.length === 0 && <p className="py-8 text-center text-muted-foreground">{t(($) => $.web.files.empty)}</p>}
      <ul className="divide-y">
        <AnimatePresence initial={false}>
          {list.data.files.map((file) => (
            <FileRow key={file.id}>
              <FileText className="size-4 shrink-0 text-muted-foreground" />
              <FileName file={file} disabled={busy} onPreview={setPreview} />
              <span className="text-caption text-muted-foreground tabular-nums">{formatBytes(file.size)}</span>
              <Button size="sm" variant="ghost" aria-label={useInTask + " " + file.name} aria-haspopup="dialog"
                disabled={busy} onClick={() => setTaskFileId(file.id)}>{useInTask}</Button>
              <Button size="icon-sm" variant="ghost" title={download} aria-label={download + " " + file.name}
                disabled={busy} onClick={() => operation.mutate({ kind: "download", file })}><Download /></Button>
              {canWrite && file.can_manage && (
                <>
                  {targets.length > 0 && <Button size="icon-sm" variant="ghost" title={move} aria-label={move + " " + file.name}
                    disabled={busy} onClick={() => show("move", file)}><FolderInput /></Button>}
                  <Button size="icon-sm" variant="ghost" title={remove} aria-label={remove + " " + file.name}
                    disabled={busy} onClick={() => show("delete", file)}><Trash2 /></Button>
                </>
              )}
            </FileRow>
          ))}
        </AnimatePresence>
      </ul>
      {preview && <FilePreview wsId={wsId} preview={preview} onDenied={denyPreview}
        onClosed={() => setPreview(null)} />}
      {taskFile && <FileTaskDialog key={taskFile.id} file={taskFile} wsId={wsId} userId={userId}
        onClosed={() => setTaskFileId(null)} />}
      {canWrite && dialog && list.data.files.some((file) => file.id === dialog.file.id && file.can_manage) && (
        <Dialog open={open} onOpenChange={(next) => { if (!busy) setOpen(next); }}
          onOpenChangeComplete={(next) => { if (!next) setDialog(null); }}>
          <DialogContent>
            <DialogHeader>
              <DialogTitle className="break-all">{dialog.kind === "move" ? move : remove} {dialog.file.name}</DialogTitle>
            </DialogHeader>
            {dialog.kind === "move" && (
              <LocationSelect items={targets} value={target?.value ?? null} label={t(($) => $.web.files.destination)} onChange={setDestination} />
            )}
            <DialogFooter>
              <Button variant="outline" disabled={busy} onClick={() => setOpen(false)}>{common(($) => $.cancel)}</Button>
              {dialog.kind === "move"
                ? <Button disabled={busy || !target} onClick={() => target && operation.mutate({ kind: "move", file: dialog.file, destination: target.scope })}>{move}</Button>
                : <Button variant="destructive" disabled={busy} onClick={() => operation.mutate({ kind: "delete", file: dialog.file })}>{remove}</Button>}
            </DialogFooter>
          </DialogContent>
        </Dialog>
      )}
    </div>
  );
}
