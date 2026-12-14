"use client";

import { useRef } from "react";
import { useProjectAccessVersion } from "@multica/core/projects/access-version";
import type { IssueTableRowsResponse } from "@multica/core/types";

// Filter changes can reuse the previous rows. A membership change cannot,
// even for a collapsed branch whose query no longer has any observers.
export function useRowPlaceholders<Key>(wsId: string) {
  const version = useProjectAccessVersion(wsId);
  const state = useRef({ wsId, version, current: new Map<Key, IssueTableRowsResponse>() });
  if (state.current.wsId !== wsId || state.current.version !== version) {
    state.current = { wsId, version, current: new Map() };
  }
  return state.current;
}
