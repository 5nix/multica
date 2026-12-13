"use client";

import { useEffect, useState } from "react";
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { api, ApiError, dispatchReasonCode, type TeamInstallation, type TeamRepositoryChange } from "@multica/core/api";
import { useAuthStore } from "@multica/core/auth";
import { useFeatureEnabled } from "@multica/core/config";
import { useCurrentWorkspace } from "@multica/core/paths";
import { Button, buttonVariants } from "@multica/ui/components/ui/button";
import { Checkbox } from "@multica/ui/components/ui/checkbox";
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle, DialogTrigger,
} from "@multica/ui/components/ui/dialog";
import { Input } from "@multica/ui/components/ui/input";
import { Switch } from "@multica/ui/components/ui/switch";
import { useDebouncedValue } from "../../common/use-debounced-value";
import { useT } from "../../i18n";
import { isDesktopShell } from "../../platform";
import { SettingsCard, SettingsRow, SettingsSection } from "./settings-layout";

type Source = TeamInstallation["source"];

export function TeamRepositoriesSection({ source }: { source: Source }) {
  const enabled = useFeatureEnabled("team_repos", false);
  return enabled && !isDesktopShell() ? <CurrentInstallations source={source} /> : null;
}

function CurrentInstallations({ source }: { source: Source }) {
  const wsId = useCurrentWorkspace()?.id;
  const userId = useAuthStore((state) => state.user?.id);
  return wsId && userId ? (
    <Installations key={JSON.stringify([wsId, userId, source])} wsId={wsId} userId={userId} source={source} />
  ) : null;
}

type Scope = { wsId: string; userId: string; source: Source };

export function installationKey({ wsId, userId, source }: Scope) {
  return ["team-repositories", wsId, userId, source] as const;
}

function Installations(scope: Scope) {
  const { t } = useT("settings");
  const query = useQuery({
    queryKey: installationKey(scope),
    queryFn: () => api.listTeamInstallations(scope.wsId),
    retry: false,
    refetchOnMount: "always",
    gcTime: 0,
  });
  const accounts = query.data?.installations.filter((item) => item.source === scope.source);
  if (query.isPending || !query.isFetchedAfterMount) return null;
  if (!query.isError && !accounts?.length) return null;

  return (
    <SettingsSection
      title={scope.source === "personal" ? t(($) => $.team_repos.personal) : t(($) => $.team_repos.organization)}
    >
      <SettingsCard>
        {query.isError ? (
          <SettingsRow label={t(($) => $.team_repos.failed)}>
            <Button variant="outline" size="sm" onClick={() => void query.refetch()}>
              {t(($) => $.team_repos.retry)}
            </Button>
          </SettingsRow>
        ) : accounts?.map((item) => (
          <InstallationRow key={JSON.stringify([item.id, item.account, item.version, item.all, item.github_installation])}
            scope={scope} item={item} />
        ))}
      </SettingsCard>
    </SettingsSection>
  );
}

type RowProps = { scope: Scope; item: TeamInstallation };

function InstallationRow({ scope, item }: RowProps) {
  const { t } = useT("settings");
  const [open, setOpen] = useState(false);
  const client = useQueryClient();
  const save = useMutation({
    retry: false,
    networkMode: "always",
    mutationFn: (input: TeamRepositoryChange) => api.updateTeamRepositories(scope.wsId, item.id,
      item.github_installation ? { ...input, expected_user_id: scope.userId } : input),
    onError: (err) => {
      if (dispatchReasonCode(err) === "github_installation_expansion_required") {
        toast.error(t(($) => $.team_repos.expand));
      } else if (err instanceof ApiError && [401, 403, 404, 409].includes(err.status)) {
        toast.error(t(($) => $.team_repos.changed));
      } else {
        toast.error(t(($) => $.repositories.toast_save_failed));
      }
    },
    onSettled: async () => {
      await client.invalidateQueries({ queryKey: installationKey(scope), exact: true });
      setOpen(false);
    },
  });

  return (
    <SettingsRow
      label={item.account}
      description={!item.installation_all ? t(($) => $.team_repos.expand) : item.all
        ? t(($) => $.team_repos.all)
        : t(($) => $.repositories.github_selected_count, { count: item.selected.length })}
    >
      <Dialog open={open} onOpenChange={(next) => { if (!save.isPending) setOpen(next); }}>
        <DialogTrigger render={<Button size="sm" variant="outline" />}>
          {t(($) => $.repositories.github_picker_title)}
        </DialogTrigger>
        <DialogContent className="flex max-h-[85%] flex-col sm:max-w-lg" showCloseButton={!save.isPending}>
          <Picker scope={scope} item={item} close={() => setOpen(false)} saving={save.isPending} submit={save.mutate} />
        </DialogContent>
      </Dialog>
    </SettingsRow>
  );
}

function installationSettings(item: TeamInstallation) {
  if (!item.github_installation) return null;
  if (item.source === "personal") return `https://github.com/settings/installations/${item.id}`;
  if (!/^[a-zA-Z0-9]+(?:-[a-zA-Z0-9]+)*$/.test(item.account)) return null;
  return `https://github.com/organizations/${item.account}/settings/installations/${item.id}`;
}

function Picker({ scope, item, close, saving, submit }: RowProps & {
  close: () => void;
  saving: boolean;
  submit: (input: TeamRepositoryChange) => void;
}) {
  const { t } = useT("settings");
  const client = useQueryClient();
  const [mode, setMode] = useState<"manual" | "all" | "expand">(item.all ? "all" : "manual");
  const all = mode !== "manual";
  // A live access refresh can reveal or hide saved IDs without changing the policy version.
  const [draft, setDraft] = useState<{ base: number[]; ids: Set<number> }>();
  const ids = draft?.base === item.selected ? draft.ids : new Set(item.selected);
  const [search, setSearch] = useState("");
  const q = useDebouncedValue(search.trim(), 250);
  const manual = !all && !item.all;
  const repositories = useInfiniteQuery({
    queryKey: [...installationKey(scope), item.id, item.account, item.version, q],
    queryFn: ({ pageParam }) => api.listTeamRepositories(scope.wsId, item.id, q, pageParam),
    initialPageParam: "",
    getNextPageParam: (page) => page.next_cursor || undefined,
    enabled: manual,
    retry: false,
    gcTime: 0,
    refetchOnMount: "always",
  });
  const error = repositories.error;
  const { wsId, userId, source } = scope;
  useEffect(() => {
    if (error instanceof ApiError && [401, 403, 404, 409].includes(error.status)) {
      void client.invalidateQueries({ queryKey: installationKey({ wsId, userId, source }), exact: true });
    }
  }, [client, error, wsId, userId, source]);

  const changed = ids.size !== item.selected.length || item.selected.some((id) => !ids.has(id));
  const loading = q !== search.trim() || repositories.isPending || (repositories.isFetching && !repositories.isFetchingNextPage);
  const rows = repositories.data?.pages.flatMap((page) => page.repositories) ?? [];
  const blocked = all && !item.installation_all;
  const settings = item.installation_all ? null : installationSettings(item);
  const confirm = all && !item.all && (mode === "expand" || settings !== null);
  return (
    <>
      <DialogHeader>
        <DialogTitle>{item.account}</DialogTitle>
        <DialogDescription>{t(($) => $.repositories.description)}</DialogDescription>
      </DialogHeader>
      <label className="flex items-center justify-between gap-3 text-body font-medium">
        {t(($) => $.team_repos.all)}
        <Switch checked={all} disabled={saving || changed} onCheckedChange={(checked) => {
          setMode(!checked ? "manual" : settings ? "expand" : "all");
        }} />
      </label>
      <div className="flex h-64 min-h-0 flex-col gap-3 text-body">
        {!manual ? (
          <>
            <p role="status">{blocked ? t(($) => $.team_repos.expand) : all ? t(($) => $.team_repos.include) : t(($) => $.team_repos.restore)}</p>
            {blocked && settings ? (
              <a className={buttonVariants({ size: "sm", variant: "outline", className: "self-start" })}
                href={settings} target="_blank" rel="noopener noreferrer">
                {t(($) => $.team_repos.configure)}
              </a>
            ) : null}
            {confirm && blocked ? <p>{t(($) => $.team_repos.return_confirm)}</p> : null}
          </>
        ) : (
          <>
            <Input value={search} onChange={(event) => setSearch(event.target.value)}
              aria-label={t(($) => $.team_repos.search)} placeholder={t(($) => $.team_repos.search)} />
            <div className="min-h-0 flex-1 overflow-y-auto px-1">
              {loading ? t(($) => $.repositories.github_loading) : repositories.isError ? (
                <div role="alert">
                  {t(($) => $.team_repos.failed)}
                  <Button variant="ghost" size="sm" onClick={() => void repositories.refetch()}>
                    {t(($) => $.team_repos.retry)}
                  </Button>
                </div>
              ) : rows.length ? rows.map((repo) => (
                <label key={repo.id} className="flex items-center gap-3 py-2">
                  <Checkbox checked={ids.has(repo.id)} disabled={saving} onCheckedChange={(checked) => {
                    const next = new Set(ids);
                    if (checked) next.add(repo.id);
                    else next.delete(repo.id);
                    setDraft({ base: item.selected, ids: next });
                  }} />
                  <span className="truncate">{repo.name}</span>
                </label>
              )) : q ? t(($) => $.repositories.github_no_search_results) : t(($) => $.repositories.github_empty)}
              {!loading && !repositories.isError && repositories.hasNextPage ? (
                <Button variant="ghost" size="sm" disabled={repositories.isFetchingNextPage}
                  onClick={() => void repositories.fetchNextPage()}>
                  {t(($) => $.repositories.github_load_more)}
                </Button>
              ) : null}
            </div>
            <span className="text-caption text-muted-foreground">{t(($) => $.repositories.github_selected_count, { count: ids.size })}</span>
          </>
        )}
      </div>
      <DialogFooter>
        <Button variant="ghost" disabled={saving} onClick={close}>{t(($) => $.repositories.github_cancel)}</Button>
        <Button disabled={saving || (blocked && !confirm) || (manual ? !changed || loading || repositories.isError : all === item.all)}
          onClick={() => submit(manual
            ? { version: item.version, change: "select", ids: [...ids] }
            : { version: item.version, change: all ? "enable" : "disable" })}>
          {confirm ? t(($) => $.team_repos.verify_enable) : t(($) => $.repositories.save)}
        </Button>
      </DialogFooter>
    </>
  );
}
