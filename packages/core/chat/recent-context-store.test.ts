import { beforeEach, describe, expect, it } from "vitest";
import { selectRecentContexts, useRecentContextStore } from "./recent-context-store";

beforeEach(() => {
  useRecentContextStore.setState({ ownerId: null, byWorkspace: {} });
});

describe("useRecentContextStore.recordVisit", () => {
  it("keeps visits namespaced by workspace id", () => {
    const { recordVisit } = useRecentContextStore.getState();
    recordVisit("a", "ws-a", { type: "issue", id: "issue-1" });
    recordVisit("a", "ws-b", { type: "project", id: "project-1" });

    const state = useRecentContextStore.getState().byWorkspace;
    expect(state["ws-a"]?.map((e) => `${e.type}:${e.id}`)).toEqual(["issue:issue-1"]);
    expect(state["ws-b"]?.map((e) => `${e.type}:${e.id}`)).toEqual(["project:project-1"]);
  });

  it("moves the most recent visit to the front and dedupes by type and id", () => {
    const { recordVisit } = useRecentContextStore.getState();
    recordVisit("a", "ws-a", { type: "issue", id: "same-id" });
    recordVisit("a", "ws-a", { type: "project", id: "same-id" });
    recordVisit("a", "ws-a", { type: "issue", id: "same-id" });

    const keys = useRecentContextStore
      .getState()
      .byWorkspace["ws-a"]?.map((e) => `${e.type}:${e.id}`);
    expect(keys).toEqual(["issue:same-id", "project:same-id"]);
  });

  it("caps each workspace bucket at 20 entries", () => {
    const { recordVisit } = useRecentContextStore.getState();
    for (let i = 0; i < 25; i++) recordVisit("a", "ws-a", { type: "issue", id: `issue-${i}` });
    expect(useRecentContextStore.getState().byWorkspace["ws-a"]).toHaveLength(20);
  });

  it("keeps only owned references and never adopts the previous account's history", () => {
    const { recordVisit } = useRecentContextStore.getState();
    const issue = { type: "issue" as const, id: "i", subtitle: "Private title" };
    recordVisit("a", "ws-a", issue);
    recordVisit("a", "ws-b", { type: "project", id: "p" });
    const recent = (user: string | undefined, ws = "ws-a") =>
      selectRecentContexts(user, ws)(useRecentContextStore.getState());
    expect(recent("a")).toEqual([{ type: "issue", id: "i", visitedAt: expect.any(Number) }]);
    expect(recent("b")).toEqual([]);
    expect(recent(undefined)).toEqual([]);
    recordVisit("b", "ws-a", { type: "project", id: "b-project" });
    expect(recent("b").map((item) => item.id)).toEqual(["b-project"]);
    expect(recent("b", "ws-b")).toEqual([]);
    expect(recent("a")).toEqual([]);
  });

  it("discards legacy snapshots without an owner", () => {
    const migrate = useRecentContextStore.persist.getOptions().migrate;
    expect(migrate?.({ byWorkspace: { w: [{ id: "private" }] } }, 1)).toEqual({
      ownerId: null, byWorkspace: {},
    });
  });
});

describe("useRecentContextStore.forgetContext", () => {
  it("removes a single context from the workspace bucket", () => {
    const { recordVisit, forgetContext } = useRecentContextStore.getState();
    recordVisit("a", "ws-a", { type: "issue", id: "issue-1" });
    recordVisit("a", "ws-a", { type: "project", id: "project-1" });
    recordVisit("a", "ws-a", { type: "issue", id: "issue-2" });

    forgetContext("ws-a", { type: "project", id: "project-1" });

    const keys = useRecentContextStore
      .getState()
      .byWorkspace["ws-a"]?.map((e) => `${e.type}:${e.id}`);
    expect(keys).toEqual(["issue:issue-2", "issue:issue-1"]);
  });

  it("does not touch other workspaces' buckets", () => {
    const { recordVisit, forgetContext } = useRecentContextStore.getState();
    recordVisit("a", "ws-a", { type: "issue", id: "issue-1" });
    recordVisit("a", "ws-b", { type: "issue", id: "issue-1" });

    forgetContext("ws-a", { type: "issue", id: "issue-1" });

    const state = useRecentContextStore.getState().byWorkspace;
    expect(state["ws-a"]).toBeUndefined();
    expect(state["ws-b"]?.map((e) => e.id)).toEqual(["issue-1"]);
  });
});

describe("selectRecentContexts", () => {
  it("returns a stable empty array when wsId is null or unknown", () => {
    const a = selectRecentContexts("a", null)(useRecentContextStore.getState());
    const b = selectRecentContexts("a", null)(useRecentContextStore.getState());
    const c = selectRecentContexts("a", "missing")(useRecentContextStore.getState());
    expect(a).toBe(b);
    expect(a).toBe(c);
    expect(a).toEqual([]);
  });
});
