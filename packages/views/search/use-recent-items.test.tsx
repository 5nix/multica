import { type ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { ApiError } from "@multica/core/api/client";
import { useRecentItems } from "./use-recent-items";

const read = vi.hoisted(() => vi.fn());
const list = vi.hoisted(() => vi.fn());
vi.mock("@multica/core/api", () => ({ api: { getIssue: read, listProjects: list } }));
vi.mock("@multica/core/auth", () => ({ useAuthStore: () => "user" }));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws" }));
vi.mock("@multica/core/permissions", () => ({ useIsGuest: () => false }));
vi.mock("@multica/core/issues/stores", () => ({
  selectRecentIssues: vi.fn(),
  useRecentIssuesStore: () => [{ id: "i", visitedAt: 1 }],
}));
vi.mock("@multica/core/command-bar", () => ({
  selectRecentVisits: vi.fn(),
  useRecentVisitsStore: () => [{ type: "project", id: "p", visitedAt: 2 }],
}));

it("hides refused recent issues and projects until access returns", async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const issue = { id: "i" };
  read.mockResolvedValue(issue);
  list.mockResolvedValue({ projects: [{ id: "p" }] });
  const { result, unmount } = renderHook(() => useRecentItems(true), {
    wrapper: ({ children }: { children: ReactNode }) => <QueryClientProvider client={client}>{children}</QueryClientProvider>,
  });
  const refresh = () => act(async () => {
    await client.invalidateQueries();
  });
  try {
    await waitFor(() => expect(result.current).toHaveLength(2));
    read.mockRejectedValueOnce(new Error("offline"));
    await refresh();
    expect(result.current).toHaveLength(2);
    list.mockResolvedValueOnce({ projects: [] });
    read.mockRejectedValueOnce(new ApiError("missing", 404, "Not Found"));
    await refresh();
    await waitFor(() => expect(result.current).toHaveLength(0));
    list.mockRejectedValueOnce(new Error("still offline"));
    read.mockRejectedValueOnce(new Error("still offline"));
    await refresh();
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(result.current).toHaveLength(0);
    await refresh();
    await waitFor(() => expect(result.current).toHaveLength(2));
  } finally {
    unmount();
    client.clear();
  }
});
