"use client";

import { useMemo, useRef, useState } from "react";
import { closestCenter, DndContext, PointerSensor, useSensor, useSensors } from "@dnd-kit/core";
import { restrictToParentElement, restrictToVerticalAxis } from "@dnd-kit/modifiers";
import { arrayMove, SortableContext, useSortable, verticalListSortingStrategy } from "@dnd-kit/sortable";
import { CSS } from "@dnd-kit/utilities";
import { useQuery } from "@tanstack/react-query";
import { AnimatePresence, motion, useIsPresent } from "motion/react";
import { useReducedMotion } from "@multica/core/appearance";
import { isRuntimeUsableForUser, runtimeModelsOptions } from "@multica/core/runtimes";
import type { AgentRuntime, MemberWithUser } from "@multica/core/types";
import { IconButton } from "@multica/ui/components/common/icon-button";
import { Button } from "@multica/ui/components/ui/button";
import { GripVertical, Plus, X } from "@multica/ui/icons";
import { UI_EASE_OUT, UI_EASE_OUT_CSS, UI_MOTION_DURATION } from "@multica/ui/lib/motion";
import { useT } from "../../../i18n";
import { findModelCapabilityEntry, thinkingLevelRequiredForProvider } from "./model-capability";
import { buildModelChangeUpdate } from "./model-change-cleanup";
import { ModelPicker } from "./model-picker";
import { RuntimePicker } from "./runtime-picker";
import { ThinkingPicker } from "./thinking-picker";

export type FallbackRow = {
  runtime_id: string;
  model: string;
  thinking_level: string;
};

type PickerProps = {
  runtimes: AgentRuntime[];
  members: MemberWithUser[];
  currentUserId: string | null;
  canEdit: boolean;
};

export type FallbackEditorProps = PickerProps & {
  value: readonly FallbackRow[];
  hidePrimary?: boolean;
  maxRows?: number;
  onChange: (rows: FallbackRow[]) => void;
};

const emptyRow = (runtime_id = ""): FallbackRow => ({ runtime_id, model: "", thinking_level: "" });

export function newFallbackRow(rows: readonly FallbackRow[], runtimes: AgentRuntime[], userId: string | null) {
  const allowed = runtimes.filter((r) => r.provider !== "qoder_cloud" && isRuntimeUsableForUser(r, userId));
  const runtime = allowed.find((r) => !rows.some((row) => row.runtime_id === r.id)) ?? allowed[0];
  return emptyRow(runtime?.id);
}

export function FallbackEditor({ value, onChange, runtimes, canEdit, hidePrimary = false, maxRows = 32, ...props }: FallbackEditorProps) {
  const { t } = useT("agents");
  const primary = value[0] ?? emptyRow();
  const rows = value.length ? value : [primary];
  const options = useMemo(() => runtimes.filter((r) => r.provider !== "qoder_cloud"), [runtimes]);
  const editable = canEdit && !runtimes.some((r) => r.id === primary.runtime_id && r.provider === "qoder_cloud");
  const sensors = useSensors(useSensor(PointerSensor, { activationConstraint: { distance: 4 } }));
  const addButton = useRef<HTMLButtonElement>(null);
  // Runtime IDs may repeat. Keep sortable identities out of the controlled payload.
  const [keys, setKeys] = useState(() => rows.map((_, i) => i + 1));
  const nextKey = useRef(keys.length + 1);
  const ids = keys.length === rows.length ? keys : rows.map((_, i) => i + 1);

  function move(from: number, to: number) {
    if (!editable || from < 1 || to < 1 || from === to || to >= rows.length) return;
    setKeys(arrayMove(ids, from, to));
    onChange(arrayMove([...rows], from, to));
  }

  function add() {
    if (!editable || rows.length >= maxRows) return;
    nextKey.current = Math.max(nextKey.current, rows.length + 1);
    setKeys([...ids, nextKey.current++]);
    onChange([...rows, newFallbackRow(rows, options, props.currentUserId)]);
  }

  return (
    <div className="min-w-0">
      <div className="flex items-center gap-1">
        {!hidePrimary && (
          <RowPickers
            {...props}
            runtimes={editable ? options : runtimes}
            canEdit={editable}
            row={primary}
            onChange={(next) => onChange([next, ...rows.slice(1)])}
          />
        )}
        {editable && hidePrimary && (
          <Button
            ref={addButton}
            type="button"
            size="sm"
            variant="ghost"
            disabled={rows.length >= maxRows}
            onClick={add}
          >
            <Plus />
            {t(($) => $.inspector.fallback_add)}
          </Button>
        )}
        {editable && !hidePrimary && (
          <IconButton
            ref={addButton}
            type="button"
            size="icon-xs"
            disabled={rows.length >= maxRows}
            label={t(($) => $.inspector.fallback_add)}
            onClick={add}
          >
            <Plus />
          </IconButton>
        )}
      </div>
      <DndContext
        sensors={sensors}
        modifiers={[restrictToVerticalAxis, restrictToParentElement]}
        collisionDetection={closestCenter}
        onDragEnd={({ active, over }) => {
          if (over) move(ids.indexOf(Number(active.id)), ids.indexOf(Number(over.id)));
        }}
      >
        <SortableContext items={ids.slice(1)} strategy={verticalListSortingStrategy}>
          <ol>
            <AnimatePresence initial={false}>
              {rows.slice(1).map((row, i) => (
                <SortableRow
                  key={ids[i + 1]}
                  id={ids[i + 1]!}
                  index={i + 1}
                  canMove={editable && rows.length > 2}
                  canEdit={editable}
                  onMove={(to) => move(i + 1, to)}
                  onRemove={() => {
                    addButton.current?.focus();
                    setKeys(ids.filter((_, index) => index !== i + 1));
                    onChange(rows.filter((_, index) => index !== i + 1));
                  }}
                >
                  <RowPickers
                    {...props}
                    runtimes={editable ? options : runtimes}
                    canEdit={editable}
                    row={row}
                    onChange={(next) => onChange(rows.map((item, index) => index === i + 1 ? next : item))}
                  />
                </SortableRow>
              ))}
            </AnimatePresence>
          </ol>
        </SortableContext>
      </DndContext>
    </div>
  );
}

function SortableRow({ id, index, canMove, canEdit, onMove, onRemove, children }: {
  id: number;
  index: number;
  canMove: boolean;
  canEdit: boolean;
  onMove: (to: number) => void;
  onRemove: () => void;
  children: React.ReactNode;
}) {
  const { t } = useT("agents");
  const reduced = useReducedMotion();
  const present = useIsPresent();
  const { setNodeRef, setActivatorNodeRef, listeners, transform, transition, isDragging } = useSortable({
    id,
    disabled: !canMove || !present,
    transition: reduced ? null : { duration: UI_MOTION_DURATION.fast * 1000, easing: UI_EASE_OUT_CSS },
  });
  const position = index + 1;
  return (
    <li
      ref={setNodeRef}
      inert={!present}
      style={{ transform: CSS.Translate.toString(transform), transition }}
      className={`relative ${isDragging ? "z-10 bg-background shadow-floating" : ""}`}
    >
      <motion.div
        initial={{ opacity: 0 }}
        animate={{ opacity: 1 }}
        className={present ? undefined : "overflow-hidden"}
        exit={{ opacity: 0, height: 0 }}
        transition={{ duration: reduced ? 0 : UI_MOTION_DURATION.fast, ease: UI_EASE_OUT }}
      >
        <div className="flex items-center gap-1 py-1">
          {canMove && (
            <IconButton
              ref={setActivatorNodeRef}
              type="button"
              size="icon-xs"
              className="touch-none cursor-grab"
              label={t(($) => $.inspector.fallback_move, { position })}
              {...listeners}
              onKeyDown={(event) => {
                if (event.key !== "ArrowUp" && event.key !== "ArrowDown") return;
                event.preventDefault();
                event.stopPropagation();
                onMove(index + (event.key === "ArrowUp" ? -1 : 1));
              }}
            >
              <GripVertical />
            </IconButton>
          )}
          {children}
          {canEdit && (
            <IconButton type="button" size="icon-xs" label={t(($) => $.inspector.fallback_remove, { position })} onClick={onRemove}>
              <X />
            </IconButton>
          )}
        </div>
      </motion.div>
    </li>
  );
}

function RowPickers({ row, onChange, ...props }: PickerProps & {
  row: FallbackRow;
  onChange: (row: FallbackRow) => void;
}) {
  const runtime = props.runtimes.find((r) => r.id === row.runtime_id);
  const provider = runtime?.provider ?? "";
  const discover = runtime?.status === "online" && provider !== "qoder_cloud" && isRuntimeUsableForUser(runtime, props.currentUserId);
  const query = useQuery(runtimeModelsOptions(discover ? row.runtime_id : null));
  const catalog = query.isSuccess ? (query.data.supported ? query.data.models : []) : null;
  // As in ThinkingPropRow, Codex and omp resolve their default on the host.
  const model = row.model
    ? findModelCapabilityEntry(catalog ?? [], row.model, provider)
    : provider === "codex" || provider === "omp" ? undefined : catalog?.find((m) => m.default) ?? catalog?.[0];
  const levels = model?.thinking?.supported_levels ?? [];

  return (
    <div className="flex min-w-0 flex-1 flex-wrap items-center gap-1">
      <RuntimePicker {...props} value={row.runtime_id} onChange={(id) => onChange(emptyRow(id))} />
      {row.runtime_id && provider !== "qoder_cloud" && (
        <ModelPicker
          runtimeId={row.runtime_id}
          runtimeOnline={discover}
          canEdit={props.canEdit}
          value={row.model}
          onChange={(next) => {
            const update = buildModelChangeUpdate({
              provider, model: next, thinkingLevel: row.thinking_level, serviceTier: "", catalog,
            });
            onChange({ ...row, model: next, thinking_level: update.thinking_level ?? row.thinking_level });
          }}
        />
      )}
      {(levels.length > 0 || row.thinking_level) && (
        <ThinkingPicker
          value={row.thinking_level}
          levels={levels}
          canEdit={props.canEdit}
          allowClear={!levels.length || !thinkingLevelRequiredForProvider(provider)}
          onChange={(thinking_level) => onChange({ ...row, thinking_level })}
        />
      )}
    </div>
  );
}
