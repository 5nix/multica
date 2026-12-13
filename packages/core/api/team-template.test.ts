// @vitest-environment node
import { afterEach, expect, it, vi } from "vitest";
import { ApiClient } from "./client";
import { setApiRequestObserver } from "./request-observer";
import { setSchemaLogger } from "./schema";
import { noopLogger } from "../logger";

const log = vi.fn();
const logger = { info: log, warn: log, error: log, debug: log };
const api = new ApiClient("https://example.test", { logger });
const row = { runtime_id: "node", runtime_name: "private-node", model: "model", thinking_level: "" };
const change = { expected_user_id: "user", version: 0, approved: true, fingerprint: "private-hash" } as const;
const snapshot = {
  version: 0, approved: false, eligible: true, fingerprint: change.fingerprint,
  instructions: "private-text", rows: [row],
};

afterEach(() => {
  vi.unstubAllGlobals();
  setApiRequestObserver(null);
  setSchemaLogger(noopLogger);
  log.mockClear();
});

it("reads and approves the exact snapshot in an explicit workspace without recording it", async () => {
  const request = vi.fn<typeof fetch>().mockResolvedValueOnce(Response.json(snapshot))
    .mockResolvedValueOnce(new Response(null, { status: 204 }));
  vi.stubGlobal("fetch", request);
  setApiRequestObserver({ onStart: log, onEnd: log });
  const signal = new AbortController().signal;
  await expect(api.getTeamTemplate("ws", "private/a", signal)).resolves.toEqual(snapshot);
  await api.setTeamTemplate("ws", "private/a", change);
  expect(request).toHaveBeenCalledTimes(2);
  for (const [url, init] of request.mock.calls) {
    expect(url).toBe("https://example.test/api/team/v1/agents/private%2Fa/template");
    expect(init).toMatchObject({ redirect: "error", headers: { "X-Workspace-ID": "ws", "X-Workspace-Slug": "" } });
  }
  expect(request.mock.calls[0]?.[1]).toMatchObject({ cache: "no-store", signal });
  expect(request.mock.calls[1]?.[1]).toMatchObject({ method: "PUT", body: JSON.stringify(change) });
  expect(JSON.stringify(log.mock.calls)).not.toMatch(/private[-%/]/);
});

it.each([null, { eligible: false }, { version: -1 }, { version: 0.1 }, { rows: [] },
  { rows: [row, { ...row, model: null }] }, { fingerprint: " " }, { instructions: null },
  { instructions: "  " }, { rows: Array(33).fill(row) }, { approved: true },
  { error: "private-error" }, { approved: "false" }])("rejects malformed snapshots without logging details %#", async (over) => {
  setSchemaLogger(logger);
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(Response.json({ ...snapshot, ...over }, { status: over ? 200 : 206 })));
  await expect(api.getTeamTemplate("ws", "private-agent")).rejects.toThrow();
  expect(JSON.stringify(log.mock.calls)).not.toMatch(/private[-%/]/);
});

it("allows withdrawal without details and requires 204", async () => {
  const data = { version: 3, approved: false, eligible: false };
  const request = vi.fn<typeof fetch>().mockResolvedValueOnce(Response.json(data)).mockResolvedValueOnce(Response.json({}));
  vi.stubGlobal("fetch", request);
  await expect(api.getTeamTemplate("ws", "a")).resolves.toEqual(data);
  const revoke = { version: 3, approved: false, expected_user_id: "user" } as const;
  await expect(api.setTeamTemplate("ws", "a", revoke)).rejects.toThrow();
  expect(request.mock.calls[1]?.[1]?.body).toEqual(JSON.stringify(revoke));
});

it.each([403, 409])("never replays or records a rejected decision %i", async (status) => {
  const request = vi.fn().mockResolvedValue(Response.json({ error: "CSRF validation failed" }, { status }));
  vi.stubGlobal("fetch", request);
  setApiRequestObserver({ onStart: log, onEnd: log });
  await expect(api.setTeamTemplate("ws", "private-agent", change)).rejects.toMatchObject({ status });
  expect(request).toHaveBeenCalledTimes(1);
  expect(JSON.stringify(log.mock.calls)).not.toMatch(/private-|CSRF/);
});

it("rejects missing scope, empty approval fingerprints and invalid versions before sending", async () => {
  const request = vi.fn();
  vi.stubGlobal("fetch", request);
  await expect(api.getTeamTemplate("", "agent")).rejects.toThrow();
  await expect(api.setTeamTemplate("ws", "agent", { ...change, fingerprint: "" })).rejects.toThrow();
  await expect(api.setTeamTemplate("ws", "agent", { ...change, version: -1 })).rejects.toThrow();
  expect(request).not.toHaveBeenCalled();
});

it("keeps server error text and malformed JSON out of query errors", async () => {
  vi.stubGlobal("fetch", vi.fn().mockResolvedValueOnce(Response.json({ error: "private-text" }, { status: 409 }))
    .mockResolvedValueOnce(new Response("private-text")));
  await expect(api.getTeamTemplate("ws", "a")).rejects.toMatchObject({ status: 409, body: undefined });
  await expect(api.getTeamTemplate("ws", "a")).rejects.not.toThrow(/private-text/);
});
