// @vitest-environment jsdom

import { beforeEach, expect, it, vi } from "vitest";
import { act, fireEvent, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderWithI18n } from "../../test/i18n";
import { ProjectResourcesSection } from "./project-resources-section";

const state = vi.hoisted(() => ({
  enabled: true, desktop: false, user: "u1", workspace: "w1", project: "p1",
  accounts: vi.fn(), page: vi.fn(), create: vi.fn(), error: vi.fn(),
}));
vi.mock("@multica/core/api", async (original) => ({
  ...await original<typeof import("@multica/core/api")>(),
  api: {
    listProjectResources: async () => ({ resources: [], total: 0 }),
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
  expect(screen.queryByRole("checkbox")).toBeNull();
  await openAccount();
  await screen.findByText("octo/first");
  expect(screen.queryByText(/second|missing/)).toBeNull();
  fireEvent.click(screen.getByText("octo/first"));
  expect(screen.getByText(url)).toBeTruthy();
  const scope = screen.getByText(/project members.*check out.*GitHub App/i);
  expect(scope).toHaveTextContent(/remove.*project resources/i);
  const push = screen.getByRole("checkbox", { name: /push to separate branches/i });
  expect(push).toBeChecked();
  expect(push).toHaveAccessibleDescription(/permission.*default branch.*local edits/i);
  const branch = screen.getByLabelText("Starting branch");
  fireEvent.change(branch, { target: { value: "bad..branch" } });
  expect(screen.getByText("Link to project")).toBeDisabled();
  fireEvent.change(branch, { target: { value: "release/next" } });
  expect(state.create).not.toHaveBeenCalled();
  fireEvent.click(screen.getByText("Link to project"));
  await waitFor(() => expect(state.create).toHaveBeenCalledWith("p1", {
    resource_type: "github_repo", personal_repository_id: 1, personal_branch_push: true, resource_ref: { url, ref: "release/next" },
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
  fireEvent.click(screen.getByRole("checkbox"));
  fireEvent.click(screen.getByText("Cancel"));
  expect(state.create).not.toHaveBeenCalled();
  fireEvent.click(screen.getByText("octo/first"));
  const push = screen.getByRole("checkbox");
  expect(push).toBeChecked();
  fireEvent.click(push);
  state.create.mockRejectedValueOnce(new Error("Denied"));
  fireEvent.click(screen.getByText("Link to project"));
  await waitFor(() => expect(state.error).toHaveBeenCalledWith("Denied"));
  expect(push).not.toBeChecked();
  expect(state.create.mock.calls).toStrictEqual([["p1", {
    resource_type: "github_repo", personal_repository_id: 1, resource_ref: { url },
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
