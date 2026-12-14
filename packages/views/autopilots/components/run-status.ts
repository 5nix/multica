// Both cancellations count as failures. Free-form failure text from older
// servers cannot distinguish cancellation from an execution failure.
export function runCancellationReason(status?: string | null, reason?: string | null) {
  return status === "failed" && (reason === "member_cancelled" || reason === "issue_cancelled")
    ? reason
    : null;
}
