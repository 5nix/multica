import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import userEvent from "@testing-library/user-event";
import { ApiError } from "@multica/core/api";
import { renderWithI18n } from "../test/i18n";
import { FilesPage } from "./files-page";

const mocks = vi.hoisted(() => ({
  enabled: vi.fn(),
  download: vi.fn(),
  api: {
    listProjects: vi.fn(),
    listMembers: vi.fn(),
    listTeamFiles: vi.fn(),
    downloadTeamFile: vi.fn(),
    uploadTeamFile: vi.fn(),
    moveTeamFile: vi.fn(),
    deleteTeamFile: vi.fn(),
  },
}));
vi.mock("@multica/core/api", async (original) => ({
  ...(await original<typeof import("@multica/core/api")>()),
  api: mocks.api,
}));
vi.mock("@multica/core/config", () => ({ useFeatureEnabled: mocks.enabled }));
vi.mock("@multica/core/auth", () => ({ useAuthStore: () => "user" }));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws" }));
vi.mock("../editor/utils/mermaid-export", () => ({ downloadBlob: mocks.download }));
vi.mock("../layout/page-header", () => ({ PAGE_GUTTER: "", PageHeader: "header" }));

const file = { id: "id", name: "sample.txt", size: 12, can_manage: true, scope: { kind: "personal" } };
const api = mocks.api;
function renderFiles() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const view = renderWithI18n(<QueryClientProvider client={client}><FilesPage /></QueryClientProvider>);
  return { client, ...view };
}
const button = (name: string) => screen.getByRole("button", { name });

beforeEach(() => {
  vi.resetAllMocks();
  mocks.enabled.mockReturnValue(true);
  api.listMembers.mockResolvedValue([{ user_id: "user", role: "member" }]);
  api.listProjects.mockResolvedValue({ projects: [{ id: "p", title: "Example" }, { id: "old", title: "Old", archived_at: "2025" }] });
  api.listTeamFiles.mockResolvedValue({ files: [file], can_write: true });
});
afterEach(() => { cleanup(); vi.unstubAllGlobals(); });

describe("FilesPage", () => {
  it("does not fetch when disabled", () => {
    mocks.enabled.mockReturnValue(false);
    renderFiles();
    expect(mocks.enabled).toHaveBeenCalledWith("team_files", false);
    expect(api.listTeamFiles).not.toHaveBeenCalled();
    expect(api.listProjects).not.toHaveBeenCalled();
  });

  it("does not request personal files for guests", async () => {
    api.listMembers.mockResolvedValue([{ user_id: "user", role: "guest" }]);
    const { client } = renderFiles();
    await waitFor(() => expect(client.isFetching()).toBe(0));
    expect(api.listMembers).toHaveBeenCalled();
    expect(api.listTeamFiles).not.toHaveBeenCalled();
    expect(api.listProjects).not.toHaveBeenCalled();
  });

  it("does not offer file management in the desktop shell", () => {
    vi.stubGlobal("desktopAPI", { pickDirectory: vi.fn() });
    renderFiles();
    expect(api.listMembers).not.toHaveBeenCalled();
    expect(api.listTeamFiles).not.toHaveBeenCalled();
    expect(api.listProjects).not.toHaveBeenCalled();
  });

  it("hides cached names on denied refetch and recovers on retry", async () => {
    const { client } = renderFiles();
    await screen.findByText(file.name);
    api.listTeamFiles.mockRejectedValueOnce(new ApiError("Denied", 403, "Forbidden"));
    await act(() => client.invalidateQueries({ queryKey: ["team-files", "ws", "user", { kind: "personal" }] }));
    await screen.findByRole("alert");
    expect(screen.queryByText(file.name)).toBeNull();
    fireEvent.click(button("Retry"));
    await screen.findByText(file.name);
  });

  it("keeps public files read-only for members and downloads by ID", async () => {
    const blob = new Blob(["sample"]);
    api.downloadTeamFile.mockResolvedValue(blob);
    renderFiles();
    await screen.findByText(file.name);
    fireEvent.click(button("Public resources"));
    await screen.findByText("Read only");
    expect(api.listTeamFiles).toHaveBeenLastCalledWith("ws", { kind: "public" });
    expect(screen.queryByRole("button", { name: /Upload|Delete|Move/ })).toBeNull();
    fireEvent.click(button("Download sample.txt"));
    await waitFor(() => expect(mocks.download).toHaveBeenCalledWith(blob, file.name));
    expect(api.downloadTeamFile).toHaveBeenCalledWith("ws", "id");
  });

  it("allows uploads without granting management of other members’ files", async () => {
    api.listTeamFiles.mockResolvedValue({ files: [{ ...file, can_manage: false }], can_write: true });
    renderFiles();
    await screen.findByText(file.name);
    expect(button("Upload")).toBeTruthy();
    expect(button("Download sample.txt")).toBeTruthy();
    expect(screen.queryByRole("button", { name: /Delete|Move/ })).toBeNull();
  });

  it("keeps archived projects available for downloads only", async () => {
    const user = userEvent.setup();
    renderFiles();
    await screen.findByText(file.name);
    await user.click(button("Project files"));
    await user.click(await screen.findByRole("combobox"));
    await user.click(await screen.findByRole("option", { name: "Old" }));
    await screen.findByText("Read only");
    expect(button("Download sample.txt")).toBeTruthy();
    expect(screen.queryByRole("button", { name: /Upload|Delete|Move/ })).toBeNull();
  });

  it("allows administrators to manage public resources with server approval", async () => {
    api.listMembers.mockResolvedValue([{ user_id: "user", role: "admin" }]);
    renderFiles();
    await screen.findByText(file.name);
    fireEvent.click(button("Public resources"));
    await screen.findByRole("button", { name: "Delete sample.txt" });
    expect(button("Upload")).toBeTruthy();
  });

  it("honors a read-only server response even for an admin", async () => {
    api.listMembers.mockResolvedValue([{ user_id: "user", role: "admin" }]);
    api.listTeamFiles.mockResolvedValue({ files: [file], can_write: false });
    renderFiles();
    await screen.findByText("Read only");
    expect(screen.queryByRole("button", { name: /Upload|Delete|Move/ })).toBeNull();
  });

  it("clears cached names when an operation and the following refresh are denied", async () => {
    const denied = new ApiError("Denied", 403, "Forbidden");
    api.downloadTeamFile.mockRejectedValue(denied);
    renderFiles();
    await screen.findByText(file.name);
    api.listTeamFiles.mockRejectedValue(denied);
    fireEvent.click(button("Download sample.txt"));
    await screen.findByRole("alert");
    expect(screen.queryByText(file.name)).toBeNull();
    expect(mocks.download).not.toHaveBeenCalled();
  });

  it("waits for an active project and uploads into its scope", async () => {
    const { container } = renderFiles();
    await screen.findByText(file.name);
    fireEvent.click(button("Project files"));
    fireEvent.click(await screen.findByRole("combobox"));
    expect(api.listTeamFiles).toHaveBeenCalledTimes(1);
    fireEvent.click(await screen.findByRole("option", { name: "Example" }));
    await screen.findByText(file.name);
    const scope = { kind: "project", project_id: "p" };
    expect(api.listTeamFiles).toHaveBeenLastCalledWith("ws", scope);
    const upload = new File(["sample"], "upload.txt");
    fireEvent.change(container.querySelector("input[type=file]")!, { target: { files: [upload] } });
    await waitFor(() => expect(api.uploadTeamFile).toHaveBeenCalledWith("ws", scope, upload));
  });

  it("moves to an existing project, excluding public and archived locations", async () => {
    renderFiles();
    await screen.findByText(file.name);
    fireEvent.click(button("Move sample.txt"));
    fireEvent.click(await screen.findByRole("combobox"));
    const option = await screen.findByRole("option", { name: "Example" });
    expect(screen.getAllByRole("option")).toHaveLength(1);
    fireEvent.click(option);
    fireEvent.click(button("Move"));
    await waitFor(() => expect(api.moveTeamFile).toHaveBeenCalledWith("ws", "id", { kind: "project", project_id: "p" }));
  });

  it("waits for confirmed deletion before refreshing", async () => {
    let finish!: () => void;
    api.deleteTeamFile.mockReturnValue(new Promise<void>((resolve) => { finish = resolve; }));
    renderFiles();
    await screen.findByText(file.name);
    fireEvent.click(button("Delete sample.txt"));
    expect(api.deleteTeamFile).not.toHaveBeenCalled();
    fireEvent.click(within(await screen.findByRole("dialog")).getByRole("button", { name: "Delete" }));
    await waitFor(() => expect(api.deleteTeamFile).toHaveBeenCalledWith("ws", "id"));
    expect(api.listTeamFiles).toHaveBeenCalledTimes(1);
    expect(screen.getByText(file.name)).toBeTruthy();
    api.listTeamFiles.mockResolvedValue({ files: [], can_write: true });
    finish();
    await screen.findByText("No files");
  });
});
