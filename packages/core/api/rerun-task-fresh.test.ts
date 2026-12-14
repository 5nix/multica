// @vitest-environment node
import { afterEach, expect, it, vi } from "vitest";
import { ApiClient } from "./client";

const api = new ApiClient("https://api.example.test");
afterEach(() => vi.unstubAllGlobals());

it("keeps ordinary retries on the issue and posts fresh only to the selected run", async () => {
  const request = vi.fn<typeof fetch>().mockImplementation(async () =>
    Response.json({ id: "new", status: "future", extra: true }, { status: 202 }),
  );
  vi.stubGlobal("fetch", request);
  await api.rerunIssue("issue", "old");
  await expect(api.rerunTaskFresh("ws", "old/run")).resolves.toMatchObject({ id: "new" });
  expect(request.mock.calls).toMatchObject([
    ["https://api.example.test/api/issues/issue/rerun", {
      method: "POST", body: JSON.stringify({ task_id: "old" }),
    }],
    ["https://api.example.test/api/tasks/old%2Frun/rerun", {
      method: "POST", body: JSON.stringify({ fresh: true }),
      headers: { "X-Workspace-ID": "ws", "X-Workspace-Slug": "" },
    }],
  ]);
});

it.each([null, {}, { id: 2 }, { id: " " }, { id: "old" }])("rejects unconfirmed reruns without replaying %j", async (raw) => {
  const request = vi.fn(async () => Response.json(raw));
  vi.stubGlobal("fetch", request);
  await expect(api.rerunTaskFresh("ws", "old")).rejects.toThrow("Invalid fresh rerun response");
  expect(request).toHaveBeenCalledTimes(1);
});

it("preserves dispatch refusals without a second request", async () => {
  const body = { reason_code: "invocation_not_allowed" };
  const request = vi.fn(async () => Response.json(body, { status: 403 }));
  vi.stubGlobal("fetch", request);
  await expect(api.rerunTaskFresh("ws", "old")).rejects.toMatchObject({ status: 403, body });
  expect(request).toHaveBeenCalledTimes(1);
});
