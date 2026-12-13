import { z } from "zod";
import { parseWithFallback } from "./schema";

const installationId = z.number().int().positive().safe();
const installation = z.object({
  id: installationId,
  account: z.string().trim().min(1),
  connected: z.boolean(),
});
const directory = z.object({
  installations: z.array(installation.nullable().catch(null))
    .transform((rows) => rows.filter((row) => row !== null)),
});

export function parseTeamGitHub(raw: unknown) {
  return parseWithFallback<z.infer<typeof directory>>(raw, directory, { installations: [] }, {
    endpoint: "GET /api/team/v1/github",
  });
}

export function teamGitHubPath(id: number, action: "connect" | "complete" | "disconnect") {
  return `/api/team/v1/github/${installationId.parse(id)}/${action}`;
}

export function parseTeamGitHubAuthorization(raw: unknown) {
  // The schema logger includes its input. Keep OAuth responses out of diagnostics.
  const response = z.object({ url: z.string() }).catch({ url: "" });
  const { url } = parseWithFallback(raw, response, { url: "" }, {
    endpoint: "POST /api/team/v1/github/:installationId/connect",
  });
  if (/^https:\/\/github\.com\/login\/oauth\/authorize\?[^#\s]+$/.test(url)) {
    const params = new URL(url).searchParams;
    const states = params.getAll("state");
    const state = states[0];
    if (state && states.length === 1 && /^[A-Za-z0-9._~-]+$/.test(state)) {
      return { url, state };
    }
  }
  throw new Error("Invalid GitHub authorization response");
}
