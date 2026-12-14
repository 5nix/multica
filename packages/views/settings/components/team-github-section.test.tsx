import { beforeEach, expect, it, vi } from "vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { I18nProvider } from "@multica/core/i18n/react";
import { ApiError } from "@multica/core/api";
import settings from "../../locales/en/settings.json";
import { TeamGitHubSection } from "./team-github-section";
import { TeamRepositoriesSection } from "./team-repositories-section";

const mock = vi.hoisted(() => ({
  enabled: true, desktop: false, user: "user",
  list: vi.fn(), connect: vi.fn(), disconnect: vi.fn(), repos: vi.fn(), navigate: vi.fn(), error: vi.fn(),
}));
vi.mock("@multica/core/api", async (original) => ({
  ...await original<typeof import("@multica/core/api")>(),
  api: {
    listTeamGitHub: mock.list, connectTeamGitHub: mock.connect,
    disconnectTeamGitHub: mock.disconnect, listTeamInstallations: mock.repos,
  },
}));
vi.mock("@multica/core/config", () => ({ useFeatureEnabled: () => mock.enabled }));
vi.mock("@multica/core/auth", () => ({ useAuthStore: () => mock.user }));
vi.mock("@multica/core/paths", () => ({ useCurrentWorkspace: () => ({ id: "ws", slug: "team" }) }));
vi.mock("../../platform", () => ({ isDesktopShell: () => mock.desktop, openExternal: mock.navigate }));
vi.mock("sonner", () => ({ toast: { error: mock.error } }));

const item = { id: 42, account: "octo", connected: false };
const url = "https://github.com/login/oauth/authorize?state=nonce";
function setup() {
  const client = new QueryClient();
  const view = () => (
    <QueryClientProvider client={client}>
      <I18nProvider locale="en" resources={{ en: { settings } }}>
        <TeamGitHubSection />
        <TeamRepositoriesSection source="personal" />
      </I18nProvider>
    </QueryClientProvider>
  );
  const result = render(view());
  return { user: userEvent.setup(), refresh: () => result.rerender(view()), client };
}

beforeEach(() => {
  vi.resetAllMocks();
  window.sessionStorage.clear();
  Object.assign(mock, { enabled: true, desktop: false, user: "user" });
  mock.list.mockResolvedValue({ installations: [item] });
  mock.repos.mockResolvedValue({ installations: [] });
  mock.connect.mockResolvedValue({ url, state: "nonce" });
});

it("makes no requests on desktop, without a user or when disabled", () => {
  mock.enabled = false;
  const { refresh } = setup();
  mock.enabled = true;
  mock.desktop = true;
  refresh();
  mock.desktop = false;
  mock.user = "";
  refresh();
  expect(mock.list).not.toHaveBeenCalled();
  expect(mock.repos).not.toHaveBeenCalled();
});

it("hides unavailable connections", async () => {
  mock.list.mockRejectedValue(new ApiError("missing", 404, ""));
  const { client } = setup();
  await waitFor(() => expect(client.isFetching()).toBe(0));
  expect(screen.queryByText(settings.team_repos.github)).toBeNull();
  expect(screen.queryByText(settings.team_repos.failed)).toBeNull();
});

it("opens the authorization in the same tab with only the pending context", async () => {
  const { user } = setup();
  await user.click(await screen.findByText(settings.repositories.connect_github));
  expect(mock.connect).toHaveBeenCalledWith("ws", 42);
  await waitFor(() => expect(mock.navigate).toHaveBeenCalledWith(url, { webTarget: "same-tab" }));
  expect(JSON.parse(window.sessionStorage.getItem("team-github.pending") ?? "null")).toEqual({
    wsId: "ws", slug: "team", userId: "user", installationId: 42, state: "nonce",
  });
});

it("stays on settings and allows retry when the tab cannot retain the nonce", async () => {
  const { user } = setup();
  const button = await screen.findByText(settings.repositories.connect_github);
  const write = vi.spyOn(Storage.prototype, "setItem").mockImplementationOnce(() => {
    throw new Error("storage unavailable");
  });
  try {
    await user.click(button);
    await waitFor(() => expect(mock.error).toHaveBeenCalledWith(settings.repositories.github_connect_failed));
    expect(mock.navigate).not.toHaveBeenCalled();
    await user.click(button);
    await waitFor(() => expect(mock.navigate).toHaveBeenCalledTimes(1));
  } finally {
    write.mockRestore();
  }
});

it("ignores a late authorization after switching accounts", async () => {
  let finish!: () => void;
  mock.connect.mockReturnValue(new Promise((resolve) => { finish = () => resolve({ url, state: "nonce" }); }));
  const { user, refresh, client } = setup();
  await user.click(await screen.findByText(settings.repositories.connect_github));
  mock.user = "other";
  refresh();
  finish();
  await waitFor(() => expect(client.isMutating()).toBe(0));
  expect(mock.navigate).not.toHaveBeenCalled();
  expect(window.sessionStorage.getItem("team-github.pending")).toBeNull();
});

it.each([204, 502, 403])("refreshes access and the picker after disconnect returns %i", async (status) => {
  mock.list.mockResolvedValueOnce({ installations: [{ ...item, connected: true }] });
  mock.repos.mockResolvedValueOnce({ installations: [{
    ...item, source: "personal", all: false, selected: [], version: 1, installation_all: true,
  }] });
  if (status !== 204) mock.disconnect.mockRejectedValue(new ApiError("failed", status, ""));
  const { user } = setup();
  await screen.findByText(settings.repositories.github_picker_title);
  await user.click(await screen.findByText(settings.account.git_identity.github_disconnect));
  expect(mock.disconnect).toHaveBeenCalledWith("ws", 42);
  await screen.findByText(settings.repositories.connect_github);
  await waitFor(() => expect(screen.queryByText(settings.repositories.github_picker_title)).toBeNull());
  expect(mock.repos).toHaveBeenCalledTimes(2);
  if (status === 204) expect(mock.error).not.toHaveBeenCalled();
  else expect(mock.error).toHaveBeenCalledWith(status === 502
    ? settings.team_repos.unconfirmed : settings.team_repos.disconnect_failed);
});
