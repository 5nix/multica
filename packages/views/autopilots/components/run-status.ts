// The API keeps a stopped run in the failed bucket. Older servers only
// provide free-form failure text, which cannot distinguish a member stop.
export function isMemberStop(status?: string | null, reason?: string | null): boolean {
  return status === "failed" && reason === "member_cancelled";
}
