import type { ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { WSClient } from "@multica/core/api";
import { getLocalSearchIndex, useLocalSearchIndexSync } from "@multica/core/search-index";
import { useDocSearch } from "./use-doc-search";
import { useServerSearch } from "./use-server-search";

const api = vi.hoisted(() => ({
  searchIssues: vi.fn(),
  searchProjects: vi.fn(),
  searchDocs: vi.fn(),
}));
vi.mock("@multica/core/api", async (original) => ({ ...await original<typeof import("@multica/core/api")>(), api }));
vi.mock("@multica/core/paths", () => ({ useCurrentWorkspace: () => ({ id: "ws" }) }));

it("refreshes the same open palette on membership changes, visibility changes and reconnect without a worker", async () => {
  vi.useFakeTimers();
  const client = new QueryClient();
  const ws = new WSClient("ws://localhost");
  const on = vi.spyOn(ws, "on");
  const reconnect = vi.spyOn(ws, "onReconnect");
  const check = vi.spyOn(getLocalSearchIndex(), "revalidate");
  const hits = (visible: boolean) => {
    api.searchIssues.mockResolvedValue({ issues: visible ? [{ id: "i" }] : [] });
    api.searchProjects.mockResolvedValue({ projects: visible ? [{ id: "p" }] : [] });
    api.searchDocs.mockResolvedValue({ docs: visible ? [{ id: "d" }] : [] });
  };
  hits(true);
  const { result, rerender, unmount } = renderHook((socket) => {
    useLocalSearchIndexSync(socket, null, null, null);
    const { results } = useServerSearch("needle", { projects: true });
    const { docs } = useDocSearch("needle", true);
    return [...results.issues, ...results.projects, ...docs].map((row) => row.id);
  }, {
    initialProps: ws,
    wrapper: ({ children }: { children: ReactNode }) => <QueryClientProvider client={client}>{children}</QueryClientProvider>,
  });
  const advance = () => act(async () => { await vi.advanceTimersByTimeAsync(300); });
  try {
    await advance();
    expect(result.current).toEqual(["i", "p", "d"]);
    for (const [event, visible] of [
      ["project:access_changed", false],
      ["project:access_changed", true],
      ["autopilot:project_visibility_changed", false],
      ["reconnect", true],
    ] as const) {
      hits(visible);
      act(() => {
        if (event === "reconnect") reconnect.mock.calls[0]![0]();
        else on.mock.calls.find(([type]) => type === event)![1]({});
      });
      expect(result.current).toEqual([]);
      await advance();
      expect(result.current).toEqual(visible ? ["i", "p", "d"] : []);
    }
    hits(false);
    rerender(new WSClient("ws://localhost"));
    await advance();
    expect(result.current).toEqual([]);
    expect(check).toHaveBeenCalledTimes(5);
  } finally {
    unmount();
    client.clear();
    vi.restoreAllMocks();
    vi.useRealTimers();
  }
});
