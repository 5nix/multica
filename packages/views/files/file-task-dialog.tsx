"use client";

import type { TeamFile } from "@multica/core/api";
import { ManagedTaskDialog } from "../common/managed-task-dialog";

type Props = { file: TeamFile; wsId: string; userId: string; onClosed: () => void };

export function FileTaskDialog({ file, ...props }: Props) {
  return <ManagedTaskDialog {...props} resource={{ kind: "file", id: file.id, name: file.name }} />;
}
