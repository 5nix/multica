// @vitest-environment jsdom

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, screen, waitFor } from "@testing-library/react";
import { workspaceKeys } from "@multica/core/workspace/queries";
import { ApiError } from "@multica/core/api";
import type { AgentActivity } from "@multica/core/agents";
import { configStore } from "@multica/core/config";
import { COMPOSIO_MCP_APPS_FLAG } from "@multica/core/feature-flags";
import type { Agent, AgentRuntime, MemberWithUser } from "@multica/core/types";
import { renderWithI18n } from "../../test/i18n";

const pickers = vi.hoisted(() => ({
  runtime: null as null | {
    runtimes: AgentRuntime[];
    canEdit?: boolean;
    onChange: (id: string) => void;
  },
  model: null as null | { canEdit?: boolean; onChange: (model: string) => void },
}));
const activityRef = vi.hoisted(() => ({
  current: new Map<string, unknown>(),
}));
const mockInitiateListModels = vi.hoisted(() => vi.fn());
const appsApi = vi.hoisted(() => ({
  listAgentApps: vi.fn(),
  getAppsOverview: vi.fn(),
  listAppCatalog: vi.fn(),
}));

const fallback = vi.hoisted(() => ({
  getTeamTemplate: vi.fn(),
  setTeamTemplate: vi.fn(),
  getTeamFallback: vi.fn(),
  updateTeamFallback: vi.fn(),
  desktop: vi.fn(() => false),
}));
vi.mock("../../platform/local-directory", () => ({ isDesktopShell: fallback.desktop }));
vi.mock("@multica/core/api", async (importOriginal) => ({
  ApiError: (await importOriginal<typeof import("@multica/core/api")>()).ApiError,
  api: {
    initiateListModels: (...args: unknown[]) => mockInitiateListModels(...args),
    getListModelsResult: vi.fn(),
    ...appsApi,
    ...fallback,
  },
}));
vi.mock("@multica/core/hooks", () => ({
  useWorkspaceId: () => "workspace-1",
}));
vi.mock("@multica/core/agents", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/agents")>()),
  useWorkspaceActivityMap: () => ({ byAgent: activityRef.current, loading: false }),
}));
vi.mock("../../common/actor-avatar", () => ({
  ActorAvatar: () => <span data-testid="avatar" />,
}));
vi.mock("./agent-presence-indicator", () => ({
  AgentPresenceIndicator: () => <span>presence</span>,
}));
vi.mock("./inspector/runtime-picker", () => ({
  RuntimePicker: (props: NonNullable<typeof pickers.runtime>) => {
    pickers.runtime = props;
    return <div data-testid="runtime-picker" />;
  },
}));
vi.mock("./inspector/model-picker", () => ({
  ModelPicker: (props: NonNullable<typeof pickers.model>) => {
    pickers.model = props;
    return <div data-testid="model-picker" />;
  },
}));

import { AgentPropertiesPanel } from "./agent-properties-panel";

function runtime(id: string, provider: string): AgentRuntime {
  return {
    id,
    workspace_id: "workspace-1",
    daemon_id: null,
    name: id,
    runtime_mode: provider === "qoder_cloud" ? "cloud" : "local",
    provider,
    launch_header: "",
    status: "online",
    device_info: "",
    metadata: {},
    owner_id: "user-1",
    visibility: "public",
    last_seen_at: null,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
  };
}

const claude = runtime("rt-claude", "claude");
const qoder = runtime("rt-qoder", "qoder_cloud");

const owner = { user_id: "user-2", name: "Ada" } as MemberWithUser;

function agentOn(bound: AgentRuntime, over: Partial<Agent> = {}): Agent {
  return {
    id: "agent-1",
    workspace_id: "workspace-1",
    name: "Lambda",
    description: "",
    runtime_id: bound.id,
    runtime_config: {},
    model: "",
    permission_mode: "public_to",
    invocation_targets: [{ target_type: "workspace", target_id: null }],
    created_at: "2026-05-28T00:00:00Z",
    ...over,
  } as Agent;
}

function renderPanel(
  bound: AgentRuntime,
  {
    agent = agentOn(bound),
    canEdit = true,
    userId = "user-1",
    role = "member",
    client = new QueryClient({ defaultOptions: { queries: { retry: false } } }),
  }: { agent?: Agent; role?: MemberWithUser["role"]; canEdit?: boolean; userId?: string; client?: QueryClient } = {},
) {
  const onUpdate = vi.fn(async () => {});
  const onEditAccess = vi.fn();
  const onOpenSettings = vi.fn();
  renderWithI18n(
    <QueryClientProvider
      client={client}
    >
      <AgentPropertiesPanel
        agent={agent}
        runtime={bound}
        runtimes={[claude, qoder]}
        presence={null}
        owner={owner}
        members={[owner, { ...owner, user_id: userId, workspace_id: "workspace-1", role }]}
        currentUserId={userId}
        canEdit={canEdit}
        onUpdate={onUpdate}
        onEditAccess={onEditAccess}
        onOpenSettings={onOpenSettings}
      />
    </QueryClientProvider>,
  );
  return { onUpdate, onEditAccess, onOpenSettings, client };
}

function activityToday(total: number, completed: number, failed: number): AgentActivity {
  const buckets = Array.from({ length: 30 }, () => ({
    total: 0,
    failed: 0,
    completed: 0,
    cancelled: 0,
  }));
  buckets[29] = { total, failed, completed, cancelled: total - completed - failed };
  return { buckets, daysSinceCreated: 30 };
}

beforeEach(() => {
  pickers.runtime = null;
  pickers.model = null;
  activityRef.current = new Map();
  mockInitiateListModels.mockReset();
  fallback.getTeamTemplate.mockReset();
  fallback.setTeamTemplate.mockReset();
  fallback.getTeamFallback.mockReset();
  fallback.updateTeamFallback.mockReset();
  fallback.desktop.mockReturnValue(false);
  configStore.getState().setFeatureFlags({ [COMPOSIO_MCP_APPS_FLAG]: false });
});
afterEach(cleanup);

describe("AgentPropertiesPanel", () => {
  it("lists the agent's properties", () => {
    renderPanel(claude);

    for (const label of [
      "Properties",
      "Status",
      "Owner",
      "Runtime",
      "CLI",
      "Model",
      "Access",
      "Runs (7d)",
      "Created",
    ]) {
      expect(screen.getByText(label)).toBeInTheDocument();
    }
    expect(screen.getByText("Ada")).toBeInTheDocument();
    expect(screen.getByText("Claude")).toBeInTheDocument();
  });

  it("changes the runtime and clears the runtime-native model settings with it", () => {
    const { onUpdate } = renderPanel(claude);

    expect(pickers.runtime?.canEdit).toBe(true);
    pickers.runtime?.onChange("rt-other");
    expect(onUpdate).toHaveBeenCalledWith("agent-1", {
      runtime_id: "rt-other",
      model: "",
      thinking_level: "",
      service_tier: "",
    });
  });

  it("changes the model in place", () => {
    const { onUpdate } = renderPanel(claude);

    expect(pickers.model?.canEdit).toBe(true);
    pickers.model?.onChange("sonnet");
    expect(onUpdate).toHaveBeenCalledWith(
      "agent-1",
      expect.objectContaining({ model: "sonnet" }),
    );
  });

  it("keeps runtime and model read-only for someone who cannot edit", () => {
    renderPanel(claude, { canEdit: false });

    expect(pickers.runtime?.canEdit).toBe(false);
    expect(pickers.model?.canEdit).toBe(false);
  });

  it("does not offer the Qoder runtime to other agents", () => {
    renderPanel(claude);

    expect(pickers.runtime?.runtimes.map((r) => r.id)).toEqual(["rt-claude"]);
  });

  it("locks the runtime and shows the Qoder agent instead of a model on Qoder", () => {
    renderPanel(qoder, {
      agent: agentOn(qoder, { runtime_config: { qoder_agent_id: "qa-42" } }),
    });

    expect(pickers.runtime?.canEdit).toBe(false);
    expect(pickers.model).toBeNull();
    expect(screen.queryByText("Model")).not.toBeInTheDocument();
    expect(screen.getByText("Remote agent")).toBeInTheDocument();
    expect(screen.getByText("qa-42")).toBeInTheDocument();
    expect(mockInitiateListModels).not.toHaveBeenCalled();
  });

  it("opens the access form from the Access value", () => {
    const { onEditAccess } = renderPanel(claude, {
      agent: agentOn(claude, { permission_mode: "private", invocation_targets: [] }),
    });

    fireEvent.click(screen.getByRole("button", { name: /^Access: .+\. Change access$/ }));
    expect(onEditAccess).toHaveBeenCalledTimes(1);
  });

  it("opens the full settings from All settings", () => {
    const { onOpenSettings } = renderPanel(claude);

    fireEvent.click(screen.getByRole("button", { name: "All settings" }));
    expect(onOpenSettings).toHaveBeenCalledTimes(1);
  });

  it("counts the last 7 days of runs with their success rate", () => {
    activityRef.current = new Map([["agent-1", activityToday(4, 3, 1)]]);
    renderPanel(claude);

    expect(screen.getByText("4")).toBeInTheDocument();
    expect(screen.getByText("75% success")).toBeInTheDocument();
  });

  it("shows no success rate before the agent has run", () => {
    renderPanel(claude);

    expect(screen.getByText("0")).toBeInTheDocument();
    expect(screen.queryByText(/% success/)).not.toBeInTheDocument();
  });
});

describe("AgentPropertiesPanel Apps line", () => {
  const account = (slug: string, status = "active") => ({
    id: `c-${slug}`,
    toolkit_slug: slug,
    status,
    connected_at: "",
    last_used_at: null,
  });

  function withApps(scopes: Record<string, "team" | "personal">, personal: ReturnType<typeof account>[]) {
    configStore.getState().setFeatureFlags({ [COMPOSIO_MCP_APPS_FLAG]: true });
    appsApi.listAgentApps.mockResolvedValue({
      apps: Object.entries(scopes).map(([toolkit_slug, account_scope]) => ({
        agent_id: "agent-1",
        toolkit_slug,
        account_scope,
        level: "write",
      })),
    });
    appsApi.getAppsOverview.mockResolvedValue({
      catalog_mode: "all",
      can_manage: false,
      team: [],
      personal,
      agent_apps: [],
    });
    appsApi.listAppCatalog.mockResolvedValue({ catalog_mode: "all", apps: [] });
  }

  it("is absent while Connected Apps is off", () => {
    renderPanel(claude);

    expect(screen.queryByText("Apps")).not.toBeInTheDocument();
    expect(appsApi.listAgentApps).not.toHaveBeenCalled();
  });

  it("leads with the apps that still need the viewer's account", async () => {
    withApps(
      { gmail: "personal", googlecalendar: "personal", notion: "personal", posthog: "team" },
      [account("gmail"), account("notion", "expired")],
    );
    renderPanel(claude);

    expect(
      await screen.findByRole("button", { name: "Apps: 2 need your account. Show apps" }),
    ).toHaveClass("text-warning");
  });

  it("counts the apps when the viewer has every account they need", async () => {
    withApps({ gmail: "personal", posthog: "team" }, [account("gmail")]);
    renderPanel(claude);

    expect(await screen.findByText("2 apps")).toBeInTheDocument();
  });

  it("reads None without apps and scrolls to the Apps section", async () => {
    withApps({}, []);
    const section = document.createElement("div");
    section.id = "agent-apps-agent-1";
    section.tabIndex = -1;
    section.scrollIntoView = vi.fn();
    document.body.append(section);
    renderPanel(claude);

    fireEvent.click(await screen.findByRole("button", { name: "Apps: None. Show apps" }));
    expect(section.scrollIntoView).toHaveBeenCalled();
    expect(section).toHaveFocus();
    section.remove();
  });

  it("is not offered on a Qoder runtime", () => {
    withApps({ gmail: "personal" }, []);
    renderPanel(qoder);

    expect(screen.queryByText("Apps")).not.toBeInTheDocument();
  });
});

describe("team fallback in the properties panel", () => {
  const first = { runtime_id: claude.id, model: "", thinking_level: "" };
  const second = { ...first, model: "second" };
  const third = { ...first, model: "third" };
  const single = { version: 1, rows: [first] };
  const multiple = { version: 2, rows: [first, second, third] };
  const enable = () => configStore.getState().setFeatureFlags({ team_fallback: true });
  const button = (name: string) => screen.getByRole("button", { name });

  it.each(["disabled", "desktop", "read-only", "qoder"])("keeps native fields for %s", (mode) => {
    if (mode !== "disabled") enable();
    fallback.desktop.mockReturnValue(mode === "desktop");
    renderPanel(mode === "qoder" ? qoder : claude, { canEdit: mode !== "read-only" });
    expect(screen.getByText("Runtime")).toBeInTheDocument();
    expect(fallback.getTeamFallback).not.toHaveBeenCalled();
  });

  it("keeps native single edits and saves additions, edits, order and removal with pinned versions", async () => {
    enable();
    fallback.getTeamFallback.mockResolvedValue(single);
    fallback.updateTeamFallback.mockResolvedValueOnce(multiple)
      .mockResolvedValueOnce({ version: 3, rows: [first, third, second] })
      .mockResolvedValueOnce({ version: 4, rows: [first] });
    const { onUpdate } = renderPanel(claude);
    await screen.findByText("Runtime");
    expect(fallback.getTeamFallback).toHaveBeenCalledWith("workspace-1", "agent-1");
    pickers.model?.onChange("native");
    expect(onUpdate).toHaveBeenCalledTimes(1);
    fireEvent.click(button("Add fallback"));
    expect(screen.queryByText("Runtime")).toBeNull();
    act(() => pickers.model?.onChange("second"));
    fireEvent.click(button("Add fallback"));
    act(() => pickers.model?.onChange("third"));
    fireEvent.click(button("Save"));
    await waitFor(() => expect(fallback.updateTeamFallback).toHaveBeenCalledWith(
      "workspace-1", "agent-1", { version: 1, rows: multiple.rows },
    ));
    const move = await screen.findByRole("button", { name: /^Move row 3/ });
    fireEvent.keyDown(move, { key: "ArrowUp" });
    fireEvent.click(button("Save"));
    await waitFor(() => expect(fallback.updateTeamFallback).toHaveBeenLastCalledWith(
      "workspace-1", "agent-1", { version: 2, rows: [first, third, second] },
    ));
    fireEvent.click(await screen.findByRole("button", { name: "Remove row 3" }));
    fireEvent.click(button("Remove row 2"));
    fireEvent.click(button("Save"));
    await screen.findByText("Runtime");
    expect(fallback.updateTeamFallback).toHaveBeenLastCalledWith(
      "workspace-1", "agent-1", { version: 3, rows: [first] },
    );
    expect(onUpdate).toHaveBeenCalledTimes(1);
  });

  it.each([single, multiple])("can explicitly remove hidden rows without editing version $version", async (snapshot) => {
    enable();
    fallback.getTeamFallback.mockResolvedValue({ ...snapshot, unavailable_rows: 2 });
    fallback.updateTeamFallback.mockResolvedValue({ ...snapshot, version: 3 });
    const { onUpdate } = renderPanel(claude);
    await screen.findByText(/Saving will remove.*unavailable.*2/);
    expect(screen.queryByText("Runtime")).toBeNull();
    expect(fallback.updateTeamFallback).not.toHaveBeenCalled();
    fireEvent.click(button("Save"));
    await waitFor(() => expect(screen.queryByText(/Saving will remove/)).toBeNull());
    expect(fallback.updateTeamFallback).toHaveBeenCalledWith("workspace-1", "agent-1", snapshot);
    expect(onUpdate).not.toHaveBeenCalled();
  });

  it("pins an unedited cleanup until the user reloads after a conflict", async () => {
    enable();
    fallback.getTeamFallback.mockResolvedValueOnce({ ...single, unavailable_rows: 1 })
      .mockResolvedValue({ ...single, version: 2 });
    fallback.updateTeamFallback.mockRejectedValue(new ApiError("conflict", 409, "Conflict"));
    renderPanel(claude);
    fireEvent.click(await screen.findByRole("button", { name: "Save" }));
    await screen.findByText(/Execution settings changed/);
    expect(screen.queryByText("Runtime")).toBeNull();
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    fireEvent.click(button("Load latest"));
    await screen.findByText("Runtime");
    expect(fallback.updateTeamFallback).toHaveBeenCalledTimes(1);
  });

  it("refetches on conflict and requires discarding the stale draft before further saves", async () => {
    enable();
    fallback.getTeamFallback.mockResolvedValueOnce(multiple).mockResolvedValue({ ...single, version: 3 });
    fallback.updateTeamFallback.mockRejectedValue(new ApiError("conflict", 409, "Conflict"));
    renderPanel(claude);
    fireEvent.click(await screen.findByRole("button", { name: "Remove row 3" }));
    fireEvent.click(button("Save"));
    await screen.findByText(/Execution settings changed/);
    expect(fallback.getTeamFallback).toHaveBeenCalledTimes(2);
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    fireEvent.click(button("Load latest"));
    await screen.findByText("Runtime");
    expect(fallback.updateTeamFallback).toHaveBeenCalledTimes(1);
  });

  it("never rebases a draft onto a newer background snapshot", async () => {
    enable();
    fallback.getTeamFallback.mockResolvedValueOnce(multiple).mockResolvedValue({ ...single, version: 3 });
    const { client } = renderPanel(claude);
    fireEvent.click(await screen.findByRole("button", { name: "Remove row 3" }));
    await act(() => client.invalidateQueries({ queryKey: workspaceKeys.agents("workspace-1") }));
    await screen.findByText(/Execution settings changed/);
    await waitFor(() => expect(screen.getAllByTestId("runtime-picker")).toHaveLength(2));
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    expect(fallback.updateTeamFallback).not.toHaveBeenCalled();
  });

  it("keeps errors retryable and scopes snapshots by user", async () => {
    enable();
    fallback.getTeamFallback.mockRejectedValueOnce(new Error()).mockResolvedValueOnce(multiple)
      .mockResolvedValue(single);
    fallback.updateTeamFallback.mockRejectedValue(new Error());
    const { client } = renderPanel(claude);
    fireEvent.click(await screen.findByRole("button", { name: "Load latest" }));
    fireEvent.click(await screen.findByRole("button", { name: "Remove row 3" }));
    fireEvent.click(button("Save"));
    await screen.findByText(/Could not save/);
    expect(button("Save")).toBeEnabled();
    cleanup();
    renderPanel(claude, { userId: "user-2", client });
    expect(screen.queryByTestId("runtime-picker")).toBeNull();
    await screen.findByText("Runtime");
  });
});

describe("shared agent template review", () => {
  const review = "Review template";
  const snapshot = {
    version: 3, approved: false, eligible: true, fingerprint: "digest",
    instructions: "<img src=x>\n**exact text**",
    rows: [
      { runtime_id: "node", runtime_name: "Server runtime", model: "Server model", thinking_level: "high" },
      { runtime_id: "backup", runtime_name: "Backup runtime", model: "Backup model", thinking_level: "low" },
    ],
  };

  it.each(["off", "desktop", "member", "guest", "private", "wrong workspace"])("hides review for %s", (reason) => {
    if (reason !== "off") configStore.getState().setFeatureFlags({ team_templates: true });
    fallback.desktop.mockReturnValue(reason === "desktop");
    renderPanel(claude, {
      role: reason === "member" || reason === "guest" ? reason : "admin",
      agent: agentOn(claude, {
        permission_mode: reason === "private" ? "private" : "public_to",
        workspace_id: reason === "wrong workspace" ? "other" : "workspace-1",
      }),
    });
    expect(screen.queryByText(review)).toBeNull();
    expect(fallback.getTeamTemplate).not.toHaveBeenCalled();
  });

  it("approves only the displayed server snapshot and stops on conflict", async () => {
    configStore.getState().setFeatureFlags({ team_templates: true });
    fallback.getTeamTemplate.mockResolvedValue(snapshot);
    fallback.setTeamTemplate.mockRejectedValue(new ApiError("private", 409, "Conflict"));
    renderPanel(claude, { role: "admin", canEdit: false, agent: agentOn(claude, { instructions: "draft" }) });
    expect(fallback.getTeamTemplate).not.toHaveBeenCalled();
    fireEvent.click(screen.getByText(review));
    expect((await screen.findByText(/exact text/)).textContent).toBe(snapshot.instructions);
    expect(screen.queryByText("draft")).toBeNull();
    const rows = screen.getAllByRole("row");
    expect(rows[1]).toHaveTextContent(/Server runtime.*Server model.*high/);
    expect(rows[2]).toHaveTextContent(/Backup runtime.*Backup model.*low/);
    expect(fallback.setTeamTemplate).not.toHaveBeenCalled();
    fireEvent.click(screen.getByText("Approve template"));
    await screen.findByRole("alert");
    expect(fallback.setTeamTemplate).toHaveBeenCalledWith("workspace-1", "agent-1", {
      version: 3, expected_user_id: "user-1", approved: true, fingerprint: "digest",
    });
    expect(fallback.setTeamTemplate).toHaveBeenCalledTimes(1);
    expect(fallback.getTeamTemplate).toHaveBeenCalledTimes(1);
    expect(screen.queryByText("Approve template")).toBeNull();
    expect(screen.queryByText("private")).toBeNull();
    fallback.getTeamTemplate.mockResolvedValue({ ...snapshot, approved: true, version: 4 });
    fireEvent.click(screen.getByText("Load latest"));
    await screen.findByText("Approved");
    expect(screen.queryByText("Approve template")).toBeNull();
    expect(fallback.setTeamTemplate).toHaveBeenCalledTimes(1);
  });

  it("does not fetch as the previous reviewer when a pending decision settles after switching accounts", async () => {
    configStore.getState().setFeatureFlags({ team_templates: true });
    const decision = Promise.withResolvers<void>();
    fallback.getTeamTemplate.mockResolvedValue(snapshot);
    fallback.setTeamTemplate.mockReturnValue(decision.promise);
    const { client } = renderPanel(claude, { role: "admin" });
    fireEvent.click(screen.getByText(review));
    const approve = await screen.findByText("Approve template");
    fireEvent.click(approve);
    await waitFor(() => expect(approve).toBeDisabled());
    fireEvent.click(approve);
    cleanup();
    renderPanel(claude, { role: "owner", userId: "user-3", client });
    await act(async () => {
      decision.resolve();
      await decision.promise;
    });
    expect(fallback.setTeamTemplate).toHaveBeenCalledTimes(1);
    expect(fallback.getTeamTemplate).toHaveBeenCalledTimes(1);
    expect(screen.queryByText(/exact text/)).toBeNull();
    fallback.getTeamTemplate.mockResolvedValue({ ...snapshot, instructions: "new account" });
    fireEvent.click(screen.getByText(review));
    await screen.findByText("new account");
    expect(screen.queryByText(/exact text/)).toBeNull();
  });

  it("cancels the snapshot when the feature is disabled", async () => {
    configStore.getState().setFeatureFlags({ team_templates: true });
    fallback.getTeamTemplate.mockReturnValue(new Promise(() => {}));
    renderPanel(claude, { role: "owner" });
    fireEvent.click(screen.getByText(review));
    await waitFor(() => expect(fallback.getTeamTemplate).toHaveBeenCalledTimes(1));
    const signal = fallback.getTeamTemplate.mock.calls[0]?.[2];
    act(() => configStore.getState().setFeatureFlags({ team_templates: false }));
    expect(signal.aborted).toBe(true);
    expect(screen.queryByText(review)).toBeNull();
  });

  it("lets an owner withdraw an old approval after eligibility is lost", async () => {
    configStore.getState().setFeatureFlags({ team_templates: true });
    fallback.getTeamTemplate.mockResolvedValue({ eligible: false, version: 5, approved: false });
    fallback.setTeamTemplate.mockResolvedValue(undefined);
    renderPanel(claude, { role: "owner" });
    fireEvent.click(screen.getByText(review));
    fireEvent.click(await screen.findByText("Withdraw approval"));
    await waitFor(() => expect(fallback.setTeamTemplate).toHaveBeenCalledWith("workspace-1", "agent-1", {
      version: 5, expected_user_id: "user-1", approved: false,
    }));
    await screen.findByText("Approval withdrawn");
    expect(screen.queryByText("Withdraw approval")).toBeNull();
    expect(screen.queryByText("Approve template")).toBeNull();
  });
});
