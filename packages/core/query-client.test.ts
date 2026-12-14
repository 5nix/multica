// @vitest-environment node
import { expect, it } from "vitest";
import { ApiError } from "./api/client";
import { issueKeys } from "./issues/queries";
import { projectKeys } from "./projects/queries";
import { createQueryClient } from "./query-client";

it.each([
  { queryKey: issueKeys.listSorted("ws-1"), status: 403 },
  { queryKey: [...issueKeys.tableAll("ws-1"), "rows"], status: 404 },
  { queryKey: projectKeys.list("ws-1"), status: 403 },
])("discards denied rows while preserving data on transient failures ($queryKey)", async ({ queryKey, status }) => {
  const qc = createQueryClient();
  const rows = [{ id: "private" }];
  qc.setQueryData(queryKey, rows);
  const read = (code: number) => qc.fetchQuery({
    queryKey,
    staleTime: 0,
    retry: false,
    queryFn: async () => { throw new ApiError("Failed", code, "Failed"); },
  });
  await expect(read(503)).rejects.toThrow("Failed");
  expect(qc.getQueryData(queryKey)).toEqual(rows);
  await expect(read(status)).rejects.toThrow("Failed");
  expect(qc.getQueryData(queryKey)).toBeUndefined();
  expect(qc.getQueryState(queryKey)?.status).toBe("error");
  qc.clear();
});
