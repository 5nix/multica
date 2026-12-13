import { focusManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import userEvent from "@testing-library/user-event";
import { ApiError } from "@multica/core/api";
import { renderWithI18n } from "../test/i18n";
import { FilesPage } from "./files-page";

const mocks = vi.hoisted(() => ({
  enabled: vi.fn(),
  user: vi.fn(),
  workspace: vi.fn(),
  download: vi.fn(),
  api: {
    listProjects: vi.fn(),
    listMembers: vi.fn(),
    listTeamFiles: vi.fn(),
    listTeamFileTasks: vi.fn(),
    setTeamFileTask: vi.fn(),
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
vi.mock("@multica/core/auth", () => ({ useAuthStore: mocks.user }));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: mocks.workspace }));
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
  mocks.user.mockReturnValue("user");
  mocks.workspace.mockReturnValue("ws");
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
    expect(api.listTeamFileTasks).not.toHaveBeenCalled();
    expect(api.listTeamFiles).not.toHaveBeenCalled();
    expect(api.listProjects).not.toHaveBeenCalled();
  });

  it("does not request personal files for guests", async () => {
    api.listMembers.mockResolvedValue([{ user_id: "user", role: "guest" }]);
    const { client } = renderFiles();
    await waitFor(() => expect(client.isFetching()).toBe(0));
    expect(api.listMembers).toHaveBeenCalled();
    expect(api.listTeamFileTasks).not.toHaveBeenCalled();
    expect(api.listTeamFiles).not.toHaveBeenCalled();
    expect(api.listProjects).not.toHaveBeenCalled();
  });

  it("does not offer file management in the desktop shell", () => {
    vi.stubGlobal("desktopAPI", { pickDirectory: vi.fn() });
    renderFiles();
    expect(api.listMembers).not.toHaveBeenCalled();
    expect(api.listTeamFileTasks).not.toHaveBeenCalled();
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

const task = { id: "4ffe7452-efd7-4a2c-86f3-2a36142e1a31", agent_name: "Writer", version: "v1", selected: false };
const openTasks = async () => fireEvent.click(await screen.findByRole("button", { name: "Use in task sample.txt" }));

describe("File task access", () => {
  it("grants and revokes read access on a read-only file only after explicit input", async () => {
    api.listTeamFiles.mockResolvedValue({ files: [{ ...file, can_manage: false }], can_write: false });
    api.listTeamFileTasks.mockResolvedValue([task]);
    let finish!: () => void;
    api.setTeamFileTask.mockReturnValueOnce(new Promise<void>((resolve) => { finish = resolve; }));
    renderFiles();
    await screen.findByText("Read only");
    expect(api.listTeamFileTasks).not.toHaveBeenCalled();
    await openTasks();
    const box = await screen.findByRole("checkbox", { name: /Writer/, checked: false });
    expect(api.listTeamFileTasks).toHaveBeenCalledWith("ws", "id", expect.any(AbortSignal));
    expect(api.setTeamFileTask).not.toHaveBeenCalled();
    expect(screen.getByRole("dialog").textContent).toContain("Revoking access only affects future reads");
    fireEvent.click(box);
    await waitFor(() => expect(api.setTeamFileTask).toHaveBeenCalledWith("ws", "id", task.id,
      { expected_user_id: "user", version: "v1", selected: true }));
    expect(api.listTeamFileTasks).toHaveBeenCalledTimes(1);
    expect(box.getAttribute("aria-checked")).toBe("false");
    api.listTeamFileTasks.mockResolvedValue([{ ...task, selected: true, version: "v2" }]);
    finish();
    const selected = await screen.findByRole("checkbox", { checked: true });
    api.listTeamFileTasks.mockResolvedValue([task]);
    fireEvent.click(selected);
    await screen.findByRole("checkbox", { checked: false });
    expect(api.setTeamFileTask).toHaveBeenLastCalledWith("ws", "id", task.id,
      { expected_user_id: "user", version: "v2", selected: false });
  });

  it.each([404, 409])("discards rejected choices and only retries the read after %i", async (status) => {
    api.listTeamFileTasks.mockResolvedValueOnce([task]).mockResolvedValue([]);
    api.setTeamFileTask.mockRejectedValue(new ApiError("Denied", status, "Denied"));
    renderFiles();
    await openTasks();
    fireEvent.click(await screen.findByRole("checkbox"));
    await screen.findByRole("alert");
    expect(screen.queryByText("Writer")).toBeNull();
    fireEvent.click(button("Retry"));
    await screen.findByText("No running managed tasks available");
    expect(api.setTeamFileTask).toHaveBeenCalledTimes(1);
  });

  it("hides previously selected tasks if the refresh fails", async () => {
    api.listTeamFileTasks.mockResolvedValueOnce([task]).mockRejectedValue(new ApiError("Denied", 404, "Denied"));
    api.setTeamFileTask.mockResolvedValue(undefined);
    renderFiles();
    await openTasks();
    fireEvent.click(await screen.findByRole("checkbox"));
    await screen.findByRole("alert");
    expect(screen.queryByRole("checkbox")).toBeNull();
  });

  it("never exposes a cached task before a fresh read or after a legacy server rejects the route", async () => {
    let reject!: (error: Error) => void;
    api.listTeamFileTasks.mockReturnValue(new Promise((_, fail) => { reject = fail; }));
    const { client } = renderFiles();
    await screen.findByText(file.name);
    client.setQueryData(["team-file-tasks", "ws", "user", file.id], [task]);
    await openTasks();
    await screen.findByRole("status");
    expect(screen.queryByText("Writer")).toBeNull();
    reject(new ApiError("Not found", 404, "Not found"));
    await screen.findByRole("alert");
    expect(screen.queryByRole("checkbox")).toBeNull();
    expect(api.setTeamFileTask).not.toHaveBeenCalled();
  });

  it("requires a manual reload for stale choices, even after focus returns", async () => {
    api.listTeamFileTasks.mockResolvedValue([task]);
    const { client } = renderFiles();
    await openTasks();
    await screen.findByRole("checkbox");
    await act(() => client.invalidateQueries({ queryKey: ["team-file-tasks"], refetchType: "none" }));
    await screen.findByRole("alert");
    expect(screen.queryByRole("checkbox")).toBeNull();
    try {
      focusManager.setFocused(false);
      focusManager.setFocused(true);
      await waitFor(() => expect(client.isFetching()).toBe(0));
      expect(api.listTeamFileTasks).toHaveBeenCalledTimes(1);
      expect(api.setTeamFileTask).not.toHaveBeenCalled();
    } finally {
      focusManager.setFocused(undefined);
    }
  });

  it("distinguishes tasks with the same agent and changes only the focused task with Space", async () => {
    const user = userEvent.setup();
    const other = { ...task, id: "b3b66e99-adab-4cf7-a692-64f623199371" };
    api.listTeamFileTasks.mockResolvedValueOnce([task, other]).mockResolvedValue([task, { ...other, selected: true }]);
    api.setTeamFileTask.mockResolvedValue(undefined);
    renderFiles();
    const trigger = await screen.findByRole("button", { name: "Use in task sample.txt" });
    trigger.focus();
    await user.keyboard("{Enter}");
    const box = await screen.findByRole("checkbox", { name: /Writer.*b3b66e99/ });
    box.focus();
    await user.keyboard(" ");
    await screen.findByRole("checkbox", { name: /Writer.*b3b66e99/, checked: true });
    expect(api.setTeamFileTask).toHaveBeenCalledTimes(1);
    expect(api.setTeamFileTask).toHaveBeenCalledWith("ws", file.id, other.id,
      { expected_user_id: "user", version: "v1", selected: true });
    await user.keyboard("{Escape}");
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await waitFor(() => expect(document.activeElement).toBe(trigger));
  });

  it.each(["user", "workspace"] as const)("closes the picker on a %s change", async (field) => {
    api.listMembers.mockResolvedValue([{ user_id: "user", role: "member" }, { user_id: "other", role: "member" }]);
    api.listTeamFileTasks.mockResolvedValueOnce([task]).mockResolvedValue([]);
    const { client, rerender } = renderFiles();
    await openTasks();
    await screen.findByText("Writer");
    mocks[field].mockReturnValue("other");
    rerender(<QueryClientProvider client={client}><FilesPage /></QueryClientProvider>);
    expect(screen.queryByRole("dialog")).toBeNull();
    await openTasks();
    await screen.findByText("No running managed tasks available");
    expect(api.setTeamFileTask).not.toHaveBeenCalled();
  });
});

describe("File preview", () => {
  const key = ["team-files", "ws", "user", file.scope];
  const png = { ...file, name: "sample.PNG", size: 8 };
  const image = new Uint8Array([137, 80, 78, 71, 13, 10, 26, 10]);
  const create = vi.fn();
  const revoke = vi.fn();
  const open = async (name = file.name) => fireEvent.click(await screen.findByRole("button", { name: "Preview " + name }));

  beforeEach(() => {
    create.mockReturnValue("blob:preview");
    vi.stubGlobal("URL", class extends URL {
      static createObjectURL = create;
      static revokeObjectURL = revoke;
    });
  });

  it("reads only on demand and renders Markdown as inert text", async () => {
    const source = "<img src='/image'> [link](/other) <script>bad()</script>";
    const md = { ...file, name: "note.md", size: source.length };
    api.listTeamFiles.mockResolvedValue({ files: [md], can_write: false });
    api.downloadTeamFile.mockResolvedValue(new Blob([source]));
    const user = userEvent.setup();
    renderFiles();
    const trigger = await screen.findByRole("button", { name: "Preview note.md" });
    expect(api.downloadTeamFile).not.toHaveBeenCalled();
    trigger.focus();
    await user.keyboard("{Enter}");
    const dialog = await screen.findByRole("dialog");
    const body = await within(dialog).findByText(source);
    expect(body.childElementCount).toBe(0);
    expect(dialog.querySelector("img,script,a,iframe,object,embed")).toBeNull();
    expect(api.downloadTeamFile).toHaveBeenCalledWith("ws", "id", { signal: expect.any(AbortSignal), size: source.length });
    expect(mocks.download).not.toHaveBeenCalled();
    await user.keyboard("{Escape}");
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await waitFor(() => expect(document.activeElement).toBe(trigger));
    await open(md.name);
    await screen.findByText(source);
    expect(api.downloadTeamFile).toHaveBeenCalledTimes(2);
  });

  it("offers only downloads for active formats, unknown types and oversized files", async () => {
    const files = ["a.svg", "a.html", "a.js", "a.pdf", "a.bin", "a.txt", "a.png"].map((name, index) => ({
      ...file, id: String(index), name, size: name.endsWith(".png") ? 6 * 1024 * 1024 : 600 * 1024,
    }));
    api.listTeamFiles.mockResolvedValue({ files, can_write: false });
    renderFiles();
    await screen.findByText("a.svg");
    expect(screen.queryByRole("button", { name: /^Preview/ })).toBeNull();
    expect(screen.getAllByRole("button", { name: /^Download/ })).toHaveLength(files.length);
    expect(api.downloadTeamFile).not.toHaveBeenCalled();
  });

  it.each(["bad.png", "bad.jpg", "bad.txt"])("never embeds invalid bytes for %s", async (name) => {
    api.listTeamFiles.mockResolvedValue({ files: [{ ...file, name }] });
    api.downloadTeamFile.mockResolvedValue(new Blob(["<svg/>\0"]));
    renderFiles();
    await open(name);
    await screen.findByRole("alert");
    expect(create).not.toHaveBeenCalled();
    expect(mocks.download).not.toHaveBeenCalled();
  });

  it.each(["user", "workspace", "removed", "denied", "guest", "close"] as const)("revokes images on %s and never reopens on refresh", async (change) => {
    api.listMembers.mockResolvedValue([{ user_id: "user", role: "member" }, { user_id: "other", role: "member" }]);
    api.listTeamFiles.mockResolvedValue({ files: [png], can_write: true });
    api.downloadTeamFile.mockResolvedValue(new Blob([image]));
    const { client, rerender } = renderFiles();
    await open(png.name);
    expect((await screen.findByRole("img")).getAttribute("src")).toBe("blob:preview");
    expect(create.mock.calls[0]?.[0].type).toBe("image/png");
    if (change === "close") fireEvent.click(button("Close"));
    else if (change === "removed") act(() => { client.setQueryData(key, { files: [] }); });
    else if (change === "guest") act(() => { client.setQueryData(["workspaces", "ws", "members"], [{ user_id: "user", role: "guest" }]); });
    else if (change === "denied") {
      api.listTeamFiles.mockRejectedValueOnce(new ApiError("Denied", 403, "Forbidden"));
      await act(() => client.invalidateQueries({ queryKey: key }));
    } else {
      mocks[change].mockReturnValue("other");
      rerender(<QueryClientProvider client={client}><FilesPage /></QueryClientProvider>);
    }
    await waitFor(() => expect(revoke).toHaveBeenCalledWith("blob:preview"));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    if (change === "guest") await act(() => client.invalidateQueries({ queryKey: ["workspaces", "ws", "members"] }));
    await act(() => client.invalidateQueries({ queryKey: ["team-files"] }));
    await screen.findByText(png.name);
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(api.downloadTeamFile).toHaveBeenCalledTimes(1);
  });

  it("releases a corrupt image as soon as decoding fails", async () => {
    api.listTeamFiles.mockResolvedValue({ files: [png] });
    api.downloadTeamFile.mockResolvedValue(new Blob([image]));
    renderFiles();
    await open(png.name);
    fireEvent.error(await screen.findByRole("img"));
    await screen.findByRole("alert");
    expect(revoke).toHaveBeenCalledWith("blob:preview");
    expect(screen.queryByRole("img")).toBeNull();
  });

  it.each(["success", "denial"])("ignores a late %s after reopening the same file", async (result) => {
    let finish!: () => void;
    api.listTeamFiles.mockResolvedValue({ files: [png] });
    api.downloadTeamFile.mockReturnValueOnce(new Promise<Blob>((resolve, reject) => {
      finish = () => result === "success" ? resolve(new Blob([image])) : reject(new ApiError("Denied", 403, "Forbidden"));
    }))
      .mockResolvedValueOnce(new Blob([image]));
    renderFiles();
    await open(png.name);
    await screen.findByRole("status");
    fireEvent.click(button("Close"));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(api.downloadTeamFile.mock.calls[0]?.[2].signal.aborted).toBe(true);
    await open(png.name);
    await screen.findByRole("img");
    await act(async () => finish());
    expect(screen.getByRole("img")).toBeTruthy();
    expect(api.listTeamFiles).toHaveBeenCalledTimes(1);
    expect(create).toHaveBeenCalledTimes(1);
    expect(revoke).not.toHaveBeenCalled();
  });

  it("drops file names and the preview on a denied download", async () => {
    const denied = new ApiError("Denied", 404, "Not found");
    api.downloadTeamFile.mockRejectedValue(denied);
    renderFiles();
    await screen.findByText(file.name);
    api.listTeamFiles.mockRejectedValue(denied);
    await open();
    await screen.findByRole("alert");
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(screen.queryByText(file.name)).toBeNull();
    expect(api.downloadTeamFile).toHaveBeenCalledTimes(1);
  });
});
