// @vitest-environment jsdom
import { cleanup, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, expect, it, vi } from "vitest";
import { api } from "@multica/core/api";
import { renderWithI18n } from "../../test/i18n";
import { TeamFallbackTrace } from "./team-fallback-trace";

vi.mock("@multica/core/config", () => ({ useFeatureEnabled: () => true }));
vi.mock("@multica/core/api", () => ({ api: { getTeamFallbackTrace: vi.fn() } }));

afterEach(() => {
  cleanup();
  vi.mocked(api.getTeamFallbackTrace).mockReset();
});

function details(client: QueryClient, userId: string, wsId = "ws") {
  return (
    <QueryClientProvider client={client}>
      <TeamFallbackTrace wsId={wsId} userId={userId} task={{ id: "run", status: "queued" }}>
        <span>Native</span>
      </TeamFallbackTrace>
    </QueryClientProvider>
  );
}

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
  ["en", "Waiting for an available runtime"],
  ["zh-Hans", "等待可用运行时"],
  ["zh-Hant", "等待可用的執行時"],
  ["ko", "사용 가능한 런타임 대기 중"],
  ["ja", "利用可能なランタイムを待機中"],
  ["fr", "En attente d’un runtime disponible"],
  ["es", "Esperando un runtime disponible"],
  ["ru", "Ожидание доступной среды выполнения"],
  ["pt-BR", "Aguardando um runtime disponível"],
] as const)("localizes waiting without a placeholder runtime in %s", async (locale, label) => {
  vi.mocked(api.getTeamFallbackTrace).mockResolvedValue({
    attempts: [{ attempt: 1, status: "queued", waiting: true }],
  });
  renderWithI18n(details(new QueryClient(), "viewer"), { locale });
  expect(await screen.findByText(label)).toBeInTheDocument();
  expect(screen.queryByText("Native")).not.toBeInTheDocument();
});
