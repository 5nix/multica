"use client";

import { useLayoutEffect, useRef, useState } from "react";
import { useRouter } from "next/navigation";
import { z } from "zod";
import { api } from "@multica/core/api";
import { useAuthStore } from "@multica/core/auth";
import { useConfigStore, useFeatureEnabled } from "@multica/core/config";
import { paths } from "@multica/core/paths";
import { useT } from "@multica/views/i18n";
import { isDesktopShell } from "@multica/views/platform";

const pending = z.object({
  state: z.string().min(1),
  wsId: z.string().min(1),
  slug: z.string().regex(/^[a-z0-9]+(?:-[a-z0-9]+)*$/),
  userId: z.string().min(1),
  installationId: z.number().int().positive().safe(),
});

function takeCallback() {
  const params = new URLSearchParams(window.location.search);
  window.history.replaceState(null, "", "/auth/team-github");
  try {
    const raw = window.sessionStorage.getItem("team-github.pending");
    window.sessionStorage.removeItem("team-github.pending");
    const context = pending.parse(JSON.parse(raw ?? "null"));
    const matched = params.getAll("state").length === 1 && params.get("state") === context.state;
    const code = matched && !params.has("error") && params.getAll("code").length === 1
      ? params.get("code") : null;
    const cancelled = matched && params.get("error") === "access_denied";
    return { context, code, cancelled };
  } catch {
    return null;
  }
}

type Failure = { settings?: string; cancelled?: boolean };

export default function TeamGitHubCallback() {
  const router = useRouter();
  const { t } = useT("settings");
  const { t: common } = useT("common");
  const { t: auth } = useT("auth");
  const userId = useAuthStore((s) => s.user?.id);
  const status = useAuthStore((s) => s.status);
  const config = useConfigStore((s) => s.configStatus);
  const enabled = useFeatureEnabled("team_repos", false);
  const callback = useRef<ReturnType<typeof takeCallback> | undefined>(undefined);
  const handled = useRef(false);
  const owner = useRef<string | null>(null);
  const mounted = useRef(false);
  const [failure, setFailure] = useState<Failure | null>(null);

  useLayoutEffect(() => {
    mounted.current = true;
    return () => { mounted.current = false; };
  }, []);

  useLayoutEffect(() => {
    if (handled.current) {
      if (owner.current && (userId !== owner.current || status !== "authenticated" || !enabled)) {
        owner.current = null;
        setFailure({});
      }
      return;
    }
    if (callback.current === undefined) callback.current = takeCallback();
    if (status === "authenticating" || config === "idle" || config === "loading") return;
    handled.current = true;
    const result = callback.current;
    callback.current = null;
    if (!result || status !== "authenticated" || result.context.userId !== userId) {
      setFailure({});
      return;
    }
    const { context, code, cancelled } = result;
    owner.current = context.userId;
    const settings = paths.workspace(context.slug).settings() + "?tab=profile";
    if (!enabled || config !== "ready" || isDesktopShell() || !code?.trim()) {
      setFailure({ settings, cancelled });
      return;
    }
    void api.completeTeamGitHub(context.wsId, context.installationId, context.state, code).then(
      () => {
        if (mounted.current && owner.current === context.userId) router.replace(settings);
      },
      () => {
        if (mounted.current && owner.current === context.userId) setFailure({ settings });
      },
    );
  }, [config, enabled, router, status, userId]);

  return (
    <main className="flex min-h-dvh flex-col items-center justify-center gap-4 text-body">
      {failure ? (
        <>
          <p role="alert">{failure.cancelled ? t(($) => $.team_repos.cancelled) : t(($) => $.repositories.github_connect_failed)}</p>
          <a className="underline" href={failure.settings ?? paths.login()}>
            {failure.settings ? t(($) => $.team_repos.back) : auth(($) => $.web.callback.back_to_login)}
          </a>
        </>
      ) : <p role="status">{common(($) => $.loading)}</p>}
    </main>
  );
}
