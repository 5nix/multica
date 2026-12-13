import { z } from "zod";
import { MAX_AGENT_FALLBACK_ROWS } from "../agents/draft";
import { parseWithFallback } from "./schema";

const configSchema = z.object({
  version: z.number().int().nonnegative().safe(),
  rows: z.array(z.object({
    runtime_id: z.string().trim().min(1),
    model: z.string(),
    thinking_level: z.string(),
  })).min(1),
  unavailable_rows: z.number().int().positive().optional(),
}).refine(({ rows, unavailable_rows }) => rows.length + (unavailable_rows ?? 0) <= MAX_AGENT_FALLBACK_ROWS);

export type TeamFallback = z.infer<typeof configSchema>;

export function parseTeamFallback(raw: unknown, method: "GET" | "PUT") {
  // A PUT replaces all rows. Never turn a partial response into a writable list.
  const config = parseWithFallback<TeamFallback | null>(raw, configSchema, null, {
    endpoint: method + " /api/team/v1/agents/{agentId}/fallback",
  });
  if (!config) throw new Error("Invalid fallback configuration");
  return config;
}
