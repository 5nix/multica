// @vitest-environment node
import { afterEach, expect, it, vi } from "vitest";
import { MAX_AGENT_FALLBACK_ROWS } from "../agents/draft";
import { ApiClient } from "./client";

const api = new ApiClient("https://api.example.test");
const row = { runtime_id: "r", model: "", thinking_level: "future" };
const config = { version: 0, rows: [row] };
afterEach(() => vi.unstubAllGlobals());

it("round-trips ordered rows with explicit workspace and server versions", async () => {
  const next = { version: 1, rows: [{ ...row, runtime_id: "b" }, row] };
  const request = vi.fn<typeof fetch>()
    .mockResolvedValueOnce(Response.json({ ...config, future: true }))
    .mockResolvedValueOnce(Response.json(next));
  vi.stubGlobal("fetch", request);
  expect(await api.getTeamFallback("ws", "a/b")).toEqual(config);
  const input = { ...next, version: 0 };
  expect(await api.updateTeamFallback("ws", "a/b", input)).toEqual(next);
  for (const [url, init] of request.mock.calls) {
    expect(url).toBe("https://api.example.test/api/team/v1/agents/a%2Fb/fallback");
    expect(init?.headers).toMatchObject({ "X-Workspace-ID": "ws", "X-Workspace-Slug": "" });
  }
  expect(request.mock.calls[0]?.[1]?.method ?? "GET").toBe("GET");
  expect(request.mock.calls[1]?.[1]).toMatchObject({ method: "PUT", body: JSON.stringify(input) });
});

it("reads unavailable counts but sends only the visible rows and version", async () => {
  const snapshot = { ...config, unavailable_rows: 2 };
  const request = vi.fn<typeof fetch>()
    .mockResolvedValueOnce(Response.json(snapshot))
    .mockResolvedValueOnce(Response.json({ ...config, version: 1 }));
  vi.stubGlobal("fetch", request);
  const loaded = await api.getTeamFallback("ws", "a");
  expect(loaded).toEqual(snapshot);
  await api.updateTeamFallback("ws", "a", loaded);
  expect(request.mock.calls[1]?.[1]?.body).toBe(JSON.stringify(config));
});

it.each([null, { rows: [row] }, { version: -1, rows: [row] }, { version: 1, rows: [] },
  ...[0, -1, 1.5, "1", MAX_AGENT_FALLBACK_ROWS].map((unavailable_rows) => ({ ...config, unavailable_rows })),
  { version: 1, rows: [row, { ...row, model: false }] }])("rejects incomplete snapshots %j", async (raw) => {
  vi.stubGlobal("fetch", vi.fn(async () => Response.json(raw)));
  await expect(api.getTeamFallback("ws", "a")).rejects.toThrow("Invalid fallback");
  await expect(api.updateTeamFallback("ws", "a", config)).rejects.toThrow("Invalid fallback");
});

it("preserves conflict status", async () => {
  vi.stubGlobal("fetch", vi.fn(async () => Response.json({}, { status: 409 })));
  await expect(api.updateTeamFallback("ws", "a", config)).rejects.toMatchObject({ status: 409 });
});

it("scopes the run trace, strips extra fields and tolerates newer statuses", async () => {
  const request = vi.fn<typeof fetch>().mockResolvedValueOnce(Response.json({
    attempts: [
      { attempt: 2, status: "future", candidates: [row], selection: { row: 2, name: "Node", runtime_id: "r" } },
      { attempt: 1, status: "failed", selection: { row: -1, name: "Invalid" } },
    ],
  }));
  vi.stubGlobal("fetch", request);
  expect(await api.getTeamFallbackTrace("ws", "a/b")).toEqual({
    attempts: [
      { attempt: 2, status: "unknown", waiting: false, selection: { row: 2, name: "Node", model: "", thinking_level: "" } },
      { attempt: 1, status: "failed", waiting: false, selection: null },
    ],
  });
  const [url, init] = request.mock.calls[0]!;
  expect(url).toBe("https://api.example.test/api/team/v1/tasks/a%2Fb/fallback");
  expect(init?.headers).toMatchObject({ "X-Workspace-ID": "ws", "X-Workspace-Slug": "" });
});

it.each([null, {}, { attempts: [{ attempt: 0 }] }, { attempts: Array(9).fill({ attempt: 1 }) }])(
  "ignores malformed traces %j", async (raw) => {
    vi.stubGlobal("fetch", vi.fn(async () => Response.json(raw)));
    expect(await api.getTeamFallbackTrace("ws", "run")).toBeNull();
  },
);

it("keeps only known reasons for visible failed attempts", async () => {
  const failed = { status: "failed", selection: { row: 1, name: "Node" }, reason: "quota" };
  const attempts = [
    failed, { ...failed, reason: "offline" }, { ...failed, reason: "login_expired" },
    { ...failed, reason: "transient" }, { ...failed, reason: "private@example.test" },
    { ...failed, selection: null }, { ...failed, waiting: true }, { ...failed, status: "running" },
  ].map((entry, index) => ({ ...entry, attempt: index + 1 }));
  vi.stubGlobal("fetch", vi.fn(async () => Response.json({ attempts })));
  const trace = await api.getTeamFallbackTrace("ws", "run");
  expect(trace?.attempts.map((entry) => entry.reason)).toEqual([
    "quota", "offline", "login_expired", "transient", undefined, undefined, undefined, undefined,
  ]);
});

it("keeps upgrade hints only for visible queued selections with explicit waiting false", async () => {
  const queued = { status: "queued", waiting: false, selection: { row: 1, name: "Node" } };
  const upgrade = { ...queued, waiting_for_upgrade: true };
  const attempts = [
    upgrade, queued, { ...upgrade, waiting_for_upgrade: "true" }, { ...upgrade, waiting: true },
    { ...upgrade, selection: null }, { ...upgrade, status: "deferred" },
    { ...upgrade, waiting: undefined }, { ...upgrade, selection: { row: 0, name: "Invalid" } },
  ].map((entry, index) => ({ ...entry, attempt: index + 1 }));
  vi.stubGlobal("fetch", vi.fn(async () => Response.json({ attempts })));
  const trace = await api.getTeamFallbackTrace("ws", "run");
  expect(trace?.attempts.map((entry) => entry.waiting_for_upgrade)).toEqual([
    true, undefined, undefined, undefined, undefined, undefined, undefined, undefined,
  ]);
});
