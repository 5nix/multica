import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { I18nProvider } from "@multica/core/i18n/react";
import { useFeatureEnabled } from "@multica/core/config";
import { agentTaskSnapshotOptions } from "@multica/core/agents";
import { chatSessionsOptions } from "@multica/core/chat/queries";
import { runtimeProfileListOptions } from "@multica/core/runtimes";
import { qoderKey } from "@multica/core/runtimes/qoder";
import { runtimeListOptions, teamQuotaOptions } from "@multica/core/runtimes/queries";
import { agentListOptions, memberListOptions } from "@multica/core/workspace/queries";
import common from "../../locales/en/common.json";
import layout from "../../locales/en/layout.json";
import runtimes from "../../locales/en/runtimes.json";
import { RuntimesPage } from "./runtimes-page";

const requests = vi.hoisted(() => ({ summary: vi.fn(), usage: vi.fn() }));
vi.mock("@multica/core/api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/api")>()),
  api: { getTeamQuota: requests.summary, getTeamQuotaUsage: requests.usage },
}));
vi.mock("@multica/core/config", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/config")>()),
  useFeatureEnabled: vi.fn(),
}));
vi.mock("@multica/core/auth", () => ({
  useAuthStore: (select: (state: unknown) => unknown) =>
    select({ isLoading: false, user: { id: "u" } }),
}));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws" }));
vi.mock("@multica/core/paths", () => ({
  useWorkspacePaths: () => ({ runtimeDetail: (id: string) => `/runtimes/${id}` }),
  useRequiredWorkspaceSlug: () => "workspace",
}));
vi.mock("@multica/core/realtime", () => ({ useWSEvent: () => {} }));
vi.mock("../../navigation", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../navigation")>()),
  useNavigation: () => ({ push: vi.fn() }),
  useIntentNavigate: () => vi.fn(),
  useRowLink: () => () => ({}),
}));

function renderPage(props = {}) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  });
  client.setQueryData(runtimeListOptions("ws").queryKey, []);
  client.setQueryData(runtimeProfileListOptions("ws").queryKey, []);
  client.setQueryData(agentListOptions("ws").queryKey, []);
  client.setQueryData(memberListOptions("ws").queryKey, []);
  client.setQueryData(agentTaskSnapshotOptions("ws").queryKey, []);
  client.setQueryData(chatSessionsOptions("ws").queryKey, []);
  client.setQueryData(qoderKey("ws"), null);
  render(
    <QueryClientProvider client={client}>
      <I18nProvider locale="en" resources={{ en: { common, layout, runtimes } }}>
        <RuntimesPage {...props} />
      </I18nProvider>
    </QueryClientProvider>,
  );
  return client;
}

function summary(canViewUsage = false) {
  const date = (offset: number) => new Date(Date.now() + offset).toISOString();
  const base = {
    group: "", kind: "session", state: "available", remaining_percent: 48,
    observed_at: date(-1000), expires_at: date(10000),
  };
  return {
    can_view_usage: canViewUsage,
    subscriptions: [{
      alias: "Shared", provider: "claude",
      windows: [
        { ...base, resets_at: date(5000) },
        { ...base, kind: "weekly", remaining_percent: 72 },
        { ...base, group: "A", kind: "weekly_opus", state: "not_started" },
        { ...base, group: "B", kind: "weekly_sonnet", state: "exhausted" },
        { ...base, group: "C", state: "unknown" },
        { ...base, group: "D", remaining_percent: undefined },
        { ...base, group: "E", expires_at: date(-100) },
        { ...base, group: "F", resets_at: date(-100) },
      ],
    }],
  };
}

afterEach(() => {
  vi.useRealTimers();
  vi.resetAllMocks();
});

describe("team quota on the runtimes page", () => {
  it.each([{}, { hasLocalMachine: true }])("keeps default clients off even with the flag enabled: %j", (props) => {
    vi.mocked(useFeatureEnabled).mockReturnValue(true);
    renderPage(props);
    expect(requests.summary).not.toHaveBeenCalled();
    expect(requests.usage).not.toHaveBeenCalled();
  });

  it("defaults to off for web clients with no server flag", () => {
    vi.mocked(useFeatureEnabled).mockImplementation((_, fallback) => fallback ?? false);
    renderPage({ showTeamQuota: true });
    expect(useFeatureEnabled).toHaveBeenCalledWith("team_quota", false);
    expect(requests.summary).not.toHaveBeenCalled();
    expect(requests.usage).not.toHaveBeenCalled();
  });

  it("shows only fresh readings to members without visible machines", async () => {
    vi.mocked(useFeatureEnabled).mockReturnValue(true);
    requests.summary.mockResolvedValue(summary());
    renderPage({ showTeamQuota: true });
    expect(await screen.findByText("Shared")).toBeInTheDocument();
    expect(screen.getByText("General · Session")).toBeInTheDocument();
    expect(screen.getByText("A · Weekly · Opus")).toBeInTheDocument();
    expect(screen.getByText("Not started")).toBeInTheDocument();
    expect(screen.getByText("Limit reached")).toBeInTheDocument();
    expect(screen.getAllByText("Unknown")).toHaveLength(4);
    expect(screen.getAllByText(/Remaining/)).toHaveLength(2);
    expect(requests.usage).not.toHaveBeenCalled();
  });

  it("removes values at reset and expiry without a refetch", async () => {
    vi.useFakeTimers();
    vi.mocked(useFeatureEnabled).mockReturnValue(true);
    requests.summary.mockResolvedValue(summary());
    renderPage({ showTeamQuota: true });
    await act(() => vi.advanceTimersByTimeAsync(10));
    expect(screen.getByText("Remaining 48%")).toBeInTheDocument();
    await act(() => vi.advanceTimersByTimeAsync(4990));
    expect(screen.queryByText("Remaining 48%")).toBeNull();
    expect(screen.getByText("Remaining 72%")).toBeInTheDocument();
    await act(() => vi.advanceTimersByTimeAsync(5000));
    expect(screen.queryByText(/Remaining/)).toBeNull();
  });

  it("separates unattended usage and hides cached usage when permission is lost", async () => {
    vi.mocked(useFeatureEnabled).mockReturnValue(true);
    requests.summary.mockResolvedValue(summary(true));
    const row = { agent_id: "a", agent_name: "Writer", input_tokens: 18, output_tokens: 7 };
    requests.usage.mockResolvedValue({
      usage: [{ ...row, user_id: "u", user_name: "Lee" }, { ...row, input_tokens: 3 }, { ...row, attribution: "unattributed" }],
    });
    const client = renderPage({ showTeamQuota: true });
    const table = await screen.findByRole("table", { name: "Token usage · Last 30 days" });
    expect(within(table).getByRole("row", { name: "Lee Writer 18 7" })).toBeInTheDocument();
    expect(within(table).getByRole("row", { name: "No initiator Writer 3 7" })).toBeInTheDocument();
    expect(within(table).getByRole("row", { name: "Unattributed Writer 18 7" })).toBeInTheDocument();
    expect(requests.summary).toHaveBeenCalledWith("ws");
    expect(requests.usage).toHaveBeenCalledWith("ws");
    act(() => {
      client.setQueryData(teamQuotaOptions("ws", "u").queryKey, {
        subscriptions: [],
        can_view_usage: false,
      });
    });
    await waitFor(() => expect(table).not.toBeInTheDocument());
  });
});
