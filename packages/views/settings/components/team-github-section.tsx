"use client";

import { useEffect, useRef } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { api, ApiError } from "@multica/core/api";
import { useAuthStore } from "@multica/core/auth";
import { useFeatureEnabled } from "@multica/core/config";
import { useCurrentWorkspace } from "@multica/core/paths";
import { Button } from "@multica/ui/components/ui/button";
import { useT } from "../../i18n";
import { isDesktopShell, openExternal } from "../../platform";
import { SettingsCard, SettingsRow, SettingsSection } from "./settings-layout";
import { installationKey } from "./team-repositories-section";

export function TeamGitHubSection() {
  const enabled = useFeatureEnabled("team_repos", false);
  return enabled && !isDesktopShell() ? <PersonalGitHub /> : null;
}

function PersonalGitHub() {
  const workspace = useCurrentWorkspace();
  const userId = useAuthStore((state) => state.user?.id);
  return workspace && userId ? (
    <Connections key={JSON.stringify([workspace.id, userId])}
      wsId={workspace.id} slug={workspace.slug} userId={userId} />
  ) : null;
}

function Connections({ wsId, slug, userId }: { wsId: string; slug: string; userId: string }) {
  const { t } = useT("settings");
  const client = useQueryClient();
  const active = useRef(false);
  useEffect(() => {
    active.current = true;
    return () => { active.current = false; };
  }, []);
  const queryKey = ["team-github", wsId, userId];
  const directory = useQuery({
    queryKey,
    queryFn: () => api.listTeamGitHub(wsId),
    retry: false,
    gcTime: 0,
    refetchOnMount: "always",
  });
  const connect = useMutation({
    retry: false,
    mutationFn: async (installationId: number) => {
      const { url, state } = await api.connectTeamGitHub(wsId, installationId);
      if (!active.current) return;
      window.sessionStorage.setItem("team-github.pending", JSON.stringify({
        state, wsId, slug, userId, installationId,
      }));
      openExternal(url, { webTarget: "same-tab" });
    },
    onError: () => toast.error(t(($) => $.repositories.github_connect_failed)),
  });
  const disconnect = useMutation({
    retry: false,
    mutationFn: (id: number) => api.disconnectTeamGitHub(wsId, id),
    onError: (error) => {
      toast.error(error instanceof ApiError && error.status === 502
        ? t(($) => $.team_repos.unconfirmed)
        : t(($) => $.team_repos.disconnect_failed));
    },
    onSettled: async () => {
      await Promise.all([
        client.invalidateQueries({ queryKey }),
        client.invalidateQueries({ queryKey: installationKey({ wsId, userId, source: "personal" }) }),
      ]);
    },
  });

  if (!directory.isFetchedAfterMount || (directory.error instanceof ApiError && directory.error.status === 404)) return null;
  if (!directory.isError && !directory.data?.installations.length) return null;

  return (
    <SettingsSection title={t(($) => $.team_repos.github)}>
      <SettingsCard>
        {directory.isError ? (
          <SettingsRow label={t(($) => $.team_repos.failed)}>
            <Button variant="outline" size="sm" onClick={() => void directory.refetch()}>
              {t(($) => $.team_repos.retry)}
            </Button>
          </SettingsRow>
        ) : directory.data?.installations.map(({ id, account, connected }) => (
          <SettingsRow key={id} label={account} description={connected
            ? t(($) => $.account.git_identity.status_connected)
            : t(($) => $.account.git_identity.status_not_connected)}>
            <Button variant="outline" size="sm" disabled={connect.isPending || disconnect.isPending}
              onClick={() => connected ? disconnect.mutate(id) : connect.mutate(id)}>
              {connected ? t(($) => $.account.git_identity.github_disconnect) : t(($) => $.repositories.connect_github)}
            </Button>
          </SettingsRow>
        ))}
      </SettingsCard>
    </SettingsSection>
  );
}
