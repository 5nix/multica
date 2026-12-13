// @vitest-environment node
import { afterEach, expect, it, vi } from "vitest";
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

it.each([null, { rows: [row] }, { version: -1, rows: [row] }, { version: 1, rows: [] },
  { version: 1, rows: [row, { ...row, model: false }] }])("rejects incomplete snapshots %j", async (raw) => {
  vi.stubGlobal("fetch", vi.fn(async () => Response.json(raw)));
  await expect(api.getTeamFallback("ws", "a")).rejects.toThrow("Invalid fallback");
  await expect(api.updateTeamFallback("ws", "a", config)).rejects.toThrow("Invalid fallback");
});

it("preserves conflict status", async () => {
  vi.stubGlobal("fetch", vi.fn(async () => Response.json({}, { status: 409 })));
  await expect(api.updateTeamFallback("ws", "a", config)).rejects.toMatchObject({ status: 409 });
});
