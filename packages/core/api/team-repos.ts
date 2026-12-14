import { z } from "zod";
import { parseWithFallback } from "./schema";

const id = z.number().int().positive().safe();
const installation = z.object({
  id,
  account: z.string().min(1),
  source: z.enum(["personal", "organization"]),
  all: z.boolean(),
  github_installation: z.literal(true).optional().catch(undefined),
  managed_tasks: z.boolean().optional().catch(undefined),
  installation_all: z.boolean(),
  selected: z.array(id),
  version: z.number().int().nonnegative().safe(),
});

export type TeamInstallation = z.infer<typeof installation>;
export type TeamRepositoryChange = {
  version: number;
  change: "select" | "enable" | "disable";
  ids?: number[];
  expected_user_id?: string;
};

const installations = z.object({
  installations: z.array(installation.nullable().catch(null))
    .transform((items) => items.filter((item) => item !== null)),
}).catch({ installations: [] });
const repo = z.object({
  id,
  name: z.string().min(1),
  project_url: z.string().regex(/^https:\/\/github\.com\/[a-zA-Z0-9_-]+\/[a-zA-Z0-9_.-]+$/).optional().catch(undefined),
}).transform(({ id, name, project_url }): { id: number; name: string; project_url?: string } =>
  project_url && name !== "." && name !== ".." && project_url.split("/")[4] === name
    ? { id, name, project_url }
    : { id, name },
);

const page = z.object({
  repositories: z.array(repo.nullable().catch(null))
    .transform((items) => items.filter((item) => item !== null)),
  next_cursor: z.string().catch(""),
}).catch({ repositories: [], next_cursor: "" });

export function parseTeamInstallations(raw: unknown) {
  return parseWithFallback<z.infer<typeof installations>>(raw, installations, { installations: [] }, {
    endpoint: "GET /api/team/v1/repositories",
  });
}

export function parseTeamRepositories(raw: unknown) {
  return parseWithFallback<z.infer<typeof page>>(raw, page, { repositories: [], next_cursor: "" }, {
    endpoint: "GET /api/team/v1/repositories/:installationId",
  });
}
