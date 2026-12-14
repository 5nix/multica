import { z } from "zod";
import { parseWithFallback } from "../api/schema";

const timestamp = z.string().datetime({ offset: true });
const windowSchema = z.object({
  group: z.string().catch(""),
  kind: z.enum(["session", "weekly", "weekly_opus", "weekly_sonnet", "other"]).catch("other"),
  state: z.enum(["available", "exhausted", "unknown", "not_started"]).catch("unknown"),
  remaining_percent: z.number().min(0).max(100).optional().catch(undefined),
  observed_at: timestamp,
  resets_at: timestamp.nullish().transform((value) => value ?? undefined),
  expires_at: timestamp,
}).transform((window) => ({
  ...window,
  remaining_percent: window.state === "unknown" || window.state === "not_started"
    ? undefined : window.remaining_percent,
}));

const subscription = z.object({
  alias: z.string().min(1),
  provider: z.string().min(1),
  windows: z.array(windowSchema.nullable().catch(null)).catch([]).transform((items) =>
    items.filter((item) => item !== null)),
});

const summary = z.object({
  subscriptions: z.array(subscription.nullable().catch(null)).transform((items) =>
    items.filter((item) => item !== null)),
  can_view_usage: z.boolean().catch(false),
});

const usageRow = z.object({
  attribution: z.string().optional().catch(undefined),
  user_id: z.string().optional(),
  user_name: z.string().optional(),
  agent_id: z.string().min(1),
  agent_name: z.string(),
  input_tokens: z.number().int().nonnegative(),
  output_tokens: z.number().int().nonnegative(),
});

const usage = z.object({
  usage: z.array(usageRow.nullable().catch(null)).transform((items) =>
    items.filter((item) => item !== null)),
});

export function parseTeamQuota(raw: unknown) {
  return parseWithFallback<z.infer<typeof summary>>(
    raw, summary, { subscriptions: [], can_view_usage: false }, { endpoint: "GET /api/team/v1/quota" },
  );
}

export function parseTeamQuotaUsage(raw: unknown) {
  return parseWithFallback<z.infer<typeof usage>>(
    raw, usage, { usage: [] }, { endpoint: "GET /api/team/v1/quota/usage" },
  );
}
