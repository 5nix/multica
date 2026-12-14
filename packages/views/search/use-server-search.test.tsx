import { act, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const index = vi.hoisted(() => ({
  useSearchAccessRevision: vi.fn(() => 0),
  isLocalSearchReady: vi.fn(() => false),
  searchIssues: vi.fn(),
  searchProjects: vi.fn(),
}));
vi.mock("@multica/core/search-index", () => index);
vi.mock("@multica/core/paths", () => ({ useCurrentWorkspace: () => ({ issue_prefix: "MUL" }) }));

import { isWorkspaceIdentifier, useServerSearch } from "./use-server-search";

beforeEach(() => {
  vi.useFakeTimers();
  vi.clearAllMocks();
  index.useSearchAccessRevision.mockReturnValue(0);
  index.isLocalSearchReady.mockReturnValue(false);
  index.searchIssues.mockResolvedValue({ issues: [] });
  index.searchProjects.mockResolvedValue({ projects: [] });
});
afterEach(() => vi.useRealTimers());

describe("isWorkspaceIdentifier", () => {
  it.each([
    ["MUL-123", true],
    ["mul-7", true],
    ["MUL-", false],
    ["MUL-0", false],
    ["MUL-12a", false],
    ["MUL-1234567890", false],
    ["ABC-123", false],
    ["MULX-1", false],
    ["123", false],
  ])("%s → %s", (q, want) => {
    expect(isWorkspaceIdentifier(q, "MUL")).toBe(want);
  });

  it("never matches without a workspace prefix", () => {
    expect(isWorkspaceIdentifier("MUL-1", undefined)).toBe(false);
    expect(isWorkspaceIdentifier("MUL-1", "")).toBe(false);
  });
});

describe("server search debounce", () => {
  it("sends a full identifier without waiting", async () => {
    renderHook(() => useServerSearch("MUL-123", { projects: false }));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(index.searchIssues).toHaveBeenCalledWith(expect.objectContaining({ q: "MUL-123" }));
  });

  it.each(["MUL-", "ABC-123", "123"])("debounces %s", async (q) => {
    renderHook(() => useServerSearch(q, { projects: false }));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(299);
    });
    expect(index.searchIssues).not.toHaveBeenCalled();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1);
    });
    expect(index.searchIssues).toHaveBeenCalledWith(expect.objectContaining({ q }));
  });
});

it("clears unchanged hits on access changes, ignores late responses and restores access", async () => {
  const hits = { issues: [{ id: "i" }] };
  index.searchIssues.mockResolvedValue(hits);
  index.searchProjects.mockResolvedValue({ projects: [{ id: "p" }] });
  const { result, rerender } = renderHook(() => useServerSearch("needle", { projects: true }));
  const advance = () => act(async () => { await vi.advanceTimersByTimeAsync(300); });
  await advance();
  expect(result.current.results.issues).toEqual(hits.issues);
  let finish!: (value: typeof hits) => void;
  index.searchIssues.mockReturnValueOnce(new Promise((resolve) => { finish = resolve; }));
  index.useSearchAccessRevision.mockReturnValue(1);
  rerender();
  expect(result.current.results.issues).toEqual([]);
  expect(result.current.results.projects).toEqual([]);
  await advance();
  index.searchIssues.mockResolvedValueOnce({ issues: [] });
  index.searchProjects.mockResolvedValueOnce({ projects: [] });
  index.useSearchAccessRevision.mockReturnValue(2);
  rerender();
  await advance();
  await act(async () => finish(hits));
  expect(result.current.results.issues).toEqual([]);
  expect(index.searchIssues.mock.calls[1]![0].signal.aborted).toBe(true);
  index.useSearchAccessRevision.mockReturnValue(3);
  rerender();
  await advance();
  expect(result.current.results.issues).toEqual(hits.issues);
});
