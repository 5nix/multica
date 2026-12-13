// @vitest-environment node
import { afterEach, expect, it, vi } from "vitest";
import { setApiRequestObserver } from "./request-observer";
import { ApiClient } from "./client";
import type { TeamFile, TeamFileScope } from "./index";

const origin = "https://api.example.test";
const api = new ApiClient(origin);
const scope: TeamFileScope = { kind: "project", project_id: "p&1" };
const file: TeamFile = { id: "f/1", name: "private #1.txt", size: 3, scope };
const collection = `${origin}/api/team/v1/files?kind=project&project_id=p%261`;
const item = `${origin}/api/team/v1/files/f%2F1`;

afterEach(() => { vi.unstubAllGlobals(); setApiRequestObserver(null); });

function mockRequest(response: Response) {
  const request = vi.fn<typeof fetch>().mockResolvedValue(response);
  vi.stubGlobal("fetch", request);
  return (method: string, url: string) => {
    expect(request).toHaveBeenCalledTimes(1);
    const [actualUrl, init] = request.mock.calls[0]!;
    expect(actualUrl).toBe(url);
    expect(init?.method ?? "GET").toBe(method);
    expect(init?.headers).toMatchObject({ "X-Workspace-ID": "ws", "X-Workspace-Slug": "" });
    return init;
  };
}

it("lists project files and preserves valid rows alongside malformed or unknown scopes", async () => {
  const check = mockRequest(Response.json({
    files: [file, null, { ...file, size: "3" }, { ...file, scope: { kind: "future" } }],
    can_write: true,
  }));
  expect(await api.listTeamFiles("ws", scope)).toEqual({ files: [file], can_write: true });
  check("GET", collection);
});

it.each([null, { files: {}, can_write: true }, { files: [], can_write: "true" }])(
  "defaults to read-only for malformed lists (%j)", async (body) => {
    const check = mockRequest(Response.json(body));
    expect(await api.listTeamFiles("ws", { kind: "personal" })).toEqual({ files: [], can_write: false });
    check("GET", `${origin}/api/team/v1/files?kind=personal`);
  },
);

it("does not grant per-file management on an unknown permission", async () => {
  mockRequest(Response.json({ files: [{ ...file, can_manage: "yes" }, file], can_write: true }));
  const { files } = await api.listTeamFiles("ws", scope);
  expect(files.map((item) => item.can_manage === true)).toEqual([false, false]);
});

it("uploads the file in multipart form and lets fetch set the boundary", async () => {
  const check = mockRequest(Response.json(file));
  const input = new File(["abc"], file.name);
  expect(await api.uploadTeamFile("ws", scope, input)).toEqual(file);
  const init = check("POST", collection);
  expect(new Headers(init?.headers).has("Content-Type")).toBe(false);
  expect(init?.body).toBeInstanceOf(FormData);
  if (init?.body instanceof FormData) expect(init.body.get("file")).toBe(input);
});

it("downloads binary content by ID", async () => {
  const check = mockRequest(new Response(new Uint8Array([0, 255])));
  const blob = await api.downloadTeamFile("ws", file.id);
  expect(blob).toBeInstanceOf(Blob);
  expect(new Uint8Array(await blob.arrayBuffer())).toEqual(new Uint8Array([0, 255]));
  check("GET", item);
});

it("patches with the destination scope itself", async () => {
  const destination: TeamFileScope = { kind: "public" };
  const moved = { ...file, scope: destination };
  const check = mockRequest(Response.json(moved));
  expect(await api.moveTeamFile("ws", file.id, destination)).toEqual(moved);
  expect(check("PATCH", item)?.body).toBe(JSON.stringify(destination));
});

it("falls back to empty metadata for malformed upload and move responses", async () => {
  const fallback = { id: "", name: "", size: 0, scope };
  mockRequest(Response.json({ id: 42 }));
  expect(await api.uploadTeamFile("ws", scope, new File([], file.name))).toEqual(fallback);
  mockRequest(Response.json(null));
  expect(await api.moveTeamFile("ws", file.id, scope)).toEqual(fallback);
});

it("deletes by ID without requiring response content", async () => {
  const check = mockRequest(new Response(null, { status: 204 }));
  await expect(api.deleteTeamFile("ws", file.id)).resolves.toBeUndefined();
  check("DELETE", item);
});

const task = {
  id: "4ffe7452-efd7-4a2c-86f3-2a36142e1a31",
  agent_name: "Writer",
  version: "opaque/+==",
  selected: false,
};
const change = { expected_user_id: "user", version: task.version, selected: true };
const tasksUrl = item + "/tasks";

it("lists tasks in the explicit workspace without caching grants", async () => {
  const check = mockRequest(Response.json({ tasks: [task] }));
  await expect(api.listTeamFileTasks("ws", file.id)).resolves.toEqual([task]);
  expect(check("GET", tasksUrl)?.cache).toBe("no-store");
});

it.each([
  null, {}, { tasks: null }, { tasks: [task], error: "Denied" }, { tasks: [{ ...task, expired: true }] }, { tasks: [task, null] }, { tasks: [task, task] },
  { tasks: [{ ...task, id: "bad" }] }, { tasks: [{ ...task, agent_name: " " }] },
  { tasks: [{ ...task, version: "" }] }, { tasks: [{ ...task, selected: "false" }] },
])("rejects the entire malformed task list (%j)", async (body) => {
  mockRequest(Response.json(body));
  await expect(api.listTeamFileTasks("ws", file.id)).rejects.toThrow();
});

it("sends the selected state, expected user and opaque version once", async () => {
  const check = mockRequest(new Response(null, { status: 204 }));
  await expect(api.setTeamFileTask("ws", file.id, task.id, change)).resolves.toBeUndefined();
  const init = check("PUT", tasksUrl + "/" + task.id);
  expect(JSON.parse(String(init?.body))).toEqual(change);
  expect(init?.redirect).toBe("error");
});

it.each([403, 404, 409])("does not replay rejected file grants (%i)", async (status) => {
  const check = mockRequest(Response.json({ error: "CSRF validation failed" }, { status }));
  await expect(api.setTeamFileTask("ws", file.id, task.id, change)).rejects.toMatchObject({ status });
  check("PUT", tasksUrl + "/" + task.id);
});

it("requires explicit confirmation even on a successful HTTP response", async () => {
  mockRequest(Response.json({}));
  await expect(api.setTeamFileTask("ws", file.id, task.id, change)).rejects.toThrow();
});

it("does not retry a rejected task read in the background", async () => {
  const check = mockRequest(Response.json({ error: "CSRF validation failed" }, { status: 403 }));
  await expect(api.listTeamFileTasks("ws", file.id)).rejects.toMatchObject({ status: 403 });
  check("GET", tasksUrl);
});

it("rejects incomplete task responses even if the rows validate", async () => {
  mockRequest(Response.json({ tasks: [task] }, { status: 206 }));
  await expect(api.listTeamFileTasks("ws", file.id)).rejects.toThrow();
});

it("keeps authenticated previews out of recordings and rejects redirects", async () => {
  const log = vi.fn();
  const client = new ApiClient(origin, { logger: { info: log, warn: log, error: log, debug: log } });
  const observer = vi.fn();
  setApiRequestObserver({ onStart: observer, onEnd: observer });
  const signal = new AbortController().signal;
  const check = mockRequest(new Response(new Uint8Array([1, 2, 3]), {
    headers: { "Content-Type": "application/octet-stream" },
  }));
  const blob = await client.downloadTeamFile("ws", file.id, { signal, size: 3 });
  expect(blob.size).toBe(3);
  expect(observer).not.toHaveBeenCalled();
  expect(JSON.stringify(log.mock.calls)).not.toContain("f%2F1");
  expect(check("GET", item)).toMatchObject({ cache: "no-store", redirect: "error", signal });
});

it.each([
  [200, "text/html", "abc"],
  [206, "application/octet-stream", "abc"],
  [200, "application/octet-stream", "ab"],
  [200, "application/octet-stream", "abcd"],
] as const)("rejects unexpected preview responses %#", async (status, type, body) => {
  mockRequest(new Response(body, { status, headers: { "Content-Type": type } }));
  await expect(api.downloadTeamFile("ws", file.id, { size: 3, signal: new AbortController().signal })).rejects.toThrow();
});

it("cancels an oversized preview without waiting for the rest of the stream", async () => {
  const cancel = vi.fn();
  const body = new ReadableStream({
    start(controller) { controller.enqueue(new Uint8Array(4)); },
    cancel,
  });
  mockRequest(new Response(body, { headers: { "Content-Type": "application/octet-stream" } }));
  await expect(api.downloadTeamFile("ws", file.id, { size: 3, signal: new AbortController().signal })).rejects.toThrow();
  expect(cancel).toHaveBeenCalledTimes(1);
});

it("preserves recorder refusal without exposing project or file IDs", async () => {
  const refuse = vi.fn(() => "recording in progress");
  const observer = vi.fn();
  setApiRequestObserver({ refuse, onStart: observer, onEnd: observer });
  const fetch = vi.fn();
  vi.stubGlobal("fetch", fetch);
  await expect(api.downloadTeamFile("ws", file.id)).rejects.toThrow("recording in progress");
  await expect(api.listTeamFiles("ws", scope)).rejects.toThrow("recording in progress");
  await expect(api.deleteTeamFile("ws", file.id)).rejects.toThrow("recording in progress");
  expect(fetch).not.toHaveBeenCalled();
  expect(observer).not.toHaveBeenCalled();
  expect(refuse.mock.calls).toHaveLength(3);
  expect(JSON.stringify(refuse.mock.calls)).not.toMatch(/f%2F1|p%261/);
});
