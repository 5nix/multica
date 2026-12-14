"use client";

import { useEffect, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { useAuthStore } from "@multica/core/auth";
import { useFeatureEnabled } from "@multica/core/config";
import {
  teamQuotaOptions,
  teamQuotaUsageOptions,
} from "@multica/core/runtimes/queries";
import { useViewingTimezone } from "../../common/use-viewing-timezone";
import { useT, useTimeAgo } from "../../i18n";
import { ProviderLogo } from "./provider-logo";

export function TeamQuota({ wsId }: { wsId: string }) {
  const enabled = useFeatureEnabled("team_quota", false);
  const userId = useAuthStore((state) => state.user?.id);
  return enabled && wsId && userId
    ? <QuotaSummary key={wsId + "/" + userId} wsId={wsId} userId={userId} />
    : null;
}

type Viewer = { wsId: string; userId: string };

function QuotaSummary({ wsId, userId }: Viewer) {
  const { data, dataUpdatedAt, isError, isFetchedAfterMount } = useQuery(teamQuotaOptions(wsId, userId));
  const { t, i18n } = useT("runtimes");
  const timeAgo = useTimeAgo();
  const timeZone = useViewingTimezone();
  const [tick, setTick] = useState(() => Date.now());
  const now = Math.max(tick, dataUpdatedAt);

  // Expiry and reset can precede the next server refresh.
  useEffect(() => {
    if (!data) return;
    let next = now + 60_000;
    for (const subscription of data.subscriptions) {
      for (const window of subscription.windows) {
        for (const date of [window.expires_at, window.resets_at]) {
          const deadline = date && Date.parse(date);
          if (deadline && deadline > now) next = Math.min(next, deadline);
        }
      }
    }
    const timer = setTimeout(() => setTick(Date.now()), next - Date.now());
    return () => clearTimeout(timer);
  }, [data, now]);

  if (!isFetchedAfterMount || !data || isError || (!data.subscriptions.length && !data.can_view_usage)) return null;

  const percent = new Intl.NumberFormat(i18n.language, { maximumFractionDigits: 1 });
  const resetFormat = new Intl.DateTimeFormat(i18n.language, {
    timeZone,
    month: "short",
    day: "numeric",
    hour: "2-digit",
    minute: "2-digit",
  });
  const kinds = {
    other: t(($) => $.rate_limits.window_generic),
    session: t(($) => $.rate_limits.window_session),
    weekly: t(($) => $.rate_limits.window_weekly),
    weekly_opus: t(($) => $.rate_limits.window_weekly_opus),
    weekly_sonnet: t(($) => $.rate_limits.window_weekly_sonnet),
  };
  const unknown = t(($) => $.web.team_quota.unknown);

  return (
    <div className="space-y-6 px-6 py-4 text-body empty:hidden">
      {data.subscriptions.length > 0 && (
        <section>
          <h2 className="font-semibold">{t(($) => $.web.team_quota.title)}</h2>
          <div className="divide-y">
            {data.subscriptions.map(({ alias, provider, windows }) => (
              <div key={JSON.stringify([provider, alias])} className="py-3">
                <h3 className="flex items-center gap-2 font-medium">
                  <ProviderLogo provider={provider} className="size-4 shrink-0" />
                  <span className="break-words">{alias}</span>
                </h3>
                {!windows.length && <p className="text-muted-foreground">{unknown}</p>}
                {windows.map((window) => {
                  const { group, kind, state, remaining_percent: remaining } = window;
                  const reset = window.resets_at ? Date.parse(window.resets_at) : Infinity;
                  const observed = Date.parse(window.observed_at);
                  const fresh =
                    observed <= now && now < Date.parse(window.expires_at) && now < reset;
                  let value = unknown;
                  if (fresh && state === "not_started") {
                    value = t(($) => $.web.team_quota.not_started);
                  } else if (fresh && state === "exhausted") {
                    value = t(($) => $.rate_limits.limited);
                  } else if (fresh && state === "available" && remaining != null) {
                    value = t(($) => $.web.team_quota.remaining, { pct: percent.format(remaining) });
                  }
                  return (
                    <div
                      key={JSON.stringify([group, kind])}
                      className="mt-1 grid gap-x-3 text-caption text-muted-foreground sm:grid-cols-4"
                    >
                      <span className="break-words">
                        {group || t(($) => $.web.team_quota.general)} · {kinds[kind]}
                      </span>
                      <span className="text-foreground tabular-nums">{value}</span>
                      <span>
                        {Number.isFinite(reset) && (reset <= now
                          ? t(($) => $.rate_limits.reset_since)
                          : t(($) => $.rate_limits.resets_at, { time: resetFormat.format(reset) }))}
                      </span>
                      <span className="sm:text-end">
                        {observed <= now && t(($) => $.rate_limits.updated, { ago: timeAgo(window.observed_at) })}
                      </span>
                    </div>
                  );
                })}
              </div>
            ))}
          </div>
        </section>
      )}
      {data.can_view_usage && <TeamUsage wsId={wsId} userId={userId} />}
    </div>
  );
}

function TeamUsage({ wsId, userId }: Viewer) {
  const { data, isError, isFetchedAfterMount } = useQuery(teamQuotaUsageOptions(wsId, userId));
  const { t, i18n } = useT("runtimes");
  if (!isFetchedAfterMount || isError || !data?.usage.length) return null;
  const format = new Intl.NumberFormat(i18n.language);
  return (
    <div className="overflow-x-auto">
      <table className="w-full text-start text-caption">
        <caption className="mb-2 text-start text-body font-semibold">
          {t(($) => $.web.team_quota.usage)}
        </caption>
        <thead className="text-muted-foreground">
          <tr>
            <th className="text-start font-medium">{t(($) => $.web.team_quota.initiator)}</th>
            <th className="text-start font-medium">{t(($) => $.web.team_quota.agent)}</th>
            <th className="text-end font-medium">{t(($) => $.web.team_quota.input)}</th>
            <th className="text-end font-medium">{t(($) => $.web.team_quota.output)}</th>
          </tr>
        </thead>
        <tbody className="divide-y tabular-nums">
          {data.usage.map((row) => (
            <tr key={JSON.stringify([row.user_id, row.agent_id, row.attribution])}>
              <td className="py-2 pe-3">
                {row.user_id
                  ? row.user_name || row.user_id
                  : row.attribution
                    ? t(($) => $.web.team_quota.unattributed)
                    : t(($) => $.web.team_quota.unattended)}
              </td>
              <td className="pe-3">{row.agent_name || row.agent_id}</td>
              <td className="text-end">{format.format(row.input_tokens)}</td>
              <td className="text-end">{format.format(row.output_tokens)}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}
