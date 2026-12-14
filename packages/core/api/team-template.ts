import { z } from "zod";
import { MAX_AGENT_FALLBACK_ROWS } from "../agents/draft";
import { parseWithFallback } from "./schema";

const nonBlank = z.string().refine((value) => value.trim().length > 0);
const version = z.number().int().nonnegative().safe();
const status = { version, approved: z.boolean() };
const row = z.object({
  runtime_id: nonBlank,
  runtime_name: nonBlank,
  model: z.string(),
  thinking_level: z.string(),
}).strict();

const snapshot = z.discriminatedUnion("eligible", [
  z.object({ ...status, eligible: z.literal(false) }).strict(),
  z.object({
    ...status,
    eligible: z.literal(true),
    fingerprint: nonBlank,
    instructions: nonBlank,
    rows: z.array(row).min(1).max(MAX_AGENT_FALLBACK_ROWS),
  }).strict(),
]).refine((value) => !value.approved || (value.eligible && value.version > 0));

export type TeamTemplate = z.infer<typeof snapshot>;

const decision = { version, expected_user_id: nonBlank };
const change = z.discriminatedUnion("approved", [
  z.object({ ...decision, approved: z.literal(true), fingerprint: nonBlank }).strict(),
  z.object({ ...decision, approved: z.literal(false) }).strict(),
]);

export type TeamTemplateChange = z.infer<typeof change>;

export function teamTemplatePath(workspaceId: string, agentId: string) {
  if (!workspaceId.trim() || !agentId.trim() || agentId === "." || agentId === "..") {
    throw new Error("Invalid template scope");
  }
  return `/api/team/v1/agents/${encodeURIComponent(agentId)}/template`;
}

export function templateBody(input: TeamTemplateChange) {
  if (!change.safeParse(input).success) throw new Error("Invalid template decision");
  return JSON.stringify(input);
}

export async function parseTeamTemplate(response: Response) {
  if (response.status !== 200) throw new Error("Unexpected template response");
  // Catch before parseWithFallback can log the raw instructions or a validation issue.
  const result = parseWithFallback<TeamTemplate | null>(
    await response.json().catch(() => null), snapshot.nullable().catch(null), null,
    { endpoint: "GET /api/team/v1/agents/{agentId}/template" },
  );
  if (!result) throw new Error("Invalid template snapshot");
  return result;
}
