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

const traceSchema = z.object({
  attempts: z.array(z.object({
    attempt: z.number().int().positive(),
    status: z.enum([
      "queued", "deferred", "dispatched", "waiting_local_directory",
      "running", "completed", "failed", "cancelled", "unknown",
    ]).catch("unknown"),
    reason: z.enum(["quota", "offline", "login_expired", "transient"]).optional().catch(undefined),
    waiting: z.boolean().optional(),
    waiting_for_upgrade: z.boolean().optional().catch(undefined),
    selection: z.object({
      row: z.number().int().positive(),
      name: z.string(),
      custom_name: z.string().optional(),
      model: z.string().default(""),
      thinking_level: z.string().default(""),
    }).nullish().catch(null),
  }).transform(({ reason, waiting, waiting_for_upgrade, ...entry }) => ({
    ...entry,
    waiting: waiting ?? false,
    ...(waiting_for_upgrade && entry.status === "queued" && waiting === false && entry.selection
      ? { waiting_for_upgrade } : {}),
    ...(reason && entry.status === "failed" && !waiting && entry.selection ? { reason } : {}),
  }))).max(8),
});

export function parseTeamFallbackTrace(raw: unknown) {
  return parseWithFallback<z.infer<typeof traceSchema> | null>(raw, traceSchema, null, {
    endpoint: "GET /api/team/v1/tasks/{taskId}/fallback",
  });
}
