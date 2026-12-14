"use client";

import { create } from "zustand";

// A new membership check supersedes optimistic snapshots and retained rows.
// Only record the local generation, never project or member data.
const useVersions = create<Record<string, number>>(() => ({}));

export function projectAccessVersion(wsId: string) {
  return useVersions.getState()[wsId] ?? 0;
}

export function useProjectAccessVersion(wsId: string) {
  return useVersions((versions) => versions[wsId] ?? 0);
}

export function advanceProjectAccessVersion(wsId: string) {
  useVersions.setState({ [wsId]: projectAccessVersion(wsId) + 1 });
}
