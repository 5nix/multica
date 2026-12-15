// @vitest-environment jsdom

import { beforeEach, expect, it, vi } from "vitest";
import { act, fireEvent, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderWithI18n } from "../../test/i18n";
import { ProjectResourcesSection } from "./project-resources-section";

const state = vi.hoisted(() => ({
  enabled: true, desktop: false, user: "u1", workspace: "w1", project: "p1",
  resources: vi.fn(), update: vi.fn(), accounts: vi.fn(), page: vi.fn(), create: vi.fn(), error: vi.fn(),
}));
vi.mock("@multica/core/api", async (original) => ({
  ...await original<typeof import("@multica/core/api")>(),
  api: {
    listProjectResources: state.resources,
    updateProjectResource: state.update,
    listTeamInstallations: state.accounts,
    listTeamRepositories: state.page,
    createProjectResource: state.create,
  },
}));
vi.mock("@multica/core/config", () => ({
  useConfigStore: (select: (value: unknown) => unknown) => select({ featureFlags: { team_repos: state.enabled } }),
}));
vi.mock("@multica/core/auth", () => ({
  useAuthStore: (select: (value: unknown) => unknown) => select({ user: state.user ? { id: state.user } : null }),
}));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => state.workspace }));
vi.mock("@multica/core/paths", () => ({
  useCurrentWorkspace: () => ({ id: state.workspace, repos: [{ url: "https://github.com/org/shared" }] }),
}));
vi.mock("../../platform", () => ({
  isDesktopShell: () => state.desktop,
  useLocalDaemonStatus: () => ({ daemonId: null, running: false }),
}));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: state.error } }));

const account = {
  id: 42, account: "octo", source: "personal", github_installation: true,
  version: 1, selected: [1, 3], all: false, installation_all: true,
};
const url = "https://github.com/octo/first";
const page = {
  repositories: [
    { id: 1, name: "first", project_url: url },
    { id: 2, name: "second", project_url: "https://github.com/octo/second" },
    { id: 3, name: "missing" },
  ],
  next_cursor: "",
};

beforeEach(() => {
  vi.resetAllMocks();
  Object.assign(state, { enabled: true, desktop: false, user: "u1", workspace: "w1", project: "p1" });
  state.accounts.mockResolvedValue({ installations: [
    account, { ...account, id: 43, account: "org", source: "organization" },
    { ...account, id: 44, account: "other", github_installation: undefined },
  ] });
  state.resources.mockResolvedValue({ resources: [], total: 0 });
  state.page.mockResolvedValue(page);
  state.create.mockResolvedValue({ id: "new", resource_type: "github_repo", resource_ref: { url } });
});

async function openPanel() {
  const client = new QueryClient();
  const view = () => (
    <QueryClientProvider client={client}>
      <ProjectResourcesSection projectId={state.project} />
    </QueryClientProvider>
  );
  const result = renderWithI18n(view());
  fireEvent.click(screen.getByRole("button", { name: "Add" }));
  fireEvent.click(await screen.findByRole("menuitem", { name: /^GitHub repository/ }));
  await screen.findByLabelText(/paste a github url/i);
  return { refresh: () => result.rerender(view()), client };
}

async function openAccount() {
  fireEvent.click(await screen.findByText("My GitHub repositories · octo"));
}

it.each([{ desktop: true }, { enabled: false }, { user: "" }])("keeps native options without personal requests for %o", async (overrides) => {
  Object.assign(state, overrides);
  await openPanel();
  expect(screen.getByText("org/shared")).toBeTruthy();
  expect(state.accounts).not.toHaveBeenCalled();
  expect(state.page).not.toHaveBeenCalled();
});

it("keeps workspace repository requests free of personal permissions", async () => {
  await openPanel();
  await screen.findByText("My GitHub repositories · octo");
  fireEvent.click(screen.getByText("org/shared"));
  await waitFor(() => expect(state.create.mock.calls).toStrictEqual([["p1", {
    resource_type: "github_repo", resource_ref: { url: "https://github.com/org/shared" },
  }]]));
});

it("enables separate branch pushes by default only on personal repository confirmation", async () => {
  await openPanel();
  await screen.findByText("My GitHub repositories · octo");
  expect(screen.getAllByText(/My GitHub repositories/)).toHaveLength(1);
  expect(state.page).not.toHaveBeenCalled();
  expect(screen.queryByRole("combobox")).toBeNull();
  await openAccount();
  await screen.findByText("octo/first");
  expect(screen.queryByText(/second|missing/)).toBeNull();
  fireEvent.click(screen.getByText("octo/first"));
  expect(screen.getByText(url)).toBeTruthy();
  const scope = screen.getByText(/project members.*check out.*GitHub App/i);
  expect(scope).toHaveTextContent(/remove.*project resources/i);
  const mode = screen.getByRole("combobox", { name: "Publish mode" });
  expect(mode).toHaveValue("branch");
  expect(mode).toHaveAccessibleDescription(/authorized.*separate branch.*main unchanged/i);
  const branch = screen.getByLabelText("Starting branch");
  fireEvent.change(branch, { target: { value: "bad..branch" } });
  expect(screen.getByText("Link to project")).toBeDisabled();
  fireEvent.change(branch, { target: { value: "release/next" } });
  expect(state.create).not.toHaveBeenCalled();
  fireEvent.click(screen.getByText("Link to project"));
  await waitFor(() => expect(state.create).toHaveBeenCalledWith("p1", {
    resource_type: "github_repo", personal_repository_id: 1, personal_branch_push: true, personal_publish_mode: "branch", resource_ref: { url, ref: "release/next" },
  }));
  expect(state.create).toHaveBeenCalledTimes(1);
});

it("paginates past unusable results, cancels, and omits an empty branch even with all enabled", async () => {
  state.accounts.mockResolvedValue({ installations: [{ ...account, all: true, selected: [] }] });
  state.page.mockResolvedValueOnce({ repositories: [{ id: 3, name: "missing" }], next_cursor: "next" });
  await openPanel();
  await openAccount();
  fireEvent.click(await screen.findByText("Load more"));
  fireEvent.click(await screen.findByText("octo/second"));
  fireEvent.change(screen.getByRole("combobox"), { target: { value: "main" } });
  fireEvent.click(screen.getByText("Cancel"));
  expect(state.create).not.toHaveBeenCalled();
  fireEvent.click(screen.getByText("octo/first"));
  const mode = screen.getByRole("combobox");
  expect(mode).toHaveValue("branch");
  fireEvent.change(mode, { target: { value: "local" } });
  state.create.mockRejectedValueOnce(new Error("Denied"));
  fireEvent.click(screen.getByText("Link to project"));
  await waitFor(() => expect(state.error).toHaveBeenCalledWith("Denied"));
  expect(mode).toHaveValue("local");
  expect(state.create.mock.calls).toStrictEqual([["p1", {
    resource_type: "github_repo", personal_repository_id: 1, personal_publish_mode: "local", resource_ref: { url },
  }]]);
  expect(screen.getByText(url)).toBeTruthy();
});

it.each(["user", "workspace", "project"] as const)("discards confirmation on a %s change", async (field) => {
  const { refresh } = await openPanel();
  await openAccount();
  fireEvent.click(await screen.findByText("octo/first"));
  expect(screen.getByText(url)).toBeTruthy();
  state[field] = "another";
  state.accounts.mockResolvedValue({ installations: [] });
  refresh();
  expect(screen.queryByText(url)).toBeNull();
  expect(screen.queryByText("Link to project")).toBeNull();
  expect(state.create).not.toHaveBeenCalled();
});

it("does not fall back to a workspace repository on a personal lookup failure", async () => {
  state.page.mockRejectedValue(new Error("Denied"));
  await openPanel();
  await openAccount();
  await screen.findByRole("alert");
  fireEvent.click(screen.getByText("Cancel"));
  expect(screen.getByText("org/shared")).toBeTruthy();
  expect(state.create).not.toHaveBeenCalled();
});

it("drops a pending confirmation when a refresh revokes the selection", async () => {
  const { client } = await openPanel();
  await openAccount();
  fireEvent.click(await screen.findByText("octo/first"));
  expect(screen.getByText(url)).toBeTruthy();
  state.accounts.mockResolvedValue({ installations: [{ ...account, version: 2, selected: [2] }] });
  await act(async () => { await client.invalidateQueries(); });
  await screen.findByText("octo/second");
  expect(screen.queryByText(url)).toBeNull();
  expect(screen.queryByText("Link to project")).toBeNull();
  expect(state.create).not.toHaveBeenCalled();
});

it("ignores a late response from the previous user even with the same installation ID", async () => {
  let finish!: (value: typeof page) => void;
  state.page.mockReturnValueOnce(new Promise<typeof page>((resolve) => { finish = resolve; }));
  const { refresh } = await openPanel();
  await openAccount();
  await screen.findByText("Loading repositories...");
  state.user = "u2";
  state.page.mockResolvedValue({ repositories: [], next_cursor: "" });
  refresh();
  await openAccount();
  await screen.findByText("No matching repositories.");
  await act(async () => { finish(page); });
  expect(screen.queryByText("octo/first")).toBeNull();
  expect(state.create).not.toHaveBeenCalled();
});

it("submits only once when confirmation is clicked twice before the request settles", async () => {
  let finish!: () => void;
  state.create.mockReturnValue(new Promise((resolve) => {
    finish = () => resolve({ id: "new", resource_type: "github_repo", resource_ref: { url } });
  }));
  await openPanel();
  await openAccount();
  fireEvent.click(await screen.findByText("octo/first"));
  const confirm = screen.getByText("Link to project");
  fireEvent.click(confirm);
  fireEvent.click(confirm);
  await waitFor(() => expect(confirm).toBeDisabled());
  expect(state.create).toHaveBeenCalledTimes(1);
  await act(async () => { finish(); });
});

it.each(["pr", "main"])("links a personal repository with %s and the legacy push flag", async (mode) => {
  await openPanel();
  await openAccount();
  fireEvent.click(await screen.findByText("octo/first"));
  const select = screen.getByRole("combobox", { name: "Publish mode" });
  fireEvent.change(select, { target: { value: mode } });
  expect(select).toHaveAccessibleDescription(mode === "main"
    ? /all authorized project issues.*main directly.*branch protection/i
    : /PR to main.*not merged automatically/i);
  fireEvent.click(screen.getByText("Link to project"));
  await waitFor(() => expect(state.create.mock.calls).toStrictEqual([["p1", {
    resource_type: "github_repo", personal_repository_id: 1, personal_branch_push: true,
    personal_publish_mode: mode, resource_ref: { url },
  }]]));
});

function showResource(fields: Record<string, unknown>, readOnly = false) {
  const row = {
    id: "r1", project_id: "p1", workspace_id: "w1", created_by: "u1",
    resource_type: "github_repo", resource_ref: { url, ...fields },
  };
  state.resources.mockResolvedValue({ resources: [row], total: 1 });
  renderWithI18n(
    <QueryClientProvider client={new QueryClient()}>
      <ProjectResourcesSection projectId="p1" readOnly={readOnly} />
    </QueryClientProvider>,
  );
  return row;
}

it.each([
  [{}, "local"],
  [{ shared_branch_push: true }, "branch"],
  [{ shared_branch_push: true, shared_publish_mode: "pr" }, "pr"],
] as const)("updates only the mode from %o", async (fields, expected) => {
  const row = showResource({ shared_repository_id: 1, ...fields });
  fireEvent.click(await screen.findByRole("button", { name: "Publish mode" }));
  const select = screen.getByRole("combobox");
  expect(select).toHaveValue(expected);
  expect(screen.getByText("Save")).toBeDisabled();
  fireEvent.change(select, { target: { value: "main" } });
  const updated = { ...row, resource_ref: { ...row.resource_ref, shared_publish_mode: "main" } };
  state.update.mockResolvedValue(updated);
  state.resources.mockResolvedValue({ resources: [updated], total: 1 });
  fireEvent.click(screen.getByText("Save"));
  await waitFor(() => expect(state.update.mock.calls).toStrictEqual([["p1", "r1", { personal_publish_mode: "main" }]]));
  await waitFor(() => expect(screen.getByRole("button", { name: "Publish mode" })).toHaveTextContent("Update main directly"));
});

it.each([{ user: "other" }, { readOnly: true }])("shows the mode without edit access for %o", async (override) => {
  if (override.user) state.user = override.user;
  showResource({ shared_repository_id: 1, shared_publish_mode: "pr" }, "readOnly" in override);
  expect(await screen.findByText("Open a PR to main")).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Publish mode" })).toBeNull();
});

it.each([{ enabled: false }, { desktop: true }, { id: 0 }, { id: undefined }, { id: 1.5 }])(
  "hides sharing controls for %o", async (override) => {
    if ("desktop" in override) state.desktop = true;
    if ("enabled" in override) state.enabled = false;
    showResource({ shared_repository_id: "id" in override ? override.id : 1 });
    await screen.findByText("octo/first");
    expect(screen.queryByText("Local only")).toBeNull();
    expect(screen.queryByRole("button", { name: "Publish mode" })).toBeNull();
  },
);

it("keeps the saved mode after a denied update and discards the draft on cancel", async () => {
  showResource({ shared_repository_id: 1, shared_publish_mode: "local" });
  state.update.mockRejectedValueOnce(new Error("Denied"));
  const trigger = await screen.findByRole("button", { name: "Publish mode" });
  fireEvent.click(trigger);
  fireEvent.change(screen.getByRole("combobox"), { target: { value: "main" } });
  fireEvent.click(screen.getByText("Save"));
  await waitFor(() => expect(state.error).toHaveBeenCalledWith("Denied"));
  expect(trigger).toHaveTextContent("Local only");
  expect(screen.getByRole("combobox")).toHaveValue("main");
  await waitFor(() => expect(screen.getByText("Cancel")).toBeEnabled());
  fireEvent.click(screen.getByText("Cancel"));
  await waitFor(() => expect(screen.queryByRole("combobox")).toBeNull());
  fireEvent.click(trigger);
  expect(screen.getByRole("combobox")).toHaveValue("local");
  expect(state.update).toHaveBeenCalledTimes(1);
});
