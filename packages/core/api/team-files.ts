import { z } from "zod";

const TeamFileScopeSchema = z.object({
  kind: z.enum(["personal", "project", "public"]),
  project_id: z.string().optional().catch(undefined),
});

export type TeamFileScope = z.infer<typeof TeamFileScopeSchema>;

export const TeamFileSchema = z.object({
  id: z.string().min(1),
  name: z.string(),
  size: z.number().int().nonnegative(),
  scope: TeamFileScopeSchema,
  can_manage: z.boolean().optional().catch(false),
});

export type TeamFile = z.infer<typeof TeamFileSchema>;

export const TeamFileListSchema = z.object({
  files: z.array(TeamFileSchema.nullable().catch(null))
    .transform((files) => files.filter((file): file is TeamFile => file !== null)),
  can_write: z.boolean().catch(false),
});

export function teamFilesPath(scope: TeamFileScope): string {
  const query = new URLSearchParams({ kind: scope.kind });
  if (scope.kind === "project" && scope.project_id) query.set("project_id", scope.project_id);
  return `/api/team/v1/files?${query}`;
}

const TaskSchema = z.object({
  id: z.string().uuid(),
  agent_name: z.string().trim().min(1),
  version: z.string().refine((value) => value.trim().length > 0),
  selected: z.boolean(),
}).strict();

export type TeamFileTask = z.infer<typeof TaskSchema>;
export type TeamFileTaskChange = Pick<TeamFileTask, "version" | "selected"> & { expected_user_id: string };

// Reject the whole snapshot without logging private task data on a schema mismatch.
export const TeamFileTasksSchema = z.object({
  tasks: z.array(TaskSchema).refine((tasks) =>
    new Set(tasks.map((task) => task.id.toLowerCase())).size === tasks.length),
}).strict().transform(({ tasks }) => tasks).nullable().catch(null);
