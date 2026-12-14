"use client";

import { useId, useState, type ReactNode } from "react";
import { useInfiniteQuery, useQuery } from "@tanstack/react-query";
import { api, type TeamInstallation } from "@multica/core/api";
import { useAuthStore } from "@multica/core/auth";
import { useConfigStore } from "@multica/core/config";
import { useCurrentWorkspace } from "@multica/core/paths";
import { Button } from "@multica/ui/components/ui/button";
import { Checkbox } from "@multica/ui/components/ui/checkbox";
import { Input } from "@multica/ui/components/ui/input";
import { repoShortLabel } from "../../common/github-url";
import { useDebouncedValue } from "../../common/use-debounced-value";
import { useT } from "../../i18n";
import { isDesktopShell } from "../../platform";
import { GithubRefField, githubRefHasError } from "./github-ref-field";

type PickerProps = {
  wsId: string;
  attachedUrls: Set<string>;
  busy: boolean;
  onAttach: (url: string, ref: string | undefined, repositoryId: number, branchPush: boolean) => Promise<void>;
  children: ReactNode;
};

export function PersonalRepositoryPicker(props: PickerProps) {
  const enabled = useConfigStore((state) => state.featureFlags?.team_repos);
  if (!enabled || isDesktopShell()) return props.children;
  return <CurrentUserPicker {...props} />;
}

function CurrentUserPicker(props: PickerProps) {
  const userId = useAuthStore((state) => state.user?.id);
  const workspace = useCurrentWorkspace();
  if (!userId || !props.wsId || workspace?.id !== props.wsId) return props.children;
  return <Accounts key={userId} {...props} userId={userId} />;
}

function Accounts({ children, userId, ...props }: PickerProps & { userId: string }) {
  const { t } = useT("projects");
  const [accountId, setAccountId] = useState<number>();
  const queryKey = ["team-repositories", props.wsId, userId, "personal"] as const;
  const query = useQuery({
    queryKey,
    queryFn: () => api.listTeamInstallations(props.wsId),
    retry: false,
    gcTime: 0,
    refetchOnMount: "always",
  });
  if (!query.isSuccess || !query.isFetchedAfterMount) return children;
  const accounts = query.data.installations.filter((item) =>
    item.source === "personal" && item.github_installation && (item.all || item.selected.length > 0),
  );
  const active = accounts.find((item) => item.id === accountId);
  if (active) {
    return (
      <Repositories
        key={JSON.stringify([active.id, active.account, active.version])}
        {...props}
        busy={props.busy || query.fetchStatus !== "idle"}
        item={active}
        queryKey={queryKey}
        onCancel={() => setAccountId(undefined)}
      />
    );
  }
  return (
    <>
      {children}
      {accounts.map((item) => (
        <Button key={item.id} variant="outline" size="sm" className="mt-2 w-full"
          disabled={props.busy} onClick={() => setAccountId(item.id)}>
          <span className="truncate">{t(($) => $.web.personal_repo.choose, { account: item.account })}</span>
        </Button>
      ))}
    </>
  );
}

function Repositories({ wsId, attachedUrls, busy, onAttach, item, queryKey, onCancel }:
  Omit<PickerProps, "children"> & {
    item: TeamInstallation;
    queryKey: readonly string[];
    onCancel: () => void;
  }) {
  const { t } = useT("projects");
  const { t: settings } = useT("settings");
  const { t: common } = useT("common");
  const [search, setSearch] = useState("");
  const [submitting, setSubmitting] = useState(false);
  const pushHintId = useId();
  const [selection, setSelection] = useState<{ id: number; url: string; ref: string; branchPush: boolean }>();
  const q = useDebouncedValue(search.trim(), 250);
  const query = useInfiniteQuery({
    queryKey: [...queryKey, item.id, item.account, item.version, q],
    queryFn: ({ pageParam, signal }) => api.listTeamRepositories(wsId, item.id, q, pageParam, signal),
    initialPageParam: "",
    getNextPageParam: (page) => page.next_cursor || undefined,
    retry: false,
    gcTime: 0,
    refetchOnMount: "always",
  });
  const loading = q !== search.trim() || query.isPending ||
    (query.fetchStatus !== "idle" && !query.isFetchingNextPage);
  const allowed = new Set(item.selected);
  const rows = query.data?.pages.flatMap((page) => page.repositories.flatMap(({ id, project_url }) =>
    project_url && (item.all || allowed.has(id)) ? [{ id, url: project_url }] : [],
  )) ?? [];
  if (selection && query.isSuccess && rows.some(({ id, url }) => id === selection.id && url === selection.url)) {
    const disabled = busy || submitting || loading || attachedUrls.has(selection.url) || githubRefHasError(selection.ref);
    return (
      <div className="animate-inbox-enter-fade space-y-2 text-caption">
        <p className="break-all font-medium">{selection.url}</p>
        <GithubRefField autoFocus value={selection.ref} onChange={(ref) => setSelection({ ...selection, ref })} />
        <p className="text-muted-foreground">{t(($) => $.web.personal_repo.scope)}</p>
        <label className="flex items-start gap-2 font-medium">
          <Checkbox
            checked={selection.branchPush}
            disabled={busy || submitting}
            aria-describedby={pushHintId}
            onCheckedChange={(branchPush) => setSelection({ ...selection, branchPush })}
          />
          {t(($) => $.web.personal_repo.branch_push)}
        </label>
        <p id={pushHintId} className="text-muted-foreground">{t(($) => $.web.personal_repo.branch_push_hint)}</p>
        <div className="flex flex-wrap justify-end gap-2">
          <Button variant="ghost" size="sm" disabled={busy || submitting} onClick={() => setSelection(undefined)}>
            {common(($) => $.cancel)}
          </Button>
          <Button
            size="sm"
            disabled={disabled}
            onClick={() => {
              setSubmitting(true);
              void onAttach(selection.url, selection.ref.trim() || undefined, selection.id, selection.branchPush)
                .finally(() => setSubmitting(false));
            }}
          >
            {t(($) => $.web.personal_repo.confirm)}
          </Button>
        </div>
      </div>
    );
  }
  return (
    <div className="animate-inbox-enter-fade space-y-2 text-caption">
      <div className="flex items-center justify-between gap-2">
        <span className="truncate">{item.account}</span>
        <Button variant="ghost" size="sm" onClick={onCancel}>{common(($) => $.cancel)}</Button>
      </div>
      <Input autoFocus value={search} onChange={(event) => setSearch(event.target.value)}
        aria-label={settings(($) => $.team_repos.search)} placeholder={settings(($) => $.team_repos.search)} />
      <div className="max-h-56 space-y-1 overflow-y-auto">
        {loading ? settings(($) => $.repositories.github_loading) : query.isError ? (
          <div role="alert">
            {settings(($) => $.team_repos.failed)}
            <Button variant="ghost" size="sm" onClick={() => void query.refetch()}>
              {settings(($) => $.team_repos.retry)}
            </Button>
          </div>
        ) : (
          <>
            {rows.map(({ id, url }) => (
              <Button key={id} variant="ghost" size="sm" className="w-full justify-start"
                disabled={busy || attachedUrls.has(url)}
                onClick={() => setSelection({ id, url, ref: "", branchPush: true })}>
                <span className="truncate">{repoShortLabel(url)}</span>
                {attachedUrls.has(url) && t(($) => $.resources.attached_badge)}
              </Button>
            ))}
            {query.hasNextPage ? (
              <Button variant="ghost" size="sm" disabled={query.isFetchingNextPage}
                onClick={() => void query.fetchNextPage()}>
                {settings(($) => $.repositories.github_load_more)}
              </Button>
            ) : !rows.length && t(($) => $.resources.repos_search_empty)}
          </>
        )}
      </div>
    </div>
  );
}
