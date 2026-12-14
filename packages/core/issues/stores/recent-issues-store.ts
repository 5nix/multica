"use client";

import { create } from "zustand";
import { createJSONStorage, persist } from "zustand/middleware";
import { defaultStorage } from "../../platform/storage";

const MAX_RECENT_ISSUES = 20;
const MAX_WORKSPACES = 50;
const EMPTY: RecentIssueEntry[] = [];

export interface RecentIssueEntry {
  id: string;
  visitedAt: number;
}

interface RecentIssuesState {
  ownerId: string | null;
  byWorkspace: Record<string, RecentIssueEntry[]>;
  recordVisit: (userId: string, wsId: string, id: string) => void;
  forgetIssue: (wsId: string, id: string) => void;
  pruneWorkspaces: (activeWsIds: string[]) => void;
}

// Namespace by workspace id (UUID) instead of namespacing the storage key by
// slug. The storage-key approach (see createWorkspaceAwareStorage) breaks when
// a setter fires from a child component's mount-effect before
// WorkspaceRouteLayout's effect has set the current slug — child effects run
// before parent effects, so writes land in the un-namespaced bare key and
// leak across workspaces (bug surfaced by /<slug>/issues firing per-id GETs
// for recents from other workspaces, most returning 404).
//
// Keying on wsId (rather than slug) means the data survives workspace renames
// and matches the wsId that callers already have via useWorkspaceId().
export const useRecentIssuesStore = create<RecentIssuesState>()(
  persist(
    (set) => ({
      ownerId: null,
      byWorkspace: {},
      recordVisit: (userId, wsId, id) =>
        set((state) => {
          if (!userId || !wsId) return state;
          const previous = userId === state.ownerId ? state.byWorkspace : {};
          const bucket = previous[wsId] ?? EMPTY;
          const filtered = bucket.filter((i) => i.id !== id);
          const updated: RecentIssueEntry = { id, visitedAt: Date.now() };
          const nextBucket = [updated, ...filtered].slice(0, MAX_RECENT_ISSUES);

          let nextByWorkspace = {
            ...previous,
            [wsId]: nextBucket,
          };

          // LRU defense: if pruneWorkspaces never gets a chance to run (offline,
          // failed list query) and the user touches lots of workspaces, cap the
          // total to avoid unbounded growth. Evict the workspace whose most
          // recent visit is the oldest.
          const ids = Object.keys(nextByWorkspace);
          if (ids.length > MAX_WORKSPACES) {
            const oldest = ids.reduce((oldestId, candidateId) => {
              const a = nextByWorkspace[oldestId]?.[0]?.visitedAt ?? 0;
              const b = nextByWorkspace[candidateId]?.[0]?.visitedAt ?? 0;
              return b < a ? candidateId : oldestId;
            });
            const { [oldest]: _, ...rest } = nextByWorkspace;
            nextByWorkspace = rest;
          }

          return { ownerId: userId, byWorkspace: nextByWorkspace };
        }),
      forgetIssue: (wsId, id) =>
        set((state) => {
          const bucket = state.byWorkspace[wsId];
          if (!bucket) return state;
          const nextBucket = bucket.filter((entry) => entry.id !== id);
          if (nextBucket.length === bucket.length) return state;
          if (nextBucket.length === 0) {
            const { [wsId]: _, ...rest } = state.byWorkspace;
            return { byWorkspace: rest };
          }
          return {
            byWorkspace: { ...state.byWorkspace, [wsId]: nextBucket },
          };
        }),
      pruneWorkspaces: (activeWsIds) =>
        set((state) => {
          const allow = new Set(activeWsIds);
          let changed = false;
          const next: Record<string, RecentIssueEntry[]> = {};
          for (const [wsId, items] of Object.entries(state.byWorkspace)) {
            if (allow.has(wsId)) next[wsId] = items;
            else changed = true;
          }
          return changed ? { byWorkspace: next } : state;
        }),
    }),
    {
      name: "multica_recent_issues",
      storage: createJSONStorage(() => defaultStorage),
      partialize: ({ ownerId, byWorkspace }) => ({ ownerId, byWorkspace }),
      // Do not assign another account's legacy visits to the first user who signs in.
      version: 2,
      migrate: () => ({ ownerId: null, byWorkspace: {} }),
    },
  ),
);

export function selectRecentIssues(userId: string | undefined, wsId: string | null) {
  return (state: RecentIssuesState) =>
    userId && state.ownerId === userId && wsId ? (state.byWorkspace[wsId] ?? EMPTY) : EMPTY;
}
