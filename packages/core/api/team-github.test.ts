// @vitest-environment node
import { afterEach, expect, it, vi } from "vitest";
import { ApiClient } from "./client";
import { setApiRequestObserver } from "./request-observer";

const client = new ApiClient("https://example.test");
const authorize = "https://github.com/login/oauth/authorize";
afterEach(() => {
  vi.unstubAllGlobals();
  setApiRequestObserver(null);
});

it("scopes every request to the session, workspace and selected installation", async () => {
  const account = { id: 12, account: "octo", connected: false };
  const url = authorize + "?client_id=test&state=nonce";
  const request = vi.fn<typeof fetch>()
    .mockResolvedValueOnce(Response.json({ installations: [
      account, null, { ...account, connected: 1 }, { ...account, id: 1e18 }, { ...account, account: " " },
    ] }))
    .mockResolvedValueOnce(Response.json({ url }))
    .mockResolvedValueOnce(new Response(null, { status: 204 }))
    .mockResolvedValueOnce(new Response(null, { status: 204 }));
  vi.stubGlobal("fetch", request);
  expect(await client.listTeamGitHub("ws")).toEqual({ installations: [account] });
  expect(await client.connectTeamGitHub("ws", 12)).toEqual({ url, state: "nonce" });
  await client.completeTeamGitHub("ws", 12, "nonce", "once");
  await client.disconnectTeamGitHub("ws", 12);
  expect(await Promise.all(request.mock.calls.map(async ([path, init]) => [
    path, init?.method ?? "GET", init?.body ? await new Response(init.body).text() : undefined,
  ]))).toEqual([
    ["https://example.test/api/team/v1/github", "GET", undefined],
    ["https://example.test/api/team/v1/github/12/connect", "POST", "{}"],
    ["https://example.test/api/team/v1/github/12/complete", "POST", '{"state":"nonce","code":"once"}'],
    ["https://example.test/api/team/v1/github/12/disconnect", "POST", "{}"],
  ]);
  for (const [, init] of request.mock.calls) {
    expect(init).toMatchObject({
      credentials: "include", headers: { "X-Workspace-ID": "ws", "X-Workspace-Slug": "" },
    });
  }
});

it("keeps the one-time code and state out of development recordings", async () => {
  const onStart = vi.fn();
  setApiRequestObserver({ onStart, onEnd: vi.fn() });
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response(null, { status: 204 })));
  await client.completeTeamGitHub("ws", 12, "nonce", "once");
  expect(onStart).toHaveBeenCalledWith(expect.objectContaining({ body: null }));
});

it.each([
  null, {}, { url: 42 }, ...[
    authorize, authorize + "?state=", authorize + "?state=x&state=", authorize + "?state=x#fragment",
    authorize + "?state=%20", authorize + "/other?state=x",
    "http://github.com/login/oauth/authorize?state=x",
    "https://github.com.example.test/login/oauth/authorize?state=x",
    "https://user@github.com/login/oauth/authorize?state=x",
    "https://github.com:444/login/oauth/authorize?state=x",
  ].map((url) => ({ url })),
])("rejects malformed or unsafe authorization responses %#", async (raw) => {
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(Response.json(raw)));
  await expect(client.connectTeamGitHub("ws", 12)).rejects.toThrow("Invalid GitHub");
});
