// @vitest-environment jsdom

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { configStore } from "@multica/core/config";
import type {
  Agent,
  AgentRuntime,
  RuntimeModelListRequest,
} from "@multica/core/types";
import { renderWithI18n } from "../../test/i18n";

const updateTeamFallback = vi.hoisted(() => vi.fn());
const getTeamFallback = vi.hoisted(() => vi.fn());
const mockInitiateListModels = vi.hoisted(() => vi.fn());
const mockGetListModelsResult = vi.hoisted(() => vi.fn());

vi.mock("@multica/core/api", async (importOriginal) => ({
  ApiError: (await importOriginal<typeof import("@multica/core/api")>()).ApiError,
  api: {
    getTeamFallback,
    updateTeamFallback,
    initiateListModels: (...args: unknown[]) =>
      mockInitiateListModels(...args),
    getListModelsResult: (...args: unknown[]) =>
      mockGetListModelsResult(...args),
  },
}));

vi.mock("../../common/avatar-upload-control", () => ({
  AvatarUploadControl: () => <div data-testid="avatar-upload" />,
}));

vi.mock("../../runtimes/components/provider-logo", () => ({ ProviderLogo: () => null }));

import { AgentDetailInspector } from "./agent-detail-inspector";

const agent = {
  id: "agent-1",
  workspace_id: "workspace-1",
  name: "Lambda",
  description: "Test agent",
  runtime_id: "runtime-1",
} as Agent;

const privateRuntime = {
  id: "runtime-1",
  workspace_id: "workspace-1",
  daemon_id: "daemon-1",
  name: "Private runtime",
  runtime_mode: "local",
  provider: "codex",
  launch_header: "",
  status: "online",
  device_info: "Mac",
  metadata: {},
  owner_id: "user-2",
  visibility: "private",
  last_seen_at: null,
  created_at: "2026-01-01T00:00:00Z",
  updated_at: "2026-01-01T00:00:00Z",
} satisfies AgentRuntime;

const completedModelsRequest = {
  id: "request-1",
  runtime_id: privateRuntime.id,
  status: "completed",
  models: [],
  supported: true,
  created_at: "2026-01-01T00:00:00Z",
  updated_at: "2026-01-01T00:00:00Z",
} satisfies RuntimeModelListRequest;

let queryClient: QueryClient;

function renderInspector(currentUserId: string, runtimes: AgentRuntime[] = [privateRuntime]) {
  renderWithI18n(
    <QueryClientProvider client={queryClient}>
      <AgentDetailInspector
        agent={agent}
        runtime={privateRuntime}
        runtimes={runtimes}
        members={[]}
        currentUserId={currentUserId}
        canEdit
        onUpdate={vi.fn(async () => {})}
      />
    </QueryClientProvider>,
  );
}

describe("AgentDetailInspector runtime access", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mockInitiateListModels.mockResolvedValue(completedModelsRequest);
    mockGetListModelsResult.mockResolvedValue(completedModelsRequest);
    queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
  });

  afterEach(() => {
    cleanup();
    queryClient.clear();
    configStore.getState().setFeatureFlags({});
  });

  it("adds and saves the first fallback through General settings", async () => {
    configStore.getState().setFeatureFlags({ team_fallback: true });
    const primary = { runtime_id: privateRuntime.id, model: "", thinking_level: "" };
    const backup = { ...privateRuntime, id: "backup", provider: "claude", name: "Claude (host)" };
    const rows = [primary, { ...primary, runtime_id: backup.id, model: "alternate" }];
    getTeamFallback.mockResolvedValue({ version: 0, rows: [primary] });
    updateTeamFallback.mockResolvedValue({ version: 1, rows });
    mockInitiateListModels.mockResolvedValue({
      ...completedModelsRequest,
      models: [{ id: "alternate", label: "Alternate model" }],
    });
    renderInspector(privateRuntime.owner_id, [
      privateRuntime,
      { ...privateRuntime, id: "other", provider: "gemini", name: "Gemini (host)" },
      backup,
    ]);
    fireEvent.click(await screen.findByRole("button", { name: "Add fallback" }));
    const row = within(screen.getByRole("listitem"));
    fireEvent.click(row.getByRole("button", { name: /^Runtime/ }));
    fireEvent.click(await screen.findByRole("button", { name: /^Claude/ }));
    fireEvent.click(row.getByRole("button", { name: "Model · Default" }));
    fireEvent.click(await screen.findByText("Alternate model"));
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(updateTeamFallback).toHaveBeenCalledWith(
      agent.workspace_id, agent.id, { version: 0, rows },
    ));
    await waitFor(() => expect(screen.queryByRole("button", { name: "Save" })).toBeNull());
    expect(screen.getByRole("button", { name: "Model · alternate" })).toBeEnabled();
  });

  it("shows saved fallback rows alongside profile editing", async () => {
    configStore.getState().setFeatureFlags({ team_fallback: true });
    const row = { runtime_id: privateRuntime.id, model: "", thinking_level: "" };
    getTeamFallback.mockResolvedValue({ version: 2, rows: [row, { ...row, model: "other" }] });
    renderInspector(privateRuntime.owner_id);
    await waitFor(() => expect(getTeamFallback).toHaveBeenCalledWith("workspace-1", "agent-1"));
    expect(await screen.findByRole("button", { name: "Remove row 2" })).toBeEnabled();
    expect(screen.getByLabelText("Name")).toBeEnabled();
    expect(screen.getByLabelText("Description")).toBeEnabled();
  });

  it("does not discover models for another member's private runtime", async () => {
    renderInspector("admin-1");

    await act(async () => {
      await Promise.resolve();
    });

    expect(mockInitiateListModels).not.toHaveBeenCalled();
  });

  it("still discovers models for the private runtime owner", async () => {
    renderInspector(privateRuntime.owner_id);

    await waitFor(() => {
      expect(mockInitiateListModels).toHaveBeenCalledWith(privateRuntime.id, undefined, undefined);
    });
  });
});
