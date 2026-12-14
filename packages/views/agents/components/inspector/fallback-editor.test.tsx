// @vitest-environment jsdom

import { useState } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { I18nProvider } from "@multica/core/i18n/react";
import type { AgentRuntime, RuntimeModelsResult } from "@multica/core/types";
import agents from "../../../locales/en/agents.json";
import common from "../../../locales/en/common.json";
import issues from "../../../locales/en/issues.json";
import { FallbackEditor, type FallbackRow } from "./fallback-editor";

vi.mock("../../../common/actor-avatar", () => ({ ActorAvatar: () => null }));
vi.mock("../../../runtimes/components/provider-logo", () => ({ ProviderLogo: () => null }));

const discover = vi.fn(async (id: string): Promise<RuntimeModelsResult> => ({
  supported: true,
  models: [
    {
      id: "shared",
      label: "Shared",
      thinking: {
        supported_levels: [{ value: "high", label: `High on ${id}` }],
        default_level: "high",
      },
    },
    { id: "basic", label: `Basic on ${id}` },
  ],
}));

vi.mock("@multica/core/runtimes", async (importOriginal) => ({
  ...await importOriginal<typeof import("@multica/core/runtimes")>(),
  runtimeModelsOptions: (id: string | null) => ({
    queryKey: ["models", id],
    enabled: !!id,
    staleTime: Infinity,
    queryFn: () => discover(id ?? ""),
  }),
}));

function runtime(id: string, provider: string, overrides: Partial<AgentRuntime> = {}): AgentRuntime {
  return {
    id, provider, workspace_id: "ws", daemon_id: "machine", name: `${provider.charAt(0).toUpperCase() + provider.slice(1)} (host.local)`,
    runtime_mode: "local", launch_header: "", status: "online", device_info: "host.local",
    metadata: {}, owner_id: "me", visibility: "private", last_seen_at: null,
    created_at: "2026-07-01T00:00:00Z", updated_at: "2026-07-01T00:00:00Z",
    ...overrides,
  };
}

const runtimes = [
  runtime("a", "claude"),
  runtime("locked", "cursor", { owner_id: "other" }),
  runtime("cloud", "qoder_cloud"),
  runtime("b", "codex"),
  runtime("c", "gemini", { status: "offline" }),
];
const row = (runtime_id: string): FallbackRow => ({ runtime_id, model: "shared", thinking_level: "high" });

function mount(initial: FallbackRow[], canEdit = true, controlled = true, options: { hidePrimary?: boolean; maxRows?: number } = {}) {
  const client = new QueryClient();
  const changed = vi.fn();
  function Editor() {
    const [value, setValue] = useState(initial);
    return (
      <FallbackEditor
        {...options}
        value={value}
        onChange={(next) => {
          changed(next);
          if (controlled) setValue(next);
        }}
        runtimes={runtimes}
        currentUserId="me"
        members={[]}
        canEdit={canEdit}
      />
    );
  }
  render(
    <I18nProvider locale="en" resources={{ en: { agents, common, issues } }}>
      <QueryClientProvider client={client}><Editor /></QueryClientProvider>
    </I18nProvider>,
  );
  return changed;
}

afterEach(() => {
  cleanup();
  discover.mockClear();
});

describe("FallbackEditor", () => {
  it("keeps an empty primary slot and waits for the parent to accept edits", () => {
    const changed = mount([], true, false);
    fireEvent.click(screen.getByRole("button", { name: "Add fallback" }));
    expect(changed).toHaveBeenCalledWith(["", "a"].map((runtime_id) => ({ runtime_id, model: "", thinking_level: "" })));
    expect(screen.queryByRole("button", { name: /Remove row/ })).toBeNull();
  });

  it("leaves the native primary in place and counts it toward the limit", () => {
    const changed = mount([row("a")], true, true, { hidePrimary: true, maxRows: 2 });
    expect(discover).not.toHaveBeenCalled();
    const add = screen.getByRole("button", { name: "Add fallback" });
    fireEvent.click(add);
    expect(add.hasAttribute("disabled")).toBe(true);
    fireEvent.click(add);
    expect(changed).toHaveBeenCalledTimes(1);
    expect(changed.mock.calls[0]?.[0][0]).toEqual(row("a"));
  });

  it("adds an unused accessible runtime and removes only the fallback", () => {
    const primary = row("a");
    const changed = mount([primary]);
    fireEvent.click(screen.getByRole("button", { name: "Add fallback" }));
    expect(changed).toHaveBeenLastCalledWith([primary, { runtime_id: "b", model: "", thinking_level: "" }]);
    fireEvent.click(screen.getByRole("button", { name: "Remove row 2" }));
    expect(changed).toHaveBeenLastCalledWith([primary]);
    expect(screen.getByRole("button", { name: "Add fallback" })).toBe(document.activeElement);
  });

  it("loads each catalog separately and clears incompatible thinking only on the edited row", async () => {
    const changed = mount([row("a"), row("b")]);
    await screen.findByText("High on a");
    await screen.findByText("High on b");
    expect(discover).toHaveBeenCalledTimes(2);
    fireEvent.click(screen.getAllByRole("button", { name: "Model · shared" })[1]!);
    fireEvent.click(await screen.findByText("Basic on b"));
    expect(changed).toHaveBeenCalledWith([row("a"), { runtime_id: "b", model: "basic", thinking_level: "" }]);
  });

  it("clears both overrides on runtime change and uses the new catalog", async () => {
    const changed = mount([row("c"), row("a")]);
    await screen.findByText("High on a");
    fireEvent.click(screen.getByRole("button", { name: /^Runtime · Claude/ }));
    fireEvent.click(await screen.findByRole("button", { name: /^Codex/ }));
    expect(changed).toHaveBeenCalledWith([row("c"), { runtime_id: "b", model: "", thinking_level: "" }]);
    await waitFor(() => expect(discover).toHaveBeenCalledWith("b"));
    expect(discover).not.toHaveBeenCalledWith("c");
  });

  it("moves repeated runtimes independently with arrow keys and preserves the primary", () => {
    const first = row("a");
    const second = row("b");
    const third = { ...second, model: "basic" };
    const changed = mount([first, second, third]);
    const handle = screen.getByRole("button", { name: /^Move row 3/ });
    handle.focus();
    fireEvent.keyDown(handle, { key: "ArrowUp" });
    expect(changed).toHaveBeenCalledWith([first, third, second]);
    expect(screen.getByRole("button", { name: /^Move row 2/ })).toBe(document.activeElement);
    fireEvent.keyDown(handle, { key: "ArrowUp" });
    expect(changed).toHaveBeenCalledTimes(1);
    fireEvent.keyDown(handle, { key: "ArrowDown" });
    expect(changed).toHaveBeenLastCalledWith([first, second, third]);
  });

  it("drags a fallback to another slot without moving the primary", async () => {
    const changed = mount([row("a"), row("b"), row("c")]);
    const list = screen.getByRole("list");
    vi.spyOn(list, "getBoundingClientRect").mockReturnValue(new DOMRect(0, 0, 300, 80));
    screen.getAllByRole("listitem").forEach((item, i) => {
      vi.spyOn(item, "getBoundingClientRect").mockReturnValue(new DOMRect(0, i * 40, 300, 40));
    });
    const handle = screen.getByRole("button", { name: /^Move row 2/ });
    const pointer = { isPrimary: true, button: 0, clientX: 10, pointerId: 1 };
    fireEvent.pointerDown(handle, { ...pointer, clientY: 20 });
    fireEvent.pointerMove(document, { ...pointer, clientY: 28 });
    fireEvent.pointerMove(document, { ...pointer, clientY: 60 });
    await waitFor(() => expect(screen.getAllByRole("listitem")[0]?.style.transform).toContain("40px"));
    // The pointer sensor briefly intercepts clicks at document capture after drop.
    vi.useFakeTimers();
    try {
      fireEvent.pointerUp(document, { ...pointer, clientY: 60 });
      vi.advanceTimersByTime(100);
    } finally {
      vi.useRealTimers();
    }
    expect(changed).toHaveBeenCalledWith([row("a"), row("c"), row("b")]);
  });

  it("clears a thinking override without changing the other row or model", async () => {
    const changed = mount([row("a"), row("b")]);
    fireEvent.click(await screen.findByRole("button", { name: "Thinking · High on b" }));
    fireEvent.click(await screen.findByText(agents.pickers.thinking_clear));
    expect(changed).toHaveBeenCalledWith([row("a"), { ...row("b"), thinking_level: "" }]);
  });

  it("keeps read-only rows inert and skips private and offline catalogs", () => {
    mount([row("locked"), row("c")], false);
    expect(screen.queryByRole("button")).toBeNull();
    expect(discover).not.toHaveBeenCalled();
  });
});
