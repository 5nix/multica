// @vitest-environment jsdom
import { act, cleanup, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, expect, it, vi } from "vitest";
import { api } from "@multica/core/api";
import { useOptionalWS } from "@multica/core/realtime";
import { useFeatureEnabled } from "@multica/core/config";
import { renderWithI18n } from "../../test/i18n";
import { TeamFallbackTrace } from "./team-fallback-trace";

vi.mock("@multica/core/realtime", () => ({ useOptionalWS: vi.fn(() => null) }));
vi.mock("@multica/core/config", () => ({ useFeatureEnabled: vi.fn(() => true) }));
vi.mock("@multica/core/api", () => ({ api: { getTeamFallbackTrace: vi.fn() } }));

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.mocked(useOptionalWS).mockReturnValue(null);
  vi.mocked(api.getTeamFallbackTrace).mockReset();
});

function details(client: QueryClient, userId: string, wsId = "ws", status: "queued" | "deferred" = "queued") {
  return (
    <QueryClientProvider client={client}>
      <TeamFallbackTrace wsId={wsId} userId={userId} task={{ id: "run", status }}>
        <span>Native</span>
      </TeamFallbackTrace>
    </QueryClientProvider>
  );
}

it("keeps native details without fetching the trace when fallback is disabled", () => {
  vi.mocked(useFeatureEnabled).mockReturnValueOnce(false);
  renderWithI18n(details(new QueryClient(), "member"));
  expect(screen.getByText("Native")).toBeInTheDocument();
  expect(api.getTeamFallbackTrace).not.toHaveBeenCalled();
});

it("drops prior details across users and workspaces and preserves ordinary runs", async () => {
  const client = new QueryClient();
  vi.mocked(api.getTeamFallbackTrace)
    .mockResolvedValueOnce({ attempts: [{ attempt: 1, status: "running", waiting: false,
      selection: { row: 1, name: "Private", model: "test-model", thinking_level: "" } }] })
    .mockResolvedValueOnce({ attempts: [{ attempt: 1, status: "running", waiting: false }] })
    .mockResolvedValueOnce({ attempts: [] });
  const view = renderWithI18n(details(client, "first"));
  expect(await screen.findByText(/Private/)).toBeInTheDocument();
  view.rerender(details(client, "second"));
  expect(screen.queryByText(/Private/)).not.toBeInTheDocument();
  expect(await screen.findByText("Runtime details hidden")).toBeInTheDocument();
  view.rerender(details(client, "second", "other"));
  expect(screen.queryByText("Runtime details hidden")).not.toBeInTheDocument();
  expect(await screen.findByText("Native")).toBeInTheDocument();
});

it.each([
  ["en", "Waiting for an available runtime", "Provider sign-in expired", "Temporary service issue"],
  ["zh-Hans", "等待可用运行时", "提供方登录已过期", "服务暂时异常"],
  ["zh-Hant", "等待可用的執行時", "提供者登入已過期", "服務暫時異常"],
  ["ko", "사용 가능한 런타임 대기 중", "제공업체 로그인 만료", "일시적인 서비스 오류"],
  ["ja", "利用可能なランタイムを待機中", "プロバイダーのログイン期限切れ", "一時的なサービス障害"],
  ["fr", "En attente d’un runtime disponible", "Session du fournisseur expirée", "Problème temporaire du service"],
  ["es", "Esperando un runtime disponible", "Sesión del proveedor caducada", "Problema temporal del servicio"],
  ["ru", "Ожидание доступной среды выполнения", "Срок действия сеанса у провайдера истёк", "Временный сбой сервиса"],
  ["pt-BR", "Aguardando um runtime disponível", "Sessão do provedor expirada", "Problema temporário no serviço"],
] as const)("localizes waiting and prior failures in %s", async (locale, label, login, transient) => {
  const selection = { row: 1, name: "Node", model: "", thinking_level: "" };
  vi.mocked(api.getTeamFallbackTrace).mockResolvedValue({
    attempts: [
      { attempt: 3, status: "queued", waiting: true },
      { attempt: 2, status: "failed", waiting: false, selection, reason: "login_expired" },
      { attempt: 1, status: "failed", waiting: false, selection, reason: "transient" },
    ],
  });
  renderWithI18n(details(new QueryClient(), "viewer"), { locale });
  expect((await screen.findByText(label)).closest("li")).not.toHaveTextContent("Node");
  expect(screen.getByText(login)).toBeInTheDocument();
  expect(screen.getByText(transient)).toBeInTheDocument();
  expect(screen.queryByText("Native")).not.toBeInTheDocument();
});

it("shows only the visible failed attempt's reason once", async () => {
  const selection = { row: 1, name: "Node", model: "", thinking_level: "" };
  vi.mocked(api.getTeamFallbackTrace).mockResolvedValue({
    attempts: [
      { attempt: 4, status: "queued", waiting: true, reason: "quota" },
      { attempt: 3, status: "failed", waiting: false, reason: "offline" },
      { attempt: 2, status: "deferred", waiting: false, selection, reason: "transient" },
      { attempt: 1, status: "failed", waiting: false, selection, reason: "transient" },
    ],
  });
  renderWithI18n(details(new QueryClient(), "viewer"));
  expect(await screen.findByText("Waiting for an available runtime")).toBeInTheDocument();
  expect(screen.getByText("Temporary service issue").closest("li")).toHaveTextContent("Attempt 1");
  expect(screen.queryByText(/quota exhausted|Daemon offline/)).not.toBeInTheDocument();
});

it.each(["queued", "deferred"] as const)("refreshes a %s attempt until it starts", async (status) => {
  vi.useFakeTimers();
  const client = new QueryClient();
  vi.mocked(api.getTeamFallbackTrace)
    .mockResolvedValueOnce({ attempts: [{ attempt: 2, status, waiting: true }] })
    .mockResolvedValueOnce({
      attempts: [{
        attempt: 2, status: "running", waiting: false,
        selection: { row: 2, name: "Backup", model: "next", thinking_level: "" },
      }],
    });
  renderWithI18n(details(client, "member", "ws", status));
  await act(async () => { await vi.advanceTimersByTimeAsync(10); });
  expect(screen.getByText("Waiting for an available runtime")).toBeInTheDocument();
  await act(async () => { await vi.advanceTimersByTimeAsync(15_000); });
  expect(screen.getByText(/Backup/)).toBeInTheDocument();
  await act(async () => { await vi.advanceTimersByTimeAsync(30_000); });
  expect(api.getTeamFallbackTrace).toHaveBeenCalledTimes(2);
});

it("keeps the selected runtime visible until recovery and stops polling on close", async () => {
  vi.useFakeTimers();
  const selection = { row: 2, name: "Backup", model: "", thinking_level: "" };
  const queued = { attempt: 2, status: "queued", waiting: false, selection } as const;
  vi.mocked(api.getTeamFallbackTrace)
    .mockResolvedValueOnce({ attempts: [{ ...queued, waiting_for_upgrade: true }] })
    .mockResolvedValue({ attempts: [queued] });
  const view = renderWithI18n(details(new QueryClient(), "member"), { locale: "zh-Hans" });
  await act(async () => { await vi.advanceTimersByTimeAsync(10); });
  const hint = "请升级此运行时以恢复项目修改";
  expect(screen.getByText(hint).closest("li")).toHaveTextContent("Backup");
  await act(async () => { await vi.advanceTimersByTimeAsync(15_000); });
  expect(screen.queryByText(hint)).not.toBeInTheDocument();
  expect(screen.getByText(/Backup/)).toBeInTheDocument();
  view.unmount();
  await act(async () => { await vi.advanceTimersByTimeAsync(30_000); });
  expect(api.getTeamFallbackTrace).toHaveBeenCalledTimes(2);
});

it("hides upgrade hints for hidden, waiting and non-queued attempts", async () => {
  const selection = { row: 1, name: "Node", model: "", thinking_level: "" };
  vi.mocked(api.getTeamFallbackTrace).mockResolvedValue({
    attempts: [
      { attempt: 3, status: "queued", waiting: false, waiting_for_upgrade: true },
      { attempt: 2, status: "queued", waiting: true, selection, waiting_for_upgrade: true },
      { attempt: 1, status: "running", waiting: false, selection, waiting_for_upgrade: true },
    ],
  });
  renderWithI18n(details(new QueryClient(), "member"));
  expect(await screen.findByText("Runtime details hidden")).toBeInTheDocument();
  expect(screen.queryByText(/upgrade/i)).not.toBeInTheDocument();
});

function traceSocket() {
  const listeners = new Map<string, (payload: unknown) => void>();
  const subscribe = (event: string, handler: (payload: unknown) => void) => {
    listeners.set(event, handler);
    return () => { listeners.delete(event); };
  };
  vi.mocked(useOptionalWS).mockReturnValue({
    collabUrl: "",
    subscribe,
    onReconnect: (handler) => subscribe("reconnect", handler),
    subscribeStatus: () => () => {},
    getStatus: () => "connected",
  });
  return listeners;
}

it("refreshes an open trace only on its own lifecycle events and reconnects", async () => {
  const events = traceSocket();
  const selection = { row: 2, name: "Backup", model: "", thinking_level: "" };
  const attempt = { attempt: 2, waiting: false, selection };
  vi.mocked(api.getTeamFallbackTrace)
    .mockResolvedValueOnce({ attempts: [{ ...attempt, status: "running" }] })
    .mockResolvedValueOnce({ attempts: [{ ...attempt, status: "completed" }] })
    .mockResolvedValueOnce({ attempts: [{ attempt: 2, waiting: false, status: "completed" }] });
  const view = renderWithI18n(details(new QueryClient(), "member"));
  expect(await screen.findByText(/Backup/)).toBeInTheDocument();
  await act(async () => {
    events.get("task:completed")?.({ task_id: "other" });
    events.get("task:usage")?.({ task_id: "run" });
    events.get("task:progress")?.({ task_id: "run" });
  });
  expect(api.getTeamFallbackTrace).toHaveBeenCalledTimes(1);
  await act(async () => { events.get("task:completed")?.({ task_id: "run" }); });
  expect(await screen.findByText(/Attempt 2.*Completed/)).toBeInTheDocument();
  await act(async () => { events.get("reconnect")?.(undefined); });
  expect(await screen.findByText("Runtime details hidden")).toBeInTheDocument();
  expect(screen.queryByText(/Backup/)).not.toBeInTheDocument();
  expect(api.getTeamFallbackTrace).toHaveBeenCalledTimes(3);
  view.unmount();
  expect(events.size).toBe(0);
});

it("discards a first response started before reconnect", async () => {
  const events = traceSocket();
  const late = Promise.withResolvers<Awaited<ReturnType<typeof api.getTeamFallbackTrace>>>();
  vi.mocked(api.getTeamFallbackTrace)
    .mockReturnValueOnce(late.promise)
    .mockResolvedValueOnce({ attempts: [{ attempt: 1, status: "cancelled", waiting: false }] });
  renderWithI18n(details(new QueryClient(), "member"));
  expect(api.getTeamFallbackTrace).toHaveBeenCalledTimes(1);
  await act(async () => {
    events.get("reconnect")?.(undefined);
    late.resolve({ attempts: [] });
  });
  expect(await screen.findByText(/Attempt 1.*Cancelled/)).toBeInTheDocument();
  expect(screen.queryByText("Native")).not.toBeInTheDocument();
});
