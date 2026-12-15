import { beforeEach, describe, expect, it, vi } from "vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { I18nProvider } from "@multica/core/i18n/react";
import { ApiClient, ApiError } from "@multica/core/api";
import layout from "../../locales/en/layout.json";
import common from "../../locales/en/common.json";
import settings from "../../locales/en/settings.json";
import { TeamRepositoriesSection } from "./team-repositories-section";

const mocks = vi.hoisted(() => ({
  enabled: true, desktop: false, user: "user", ws: "ws",
  tasks: vi.fn(), grant: vi.fn(), list: vi.fn(), page: vi.fn(), update: vi.fn(), error: vi.fn(),
}));
vi.mock("@multica/core/api", async (original) => ({
  ...await original<typeof import("@multica/core/api")>(),
  api: { listTeamRepositoryTasks: mocks.tasks, setTeamRepositoryTask: mocks.grant,
    listTeamInstallations: mocks.list, listTeamRepositories: mocks.page, updateTeamRepositories: mocks.update },
}));
vi.mock("@multica/core/config", () => ({ useFeatureEnabled: () => mocks.enabled }));
vi.mock("@multica/core/auth", () => ({ useAuthStore: () => mocks.user }));
vi.mock("@multica/core/paths", () => ({ useCurrentWorkspace: () => ({ id: mocks.ws }) }));
vi.mock("../../platform", () => ({ isDesktopShell: () => mocks.desktop }));
vi.mock("sonner", () => ({ toast: { error: mocks.error } }));

const account = {
  id: 42, source: "personal", account: "octo", version: 7, all: false,
  installation_all: true, selected: [1],
};
const resources = { en: { common, layout, settings } };
function setup(source: "personal" | "organization" = "personal") {
  const client = new QueryClient();
  const view = () => (
    <QueryClientProvider client={client}>
      <I18nProvider locale="en" resources={resources}>
        <TeamRepositoriesSection source={source} />
      </I18nProvider>
    </QueryClientProvider>
  );
  const result = render(view());
  const user = userEvent.setup();
  return {
    user, client,
    open: async () => user.click(await screen.findByText(settings.repositories.github_picker_title)),
    save: async () => user.click(screen.getByRole("button", { name: "Save" })),
    refresh: () => result.rerender(view()),
  };
}

beforeEach(() => {
  vi.resetAllMocks();
  Object.assign(mocks, { enabled: true, desktop: false, user: "user", ws: "ws" });
  mocks.list.mockResolvedValue({ installations: [account, { ...account, id: 43, source: "organization", account: "org" }] });
  mocks.page.mockResolvedValue({ repositories: [{ id: 1, name: "first" }], next_cursor: "" });
  mocks.update.mockResolvedValue(undefined);
});

describe("team repositories", () => {
  it("stays inactive on desktop or when disabled", () => {
    mocks.enabled = false;
    const { refresh } = setup();
    mocks.enabled = true;
    mocks.desktop = true;
    refresh();
    expect(mocks.list).not.toHaveBeenCalled();
  });

  it.each(["ws", "user"] as const)("drops the previous list when %s changes", async (field) => {
    const { open, refresh } = setup();
    await open();
    await screen.findByText("first");
    mocks[field] = "other";
    mocks.list.mockResolvedValue({ installations: [{ ...account, account: "another" }] });
    refresh();
    expect(screen.queryByText("first")).toBeNull();
    expect(screen.queryByText("octo")).toBeNull();
    await screen.findByText("another");
  });

  it("hides previous pages and reloads access when pagination is denied", async () => {
    mocks.page.mockResolvedValueOnce({ repositories: [{ id: 1, name: "first" }], next_cursor: "next" })
      .mockRejectedValueOnce(new ApiError("denied", 403, ""));
    const { open, user } = setup();
    await open();
    await screen.findByText("first");
    await user.click(screen.getByText("Load more"));
    await screen.findByText(settings.team_repos.failed);
    expect(screen.queryByText("first")).toBeNull();
    await waitFor(() => expect(mocks.list).toHaveBeenCalledTimes(2));
  });

  it("keeps manual IDs across pages and server searches and saves one installation", async () => {
    mocks.page.mockResolvedValueOnce({ repositories: [{ id: 1, name: "first" }], next_cursor: "next" })
      .mockResolvedValueOnce({ repositories: [{ id: 2, name: "second" }], next_cursor: "" })
      .mockResolvedValueOnce({ repositories: [{ id: 3, name: "third" }], next_cursor: "" });
    const { open, user, save } = setup();
    await screen.findByText("octo");
    expect(screen.queryByText("org")).toBeNull();
    expect(mocks.page).not.toHaveBeenCalled();
    await open();
    await user.click(await screen.findByText("Load more"));
    await user.click(await screen.findByText("second"));
    expect(mocks.page).toHaveBeenCalledWith("ws", 42, "", "next", expect.any(AbortSignal));
    await user.type(screen.getByRole("textbox"), "third");
    await user.click(await screen.findByText("third"));
    expect(mocks.page).toHaveBeenCalledWith("ws", 42, "third", "", expect.any(AbortSignal));
    await save();
    await waitFor(() => expect(mocks.update).toHaveBeenCalledWith("ws", 42, { version: 7, change: "select", ids: [1, 2, 3] }));
    await waitFor(() => expect(mocks.list).toHaveBeenCalledTimes(2));
  });

  it("blocks partial grants and leaves the saved scope unchanged on cancel", async () => {
    mocks.list.mockResolvedValue({ installations: [{ ...account, installation_all: false }] });
    const { open, user } = setup();
    await open();
    await user.click(screen.getByRole("switch"));
    expect(screen.getByRole("status").textContent).toContain(settings.team_repos.expand);
    expect(screen.queryByRole("link")).toBeNull();
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
    await user.click(screen.getByText("Cancel"));
    expect(mocks.update).not.toHaveBeenCalled();
  });

  it.each([
    ["personal", "https://github.com/settings/installations/42"],
    ["organization", "https://github.com/organizations/octo/settings/installations/42"],
  ] as const)("requires explicit confirmation after refreshing %s access", async (source, href) => {
    const partial = { ...account, source, github_installation: true, installation_all: false };
    mocks.list.mockResolvedValue({ installations: [partial] });
    const { open, user, client } = setup(source);
    await open();
    await user.click(screen.getByRole("switch"));
    const link = screen.getByRole("link");
    expect(link).toHaveAttribute("href", href);
    expect(link).toHaveAttribute("target", "_blank");
    expect(link).toHaveAttribute("rel", "noopener noreferrer");
    mocks.list.mockResolvedValue({ installations: [{ ...partial, installation_all: true, selected: [1, 2] }] });
    await client.refetchQueries({ queryKey: ["team-repositories", "ws", "user", source], exact: true });
    await screen.findByText(settings.team_repos.include);
    expect(mocks.update).not.toHaveBeenCalled();
    await user.click(screen.getByRole("button", { name: "Verify and enable" }));
    await waitFor(() => expect(mocks.update).toHaveBeenCalledExactlyOnceWith("ws", 42, {
      version: 7, change: "enable", expected_user_id: "user",
    }));
  });

  it("rechecks partial access on confirmation without waiting for a focus refresh", async () => {
    mocks.list.mockResolvedValue({ installations: [{ ...account, github_installation: true, installation_all: false }] });
    mocks.update.mockRejectedValue(new ApiError("expand", 409, "", { reason_code: "github_installation_expansion_required" }));
    const { open, user } = setup();
    await open();
    await user.click(screen.getByRole("switch"));
    await user.click(screen.getByRole("button", { name: settings.team_repos.verify_enable }));
    await waitFor(() => expect(mocks.error).toHaveBeenCalledWith(settings.team_repos.expand));
    expect(mocks.update).toHaveBeenCalledExactlyOnceWith("ws", 42, {
      version: 7, change: "enable", expected_user_id: "user",
    });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await open();
    expect(screen.getByRole("switch")).not.toBeChecked();
  });

  it.each(["Cancel", "Escape"])("leaves partial access unchanged on %s", async (action) => {
    mocks.list.mockResolvedValue({ installations: [{ ...account, github_installation: true, installation_all: false }] });
    const { open, user } = setup();
    await open();
    await user.click(screen.getByRole("switch"));
    await screen.findByRole("link");
    if (action === "Escape") await user.keyboard("{Escape}");
    else await user.click(screen.getByText("Cancel"));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await open();
    expect(screen.getByRole("switch")).not.toBeChecked();
    expect(mocks.update).not.toHaveBeenCalled();
  });

  it.each(["disconnect", "version", "user", "ws"])("drops pending expansion on %s", async (event) => {
    const partial = { ...account, github_installation: true, installation_all: false };
    mocks.list.mockResolvedValue({ installations: [partial] });
    const { open, user, client, refresh } = setup();
    await open();
    await user.click(screen.getByRole("switch"));
    await screen.findByRole("link");
    if (event === "user" || event === "ws") {
      mocks[event] = "other";
      refresh();
    } else {
      mocks.list.mockResolvedValue({ installations: event === "disconnect" ? [] : [{ ...partial, version: 8 }] });
      await client.refetchQueries({ queryKey: ["team-repositories", "ws", "user", "personal"], exact: true });
    }
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(mocks.update).not.toHaveBeenCalled();
  });

  it("does not use a display label containing path segments for organization settings", async () => {
    mocks.list.mockResolvedValue({ installations: [{
      ...account, source: "organization", account: "../other", github_installation: true, installation_all: false,
    }] });
    const { open, user } = setup("organization");
    await open();
    await user.click(screen.getByRole("switch"));
    expect(screen.queryByRole("link")).toBeNull();
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
  });

  it.each([true, false])("changes all=%s without overwriting manual IDs", async (all) => {
    mocks.list.mockResolvedValue({ installations: [{ ...account, all }] });
    const { open, user, save } = setup();
    await open();
    await user.click(screen.getByRole("switch"));
    await save();
    await waitFor(() => expect(mocks.update).toHaveBeenCalledWith("ws", 42, { version: 7, change: all ? "disable" : "enable" }));
    if (all) expect(mocks.page).not.toHaveBeenCalled();
  });

  it.each([403, 409])("discards stale grants after a %s", async (status) => {
    mocks.update.mockRejectedValue(new ApiError("denied", status, ""));
    const { open, user, save } = setup();
    await open();
    await user.click(screen.getByRole("switch"));
    mocks.list.mockRejectedValue(new ApiError("denied", 403, ""));
    await save();
    await screen.findByText(settings.team_repos.failed);
    expect(screen.queryByText("octo")).toBeNull();
    expect(mocks.error).toHaveBeenCalledWith(settings.team_repos.changed);
  });

  it("distinguishes an expansion conflict", async () => {
    mocks.update.mockRejectedValue(new ApiError("expand", 409, "", { reason_code: "github_installation_expansion_required" }));
    const { open, user, save } = setup();
    await open();
    await user.click(screen.getByRole("switch"));
    await save();
    await waitFor(() => expect(mocks.error).toHaveBeenCalledWith(settings.team_repos.expand));
  });
});

describe("personal repository task access", () => {
  const connected = { ...account, github_installation: true };
  const task = { id: "4ffe7452-efd7-4a2c-86f3-2a36142e1a31", agent_name: "Reader", version: "v1", selected: false };
  const action = settings.team_repos.managed_only;
  beforeEach(() => {
    mocks.list.mockResolvedValue({ installations: [connected] });
    mocks.tasks.mockResolvedValue([task]);
  });

  it("hides managed tasks on servers without managed workers", async () => {
    mocks.list.mockResolvedValue({ installations: [{ ...connected, managed_tasks: false, all: true }] });
    setup();
    await screen.findByText("octo");
    expect(screen.queryByText(action)).toBeNull();
    expect(mocks.tasks).not.toHaveBeenCalled();
  });

  it("explains private chats before saving without requesting managed runs", async () => {
    mocks.list.mockResolvedValue({ installations: [{ ...connected, installation_all: false, selected: [] }] });
    const { open } = setup();
    await screen.findByText(/direct chats on your own node/i);
    expect(screen.getByText("0 selected")).toBeTruthy();
    expect(screen.queryByText(action)).toBeNull();
    await open();
    expect(screen.getByRole("dialog")).toHaveAccessibleDescription(/GitHub App.*direct chats on your own node.*edit.*commit locally.*on request.*push.*separate branch.*PR to main.*update main directly.*private/i);
    expect(mocks.tasks).not.toHaveBeenCalled();
  });

  it("warns when GitHub no longer covers the saved all-repositories selection", async () => {
    mocks.list.mockResolvedValue({ installations: [{ ...connected, installation_all: false, all: true }] });
    setup();
    await screen.findByText(settings.team_repos.expand);
  });

  it.each(["organization", "personal"] as const)("excludes %s installations without a personal connection", async (source) => {
    mocks.list.mockResolvedValue({ installations: [{ ...account, source, github_installation: source === "organization" }] });
    setup(source);
    await screen.findByText("octo");
    expect(screen.queryByText(settings.team_repos.personal_scope)).toBeNull();
    expect(screen.queryByText(action)).toBeNull();
    expect(mocks.tasks).not.toHaveBeenCalled();
  });

  it("keeps discarded changes out of the task picker and sends only one scoped write on denial", async () => {
    const client = new ApiClient("https://example.test");
    const page = { repositories: [{ id: 1, name: "saved" }, { id: 2, name: "draft" }], next_cursor: "" };
    const request = vi.fn<typeof fetch>()
      .mockResolvedValueOnce(Response.json({ installations: [connected] }))
      .mockResolvedValueOnce(Response.json(page))
      .mockResolvedValueOnce(Response.json(page))
      .mockResolvedValueOnce(Response.json({ tasks: [task] }))
      .mockResolvedValueOnce(Response.json({ error: "private reason" }, { status: 404 }));
    vi.stubGlobal("fetch", request);
    mocks.list.mockImplementation(client.listTeamInstallations.bind(client));
    mocks.page.mockImplementation(client.listTeamRepositories.bind(client));
    mocks.tasks.mockImplementation(client.listTeamRepositoryTasks.bind(client));
    mocks.grant.mockImplementation(client.setTeamRepositoryTask.bind(client));
    try {
      const { open, user } = setup();
      await open();
      await user.click(await screen.findByText("draft"));
      await user.click(screen.getByText("Cancel"));
      await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
      await user.click(screen.getByText(action));
      await user.click(await screen.findByText("saved"));
      expect(screen.queryByText("draft")).toBeNull();
      await user.click(await screen.findByText("Reader"));
      await screen.findByText(layout.web.files.tasks_failed);
      expect(screen.queryByText("private reason")).toBeNull();
      expect(screen.queryByText("Reader")).toBeNull();
      expect(request).toHaveBeenCalledTimes(5);
      expect(request.mock.calls[4]).toEqual([
        `https://example.test/api/team/v1/repositories/42/tasks/${task.id}?repository_id=1`,
        expect.objectContaining({
          method: "PUT", body: JSON.stringify({ expected_user_id: "user", version: "v1", selected: true }),
          headers: expect.objectContaining({ "X-Workspace-ID": "ws" }),
        }),
      ]);
      expect(mocks.update).not.toHaveBeenCalled();
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it("limits manual access to saved IDs across pages and refreshes after each explicit change", async () => {
    mocks.page.mockResolvedValueOnce({ repositories: [{ id: 2, name: "excluded" }], next_cursor: "next" });
    const { user } = setup();
    const trigger = await screen.findByText(action);
    expect(mocks.page).not.toHaveBeenCalled();
    await user.click(trigger);
    await user.click(await screen.findByText("Load more"));
    expect(screen.queryByText("excluded")).toBeNull();
    expect(mocks.tasks).not.toHaveBeenCalled();
    await user.click(await screen.findByText("first"));
    await screen.findByText("Reader");
    expect(mocks.tasks).toHaveBeenCalledExactlyOnceWith("ws", 42, 1, expect.any(AbortSignal));
    expect(mocks.grant).not.toHaveBeenCalled();
    mocks.tasks.mockResolvedValue([{ ...task, version: "v2", selected: true }]);
    await user.click(screen.getByText("Reader"));
    await waitFor(() => expect(screen.getByRole("checkbox")).toBeChecked());
    mocks.tasks.mockResolvedValue([]);
    await user.click(screen.getByText("Reader"));
    await screen.findByText(layout.web.files.no_tasks);
    expect(mocks.grant.mock.calls).toEqual([
      ["ws", 42, 1, task.id, { expected_user_id: "user", version: "v1", selected: true }],
      ["ws", 42, 1, task.id, { expected_user_id: "user", version: "v2", selected: false }],
    ]);
    expect(mocks.update).not.toHaveBeenCalled();
  });

  it("searches all repositories on demand and only retries the read on conflict", async () => {
    mocks.list.mockResolvedValue({ installations: [{ ...connected, all: true }] });
    mocks.page.mockResolvedValueOnce({ repositories: [], next_cursor: "" })
      .mockResolvedValue({ repositories: [{ id: 3, name: "new" }], next_cursor: "" });
    mocks.grant.mockRejectedValue(new ApiError("private", 409, ""));
    const { user } = setup();
    await user.click(await screen.findByText(action));
    await user.type(screen.getByRole("textbox"), "new");
    await user.click(await screen.findByText("new"));
    expect(mocks.page).toHaveBeenCalledWith("ws", 42, "new", "", expect.any(AbortSignal));
    await user.click(await screen.findByText("Reader"));
    await screen.findByText(layout.web.files.tasks_changed);
    expect(screen.queryByText("Reader")).toBeNull();
    mocks.tasks.mockResolvedValue([]);
    await user.click(screen.getByText(layout.web.files.retry));
    await screen.findByText(layout.web.files.no_tasks);
    expect(mocks.grant).toHaveBeenCalledTimes(1);
    expect(mocks.update).not.toHaveBeenCalled();
  });

  it.each(["user", "ws", "scope"] as const)("removes task data after a %s change", async (event) => {
    const { user, client, refresh } = setup();
    await user.click(await screen.findByText(action));
    await user.click(await screen.findByText("first"));
    await screen.findByText("Reader");
    if (event === "scope") {
      mocks.list.mockResolvedValue({ installations: [{ ...connected, selected: [2] }] });
      await client.refetchQueries({ queryKey: ["team-repositories", "ws", "user", "personal"], exact: true });
    } else {
      mocks[event] = "other";
      refresh();
    }
    await waitFor(() => expect(screen.queryByText("Reader")).toBeNull());
    if (event === "scope") {
      mocks.list.mockResolvedValue({ installations: [connected] });
      await client.refetchQueries({ queryKey: ["team-repositories", "ws", "user", "personal"], exact: true });
      await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
      expect(mocks.tasks).toHaveBeenCalledTimes(1);
    }
    expect(mocks.grant).not.toHaveBeenCalled();
  });
});
