import { QueryCache, QueryClient } from "@tanstack/react-query";
import { ApiError } from "./api/client";
import { inboxQueryRetry, inboxQueryRetryDelay } from "./inbox/retry";
import { setWorkspaceSlugLookup } from "./paths/workspace-slugs";
import { workspaceKeys } from "./workspace/queries";
import type { Workspace } from "./types";

export function createQueryClient(): QueryClient {
  const cache = new QueryCache({
    onError(error, query) {
      // An ordinary failed refresh keeps the last successful data. After
      // access is refused, keep the terminal error for the route but drop
      // the previous response, including any copy under another issue reference.
      if (!(error instanceof ApiError) || (error.status !== 403 && error.status !== 404)) return;
      const [domain, wsId, kind] = query.queryKey;
      if (domain !== "projects" && domain !== "issues") return;
      const previous = query.state.data;
      if (previous === undefined) return;
      const cleared = { data: undefined, dataUpdatedAt: 0, error, status: "error" as const };
      query.setState(cleared);
      if (domain !== "issues" || kind !== "detail" || !previous || typeof previous !== "object" || !("id" in previous)) return;
      for (const alias of cache.findAll({ queryKey: [domain, wsId, kind] })) {
        const row = alias.state.data;
        if (row && typeof row === "object" && "id" in row && row.id === previous.id) {
          alias.setState(cleared);
        }
      }
    },
  });
  const client = new QueryClient({
    queryCache: cache,
    defaultOptions: {
      queries: {
        staleTime: Infinity,
        gcTime: 10 * 60 * 1000, // 10 minutes
        refetchOnWindowFocus: false,
        refetchOnReconnect: true,
        retry: 1,
      },
      mutations: {
        retry: false,
      },
    },
  });
  // Keep the policy on the app client so custom clients and explicit query
  // overrides retain their retry settings. A busy server (503 + Retry-After)
  // is tried again a few times with backoff instead of leaving the Inbox
  // looking empty (MUL-9635); see ./inbox/retry.
  client.setQueryDefaults(["inbox"], {
    retry: inboxQueryRetry,
    retryDelay: (failureCount, error) => inboxQueryRetryDelay(failureCount, error),
  });
  return client;
}

/**
 * Point path resolution at `client`'s workspace list. Reading the cache on
 * every lookup covers fetches, hydration, mutations and logout/clear. Owned by
 * the mounted provider rather than the constructor: StrictMode builds and
 * discards an extra client, which must never become the bound one.
 */
export function bindWorkspaceSlugLookup(client: QueryClient): () => void {
  return setWorkspaceSlugLookup(
    (slug) =>
      client
        .getQueryData<Workspace[]>(workspaceKeys.list())
        ?.some((workspace) => workspace.slug === slug) ?? false,
  );
}
