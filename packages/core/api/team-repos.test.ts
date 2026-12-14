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

const task = {
  id: "4ffe7452-efd7-4a2c-86f3-2a36142e1a31", agent_name: "Reader", version: "v/1+", selected: true,
};
const change = { expected_user_id: "user", version: task.version, selected: false };

it("reads and revokes one repository on one task without caching or following redirects", async () => {
  const request = vi.fn<typeof fetch>()
    .mockResolvedValueOnce(Response.json({ tasks: [task] }))
    .mockResolvedValueOnce(new Response(null, { status: 204 }));
  vi.stubGlobal("fetch", request);
  const signal = new AbortController().signal;
  expect(await client.listTeamRepositoryTasks("w", 12, 34, signal)).toEqual([task]);
  await client.setTeamRepositoryTask("w", 12, 34, task.id, change);
  const base = "https://example.test/api/team/v1/repositories/12/tasks";
  expect(request.mock.calls[0]?.[0]).toBe(base + "?repository_id=34");
  expect(request.mock.calls[0]?.[1]).toMatchObject({ cache: "no-store", signal });
  expect(request.mock.calls[1]?.[0]).toBe(base + "/" + task.id + "?repository_id=34");
  expect(request.mock.calls[1]?.[1]).toMatchObject({ method: "PUT", body: JSON.stringify(change) });
  for (const [, init] of request.mock.calls) {
    expect(init).toMatchObject({ redirect: "error", headers: { "X-Workspace-ID": "w", "X-Workspace-Slug": "" } });
  }
});

it.each([403, 404, 409, 200])("never replays or accepts an unconfirmed repository write (%i)", async (status) => {
  const request = vi.fn().mockResolvedValue(Response.json({ error: "CSRF validation failed" }, { status }));
  vi.stubGlobal("fetch", request);
  await expect(client.setTeamRepositoryTask("w", 12, 34, task.id, change)).rejects.toThrow();
  expect(request).toHaveBeenCalledTimes(1);
});

it.each([[task, task], [task, null], [{ ...task, selected: "yes" }]])("rejects invalid repository task snapshots", async (...tasks) => {
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(Response.json({ tasks })));
  await expect(client.listTeamRepositoryTasks("w", 12, 34)).rejects.toThrow();
});

it("keeps private searches and grants out of logs and the development recorder", async () => {
  const { setApiRequestObserver } = await import("./request-observer");
  const log = vi.fn();
  const api = new ApiClient("https://example.test", { logger: { info: log, error: log, warn: log, debug: log } });
  vi.stubGlobal("fetch", vi.fn()
    .mockResolvedValueOnce(Response.json({ repositories: [], next_cursor: "" }))
    .mockResolvedValueOnce(Response.json({ error: "private-message" }, { status: 409 })));
  setApiRequestObserver({ onStart: log, onEnd: log });
  try {
    await api.listTeamRepositories("w", 12, "private-search");
    await expect(api.setTeamRepositoryTask("w", 12, 34, task.id, change)).rejects.toMatchObject({ status: 409 });
    const output = JSON.stringify(log.mock.calls);
    for (const value of ["private-search", "private-message", task.id, task.version, "repository_id"]) {
      expect(output).not.toContain(value);
    }
  } finally {
    setApiRequestObserver(null);
  }
});

it("cancels private repository searches with their picker and never replays a denied search", async () => {
  const request = vi.fn<typeof fetch>().mockResolvedValue(Response.json({ error: "CSRF validation failed" }, { status: 403 }));
  vi.stubGlobal("fetch", request);
  const signal = new AbortController().signal;
  await expect(client.listTeamRepositories("w", 12, "private", "", signal)).rejects.toMatchObject({ status: 403 });
  expect(request).toHaveBeenCalledTimes(1);
  expect(request.mock.calls[0]?.[1]).toMatchObject({ signal, cache: "no-store", redirect: "error" });
});

it("offers only matching credential-free GitHub URLs for project links", async () => {
  const valid = "https://github.com/alice/sample";
  const urls = [valid, null, 42, "https://example.org/alice/sample", "https://name@github.com/alice/sample", valid + "?secret", valid + "/other", valid + "#ref", "https://github.com/alice/.."];
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(Response.json({
    repositories: urls.map((project_url, i) => ({ id: i + 1, name: "sample", project_url })),
  })));
  const page = await client.listTeamRepositories("w", 12);
  expect(page.repositories).toHaveLength(urls.length);
  expect(page.repositories.map((r) => r.project_url)).toEqual(urls.map((_, i) => i === 0 ? valid : undefined));
});
