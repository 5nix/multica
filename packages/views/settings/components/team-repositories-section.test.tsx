import { beforeEach, describe, expect, it, vi } from "vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { I18nProvider } from "@multica/core/i18n/react";
import { ApiError } from "@multica/core/api";
import common from "../../locales/en/common.json";
import settings from "../../locales/en/settings.json";
import { TeamRepositoriesSection } from "./team-repositories-section";

const mocks = vi.hoisted(() => ({
  enabled: true, desktop: false, user: "user", ws: "ws",
  list: vi.fn(), page: vi.fn(), update: vi.fn(), error: vi.fn(),
}));
vi.mock("@multica/core/api", async (original) => ({
  ...await original<typeof import("@multica/core/api")>(),
  api: { listTeamInstallations: mocks.list, listTeamRepositories: mocks.page, updateTeamRepositories: mocks.update },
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
const resources = { en: { common, settings } };
function setup() {
  const client = new QueryClient();
  const view = () => (
    <QueryClientProvider client={client}>
      <I18nProvider locale="en" resources={resources}>
        <TeamRepositoriesSection source="personal" />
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
    expect(mocks.page).toHaveBeenCalledWith("ws", 42, "", "next");
    await user.type(screen.getByRole("textbox"), "third");
    await user.click(await screen.findByText("third"));
    expect(mocks.page).toHaveBeenCalledWith("ws", 42, "third", "");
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
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
    await user.click(screen.getByText("Cancel"));
    expect(mocks.update).not.toHaveBeenCalled();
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
