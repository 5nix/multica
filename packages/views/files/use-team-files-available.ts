"use client";

import { useQuery } from "@tanstack/react-query";
import { useAuthStore } from "@multica/core/auth";
import { useFeatureEnabled } from "@multica/core/config";
import { memberListOptions } from "@multica/core/workspace/queries";
import { isDesktopShell } from "../platform/local-directory";

export function useTeamFilesAvailable(wsId: string | undefined) {
  const userId = useAuthStore((state) => state.user?.id);
  const enabled = useFeatureEnabled("team_files", false) && !!wsId && !!userId && !isDesktopShell();
  const members = useQuery({ ...memberListOptions(wsId ?? ""), enabled });
  const role = members.isSuccess && members.data.find((member) => member.user_id === userId)?.role;
  return enabled && (role === "owner" || role === "admin" || role === "member");
}
