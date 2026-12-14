import { useEffect, useRef, useSyncExternalStore } from "react";
import { useQuery } from "@tanstack/react-query";
import type { WSClient } from "../api/ws-client";
import type { WSEventType } from "../types";
import { workspaceListOptions } from "../workspace/queries";
import { getLocalSearchIndex } from "./instance";

// One attachment per tab. Server-only searches need the same signal even
// when the platform cannot start a worker.
let revision = 0;
const listeners = new Set<() => void>();

function subscribe(listener: () => void) {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}

function refreshAccess() {
  getLocalSearchIndex().revalidate();
  revision++;
  for (const listener of listeners) listener();
}

export function useSearchAccessRevision() {
  return useSyncExternalStore(subscribe, () => revision, () => 0);
}

/** Server events after which the local copy is likely behind. */
const SEARCH_INDEX_EVENTS: WSEventType[] = [
  "issue:created",
  "issue:updated",
  "issue:deleted",
  "issue_metadata:changed",
  "issue_properties:changed",
  "comment:created",
  "comment:updated",
  "comment:deleted",
  "project:created",
  "project:updated",
  "project:deleted",
];

/**
 * Keeps the local search index attached to the workspace this tab shows and
 * nudges it to catch up after realtime events, reconnects, and returning to
 * the tab. The worker also catches up on its own every few minutes.
 */
export function useLocalSearchIndexSync(
  wsClient: WSClient | null,
  userId: string | null,
  workspaceId: string | null,
  workspaceSlug: string | null,
): void {
  useEffect(() => {
    if (!userId || !workspaceId || !workspaceSlug) return;
    const index = getLocalSearchIndex();
    index.attach({ userId, workspaceId, workspaceSlug });
    return () => index.detach();
  }, [userId, workspaceId, workspaceSlug]);

  // Prune whole workspaces even when removal happened offline.
  const { data: workspaces } = useQuery({ ...workspaceListOptions(), enabled: !!userId });
  useEffect(() => {
    if (!userId || !workspaces) return;
    void getLocalSearchIndex().prune(
      userId,
      workspaces.map((workspace) => workspace.id),
    );
  }, [userId, workspaces]);

  const previousClient = useRef<WSClient | null>(null);
  useEffect(() => {
    if (!wsClient) return;
    // A replacement client has no reconnect history of its own.
    if (previousClient.current && previousClient.current !== wsClient) refreshAccess();
    previousClient.current = wsClient;
    const poke = () => getLocalSearchIndex().poke();
    const unsubscribes = SEARCH_INDEX_EVENTS.map((event) => wsClient.on(event, poke));
    unsubscribes.push(
      wsClient.on("project:access_changed", refreshAccess),
      wsClient.on("autopilot:project_visibility_changed", refreshAccess),
      wsClient.onReconnect(refreshAccess),
    );
    return () => unsubscribes.forEach((unsubscribe) => unsubscribe());
  }, [wsClient]);

  useEffect(() => {
    if (typeof document === "undefined") return;
    const onVisible = () => {
      if (document.visibilityState === "visible") getLocalSearchIndex().poke();
    };
    document.addEventListener("visibilitychange", onVisible);
    return () => document.removeEventListener("visibilitychange", onVisible);
  }, []);
}
