// @vitest-environment node
import { afterEach, expect, it, vi } from "vitest";
import { ApiClient } from "./client";

const client = new ApiClient("https://example.test");
afterEach(() => vi.unstubAllGlobals());

it("does not expose malformed installations as editable defaults", async () => {
  const account = {
    id: 12, account: "example", source: "personal", all: false,
    installation_all: true, selected: [22], version: 4,
  };
  const request = vi.fn<typeof fetch>()
    .mockResolvedValueOnce(Response.json({ installations: [
      null, account, { ...account, source: "future" }, { ...account, version: -1 },
      { ...account, selected: [false] }, { ...account, id: 1e18 },
    ] }))
    .mockResolvedValueOnce(Response.json({ installations: 1 }));
  vi.stubGlobal("fetch", request);
  expect(await client.listTeamInstallations("w")).toEqual({ installations: [account] });
  expect(await client.listTeamInstallations("w")).toEqual({ installations: [] });
});

it("scopes search and versioned selection to one installation and workspace", async () => {
  const request = vi.fn<typeof fetch>()
    .mockResolvedValueOnce(Response.json({ repositories: [{ id: 5, name: "project" }, null], next_cursor: 1 }))
    .mockResolvedValueOnce(new Response(null, { status: 204 }));
  vi.stubGlobal("fetch", request);
  expect(await client.listTeamRepositories("w", 12, "one & two", "next/page"))
    .toEqual({ repositories: [{ id: 5, name: "project" }], next_cursor: "" });
  const change = { version: 6, change: "select", ids: [5] } as const;
  await client.updateTeamRepositories("w", 12, { ...change, ids: [5] });
  expect(request.mock.calls[0]?.[0]).toBe("https://example.test/api/team/v1/repositories/12?q=one+%26+two&cursor=next%2Fpage");
  expect(request.mock.calls[1]?.[1]?.method).toBe("PUT");
  expect(JSON.parse(String(request.mock.calls[1]?.[1]?.body))).toEqual(change);
  for (const [, init] of request.mock.calls) {
    expect(init?.headers).toMatchObject({ "X-Workspace-ID": "w", "X-Workspace-Slug": "" });
  }
});

it("only accepts an explicit GitHub marker and ignores supplied destinations", async () => {
  const item = {
    id: 42, source: "organization", account: "octo", all: false,
    installation_all: false, selected: [], version: 1,
  };
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(Response.json({ installations: [
    { ...item, github_installation: "true", settings_url: "https://example.test" },
    { ...item, id: 43, github_installation: true, settings_url: "https://example.test" },
  ] })));
  expect(await client.listTeamInstallations("w")).toEqual({
    installations: [item, { ...item, id: 43, github_installation: true }],
  });
});
