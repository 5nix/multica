// @vitest-environment jsdom

import type { ReactNode } from "react";
import { cleanup, fireEvent, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { EMPTY_AGENT_DRAFT } from "@multica/core/agents";
import { renderWithI18n } from "../../test/i18n";
import type { FallbackEditorProps } from "../components/inspector/fallback-editor";
import { ManualCreateAgentPage } from "./manual-create-agent-page";

const fallback = vi.hoisted(() => ({
  enabled: false,
  desktop: false,
  runtime: "rt-1",
  submit: vi.fn(),
}));

vi.mock("@multica/core/config", async (load) => ({
  ...await load<typeof import("@multica/core/config")>(),
  useFeatureEnabled: (key: string, initial: boolean) =>
    key === "team_fallback" && initial === false && fallback.enabled,
}));
vi.mock("../../platform/local-directory", () => ({
  isDesktopShell: () => fallback.desktop,
}));
vi.mock("../components/inspector/fallback-editor", () => ({
  FallbackEditor: ({ value, onChange, hidePrimary, maxRows }: FallbackEditorProps) => (
    <button
      data-testid="add"
      disabled={!hidePrimary || maxRows !== 32}
      onClick={() => onChange([...value, { runtime_id: "rt-2", model: "", thinking_level: "" }])}
    >
      {value.length}
    </button>
  ),
}));

const nav = vi.hoisted(() => ({
  pathname: "/acme/agents/new/manual",
  searchParams: new URLSearchParams(),
  push: vi.fn(),
  replace: vi.fn(),
}));

vi.mock("@multica/core/api", () => ({ api: {} }));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws-test" }));
vi.mock("@multica/core/paths", () => ({
  useWorkspacePaths: () => ({
    newAgent: () => "/acme/agents/new",
    newAgentManual: () => "/acme/agents/new/manual",
  }),
}));
vi.mock("@multica/core/workspace/queries", () => ({
  agentListOptions: () => ({ queryKey: ["agents"], queryFn: () => [] }),
}));
vi.mock("../../navigation", () => ({
  useNavigation: () => nav,
  useBackOrReplace: () => vi.fn(),
}));
vi.mock("./use-create-agent-form", () => ({
  useCreateAgentForm: () => ({
    draft: { ...EMPTY_AGENT_DRAFT, runtimeId: "rt-1" },
    setDraft: vi.fn(),
    runtimes: [],
    runtimesLoading: false,
    runtimesSettled: true,
    usableRuntimes: [],
    selectedRuntime: { id: fallback.runtime, provider: "codex", status: "online" },
    members: [],
    currentUserId: "user-1",
    draftReady: true,
  }),
}));
vi.mock("./use-create-agent-submit", () => ({
  useCreateAgentSubmit: (options: unknown) => {
    fallback.submit(options);
    return {
      creating: false,
      nameError: null,
      formError: null,
      clearNameError: vi.fn(),
      create: vi.fn(),
    };
  },
}));
vi.mock("./use-duplicate-draft-seed", () => ({ useDuplicateDraftSeed: () => {} }));
vi.mock("./use-manual-draft-sync", () => ({
  useManualDraftSync: () => {},
  clearManualDraftForOwner: vi.fn(),
}));
vi.mock("./agent-configuration-panel", () => ({ AgentConfigurationPanel: ({ fallbackEditor }: { fallbackEditor: ReactNode }) => fallbackEditor }));
vi.mock("./create-agent-footer", () => ({ CreateAgentFooter: () => null }));
vi.mock("./create-shell", () => ({
  AgentCreateShell: ({ children }: { children: ReactNode }) => <>{children}</>,
  AgentCreateChip: ({ children }: { children: ReactNode }) => <>{children}</>,
}));

function mount() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const page = () => (
    <QueryClientProvider client={qc}>
      <ManualCreateAgentPage />
    </QueryClientProvider>
  );
  const view = renderWithI18n(page());
  return { refresh: () => view.rerender(page()) };
}

describe("ManualCreateAgentPage runtime guard", () => {
  beforeEach(() => {
    nav.pathname = "/acme/agents/new/manual";
    nav.searchParams = new URLSearchParams();
    nav.replace.mockClear();
    fallback.enabled = false;
    fallback.desktop = false;
    fallback.runtime = "rt-1";
    fallback.submit.mockClear();
  });
  afterEach(cleanup);

  it("scopes extra rows to the active Web primary and drops them on runtime switches", () => {
    nav.searchParams = new URLSearchParams("runtime=rt-1");
    const view = mount();
    expect(screen.queryByTestId("add")).toBeNull();
    fallback.enabled = true;
    fallback.desktop = true;
    view.refresh();
    expect(screen.queryByTestId("add")).toBeNull();
    fallback.desktop = false;
    view.refresh();
    fireEvent.click(screen.getByTestId("add"));
    expect(fallback.submit.mock.lastCall?.[0].fallbackAlternates).toEqual([
      { runtime_id: "rt-2", model: "", thinking_level: "" },
    ]);
    fallback.enabled = false;
    view.refresh();
    expect(fallback.submit.mock.lastCall?.[0].fallbackAlternates).toBeUndefined();
    fallback.enabled = true;
    view.refresh();
    expect(screen.getByTestId("add").textContent).toBe("1");
    fireEvent.click(screen.getByTestId("add"));
    for (const runtime of ["rt-3", "rt-1"]) {
      fallback.runtime = runtime;
      view.refresh();
      expect(screen.getByTestId("add").textContent).toBe("1");
      expect(fallback.submit.mock.lastCall?.[0].fallbackAlternates).toBeUndefined();
    }
  });

  it("sends a visit without a runtime back to step 1", () => {
    mount();
    expect(nav.replace).toHaveBeenCalledWith("/acme/agents/new");
  });

  it("stays put when a runtime is chosen", () => {
    nav.searchParams = new URLSearchParams("runtime=rt-1");
    mount();
    expect(nav.replace).not.toHaveBeenCalled();
  });

  // Desktop: creating replaces the tab URL with the done page while this
  // route is still rendered.
  it("does not redirect once the location has moved to the done page", () => {
    nav.searchParams = new URLSearchParams("runtime=rt-1");
    const view = mount();
    nav.pathname = "/acme/agents/new/done/agent-1";
    nav.searchParams = new URLSearchParams();
    view.refresh();
    expect(nav.replace).not.toHaveBeenCalled();
  });
});
