// @vitest-environment node
import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiClient } from "../api/client";
import { teamQuotaOptions, teamQuotaUsageOptions } from "./queries";
import { parseTeamQuota, parseTeamQuotaUsage } from "./team-quota-schema";

afterEach(() => vi.unstubAllGlobals());

describe("team quota", () => {
  it("scopes both queries and requests to the selected workspace", async () => {
    for (const options of [teamQuotaOptions, teamQuotaUsageOptions]) {
      expect(options("a", "viewer").queryKey).not.toEqual(options("a", "other").queryKey);
      expect(options("a", "").enabled).toBe(false);
    }
    const fetchMock = vi.fn().mockImplementation(async () => Response.json({}));
    vi.stubGlobal("fetch", fetchMock);
    const client = new ApiClient("https://example.test");
    expect(await client.getTeamQuota("a")).toEqual({ subscriptions: [], can_view_usage: false });
    expect(await client.getTeamQuotaUsage("b")).toEqual({ usage: [] });
    for (const [index, id] of ["a", "b"].entries()) {
      const headers = new Headers(fetchMock.mock.calls[index]?.[1]?.headers);
      expect(headers.get("X-Workspace-ID")).toBe(id);
      expect(headers.get("X-Workspace-Slug")).toBeFalsy();
    }
    expect(teamQuotaOptions("a", "viewer").queryKey).not.toEqual(teamQuotaOptions("b", "viewer").queryKey);
    expect(teamQuotaUsageOptions("a", "viewer").queryKey).not.toEqual(teamQuotaOptions("a", "viewer").queryKey);
  });

  it("drops malformed fields and never infers exhaustion from an unknown state", () => {
    const sample = {
      group: "pro",
      state: "future",
      kind: "new",
      remaining_percent: 0,
      observed_at: "2026-01-01T00:00:00Z",
      expires_at: "2026-01-01T00:15:00Z",
    };
    const parsed = parseTeamQuota({
      can_view_usage: "true",
      subscriptions: [null, { alias: "One", provider: "agy", windows: [
        sample, { ...sample, resets_at: "bad" }, false,
      ] }],
    });
    expect(parsed.can_view_usage).toBe(false);
    expect(parsed.subscriptions).toHaveLength(1);
    expect(parsed.subscriptions[0]?.windows).toEqual([{
      ...sample, state: "unknown", kind: "other", remaining_percent: undefined,
    }]);
    expect(parseTeamQuotaUsage({ usage: [{ input_tokens: -1 }, "bad"] })).toEqual({ usage: [] });
  });
});
