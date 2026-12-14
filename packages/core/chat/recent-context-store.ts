"use client";

import { create } from "zustand";
import { createJSONStorage, persist } from "zustand/middleware";
import { defaultStorage } from "../platform/storage";

const MAX_RECENT_CONTEXTS = 20;
const MAX_WORKSPACES = 50;
const EMPTY: RecentContextEntry[] = [];

export type RecentContextType = "issue" | "project";

export interface RecentContextEntry {
  type: RecentContextType;
  id: string;
  visitedAt: number;
}

interface RecentContextState {
  ownerId: string | null;
  byWorkspace: Record<string, RecentContextEntry[]>;
  recordVisit: (userId: string, wsId: string, entry: Pick<RecentContextEntry, "type" | "id">) => void;
  forgetContext: (wsId: string, entry: Pick<RecentContextEntry, "type" | "id">) => void;
  pruneWorkspaces: (activeWsIds: string[]) => void;
}

function entryKey(entry: Pick<RecentContextEntry, "type" | "id">): string {
  return `${entry.type}:${entry.id}`;
}

export const useRecentContextStore = create<RecentContextState>()(
  persist(
    (set) => ({
      ownerId: null,
      byWorkspace: {},
      recordVisit: (userId, wsId, entry) =>
        set((state) => {
          if (!userId || !wsId) return state;
          const previous = state.ownerId === userId ? state.byWorkspace : {};
          const bucket = previous[wsId] ?? EMPTY;
          const key = entryKey(entry);
          const filtered = bucket.filter((item) => entryKey(item) !== key);
          const updated: RecentContextEntry = {
            type: entry.type,
            id: entry.id,
            visitedAt: Date.now(),
          };
          const nextBucket = [updated, ...filtered].slice(0, MAX_RECENT_CONTEXTS);

          let nextByWorkspace = {
            ...previous,
            [wsId]: nextBucket,
          };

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
      forgetContext: (wsId, entry) =>
        set((state) => {
          const bucket = state.byWorkspace[wsId];
          if (!bucket) return state;
          const key = entryKey(entry);
          const nextBucket = bucket.filter((item) => entryKey(item) !== key);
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
          const next: Record<string, RecentContextEntry[]> = {};
          for (const [wsId, items] of Object.entries(state.byWorkspace)) {
            if (allow.has(wsId)) next[wsId] = items;
            else changed = true;
          }
          return changed ? { byWorkspace: next } : state;
        }),
    }),
    {
      name: "multica_recent_contexts",
      storage: createJSONStorage(() => defaultStorage),
      partialize: ({ ownerId, byWorkspace }) => ({ ownerId, byWorkspace }),
      version: 2,
      // Older entries include display snapshots and have no verified owner.
      migrate: () => ({ ownerId: null, byWorkspace: {} }),
    },
  ),
);

export function selectRecentContexts(userId: string | undefined, wsId: string | null) {
  return (state: RecentContextState) =>
    userId && state.ownerId === userId && wsId ? (state.byWorkspace[wsId] ?? EMPTY) : EMPTY;
}
