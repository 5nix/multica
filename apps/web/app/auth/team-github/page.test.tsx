import { StrictMode } from "react";
import { beforeEach, expect, it, vi } from "vitest";
import { act, render, screen, waitFor } from "@testing-library/react";
import { I18nProvider } from "@multica/core/i18n/react";
import { RESOURCES } from "@multica/views/locales";
import TeamGitHubCallback from "./page";

const mock = vi.hoisted(() => ({
  replace: vi.fn(), complete: vi.fn(), user: { id: "user" }, status: "authenticated",
  enabled: true, desktop: false, configStatus: "ready",
}));
vi.mock("next/navigation", () => ({ useRouter: () => ({ replace: mock.replace }) }));
vi.mock("@multica/core/api", () => ({ api: { completeTeamGitHub: mock.complete } }));
vi.mock("@multica/core/auth", () => ({
  useAuthStore: (select: (s: typeof mock) => unknown) => select(mock),
}));
vi.mock("@multica/core/config", () => ({
  useFeatureEnabled: () => mock.enabled,
  useConfigStore: (select: (s: typeof mock) => unknown) => select(mock),
}));
vi.mock("@multica/views/platform", () => ({ isDesktopShell: () => mock.desktop }));

const key = "team-github.pending";
const pending = { wsId: "ws", slug: "team", userId: "user", installationId: 42, state: "nonce" };
function view() {
  return (
    <StrictMode>
      <I18nProvider locale="en" resources={RESOURCES}>
        <TeamGitHubCallback />
      </I18nProvider>
    </StrictMode>
  );
}
function callback(query = "state=nonce&code=once") {
  window.history.replaceState(null, "", "/auth/team-github?" + query + "#private");
  return render(view());
}
beforeEach(() => {
  vi.resetAllMocks();
  Object.assign(mock, {
    user: { id: "user" }, status: "authenticated", enabled: true, desktop: false, configStatus: "ready",
  });
  mock.complete.mockResolvedValue(undefined);
  window.sessionStorage.setItem(key, JSON.stringify(pending));
});

it("scrubs the URL before auth resolves and exchanges once even under Strict Mode", async () => {
  mock.status = "authenticating";
  const result = callback("state=nonce&code=once&next=https://example.test");
  expect(window.location.search + window.location.hash).toBe("");
  expect(window.sessionStorage.getItem(key)).toBeNull();
  expect(mock.complete).not.toHaveBeenCalled();
  mock.status = "authenticated";
  result.rerender(view());
  await waitFor(() => expect(mock.replace).toHaveBeenCalledWith("/team/settings?tab=profile"));
  expect(mock.complete).toHaveBeenCalledWith("ws", 42, "nonce", "once");
  result.unmount();
  callback();
  await screen.findByRole("alert");
  expect(mock.complete).toHaveBeenCalledTimes(1);
});

it.each([
  "state=wrong&code=once", "code=once", "state=nonce", "state=nonce&code=a&code=b",
  "state=nonce&state=nonce&code=once", "state=nonce&error=access_denied&code=once",
])("refuses ambiguous, cancelled or unmatched callbacks %#", async (query) => {
  callback(query);
  const alert = await screen.findByRole("alert");
  if (query.includes("access_denied")) expect(alert.textContent).toContain("cancelled");
  expect(window.location.search + window.location.hash).toBe("");
  expect(screen.getByRole("link").getAttribute("href")).toBe("/team/settings?tab=profile");
  expect(mock.complete).not.toHaveBeenCalled();
});

it.each([{ enabled: false }, { desktop: true }, { user: { id: "other" } }, { status: "unauthenticated" }])(
  "requires an enabled Web session for the initiating account %#", async (fields) => {
    Object.assign(mock, fields);
    callback();
    await screen.findByRole("alert");
    expect(mock.complete).not.toHaveBeenCalled();
  },
);

it.each(["null", "{", JSON.stringify({ ...pending, slug: "//example.test" }), JSON.stringify({ ...pending, installationId: 0 })])(
  "rejects unsafe or missing tab context %#", async (raw) => {
    window.sessionStorage.setItem(key, raw);
    callback();
    await screen.findByRole("alert");
    expect(screen.getByRole("link").getAttribute("href")).toBe("/login");
    expect(mock.complete).not.toHaveBeenCalled();
  },
);

it("offers a fresh start after an uncertain exchange without replaying the code", async () => {
  mock.complete.mockRejectedValue(new Error("unavailable"));
  callback();
  await screen.findByRole("alert");
  expect(mock.complete).toHaveBeenCalledTimes(1);
  expect(mock.replace).not.toHaveBeenCalled();
  expect(screen.getByRole("link").getAttribute("href")).toBe("/team/settings?tab=profile");
});

it.each(["success", "error"])("ignores a late %s after an identity change", async (result) => {
  let finish!: () => void;
  mock.complete.mockReturnValue(new Promise<void>((resolve, reject) => {
    finish = () => result === "success" ? resolve() : reject(new Error("unavailable"));
  }));
  const page = callback();
  expect(mock.complete).toHaveBeenCalledTimes(1);
  mock.user = { id: "other" };
  page.rerender(view());
  mock.user = { id: "user" };
  page.rerender(view());
  await act(async () => { finish(); });
  expect(mock.replace).not.toHaveBeenCalled();
  expect(screen.getByRole("link").getAttribute("href")).toBe("/login");
});

it("does not navigate away from a page opened during the exchange", async () => {
  let finish!: () => void;
  mock.complete.mockReturnValue(new Promise<void>((resolve) => { finish = resolve; }));
  callback().unmount();
  await act(async () => { finish(); });
  expect(mock.complete).toHaveBeenCalledTimes(1);
  expect(mock.replace).not.toHaveBeenCalled();
});
