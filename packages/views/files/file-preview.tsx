"use client";

import { useLayoutEffect, useRef, useState } from "react";
import { api, ApiError, type TeamFile } from "@multica/core/api";
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@multica/ui/components/ui/dialog";
import { useZoomCanvas } from "../editor/hooks/use-zoom-canvas";
import { ZoomCanvas, ZoomControls } from "../editor/zoom-canvas";
import { useT } from "../i18n";

type Format = "text" | "image/png" | "image/jpeg";
export type Preview = { file: TeamFile; format: Format };

function previewFormat(file: TeamFile): Format | null {
  if (file.size <= 0 || file.size > 5 * 1024 * 1024) return null;
  if (/\.png$/i.test(file.name)) return "image/png";
  if (/\.jpe?g$/i.test(file.name)) return "image/jpeg";
  if (file.size <= 512 * 1024 && /\.(txt|log|md|markdown|csv|tsv|json|jsonl|ya?ml)$/i.test(file.name)) return "text";
  return null;
}

export function FileName({ file, disabled, onPreview }: {
  file: TeamFile; disabled: boolean; onPreview: (preview: Preview) => void;
}) {
  const { t } = useT("layout");
  const format = previewFormat(file);
  if (!format) return <span title={file.name} className="min-w-0 flex-1 truncate">{file.name}</span>;
  return (
    <button type="button" title={file.name} aria-haspopup="dialog"
      aria-label={t(($) => $.web.files.preview) + " " + file.name}
      className="min-w-0 flex-1 truncate rounded-sm text-left hover:underline focus-visible:ring-2 focus-visible:ring-ring"
      disabled={disabled} onClick={() => onPreview({ file, format })}>
      {file.name}
    </button>
  );
}

function ImagePreview({ blob, name, onError }: { blob: Blob; name: string; onError: () => void }) {
  const [content, setContent] = useState<{ width: number; height: number } | null>(null);
  const canvas = useZoomCanvas({ content });
  const image = useRef<HTMLImageElement>(null);
  useLayoutEffect(() => {
    if (!image.current) return;
    const url = URL.createObjectURL(blob);
    image.current.src = url;
    return () => URL.revokeObjectURL(url);
  }, [blob]);
  return (
    <div className="flex h-[65dvh] min-w-0 flex-col gap-2">
      <ZoomCanvas canvas={canvas} content={content} label={name}>
        <img ref={image} alt={name} draggable={false} className="size-full object-contain"
          onLoad={({ currentTarget }) => setContent({ width: currentTarget.naturalWidth, height: currentTarget.naturalHeight })}
          onError={onError} />
      </ZoomCanvas>
      <ZoomControls canvas={canvas} disabled={!content} className="self-center" />
    </div>
  );
}

type Content = { kind: "loading" | "failed" | "denied" } | { kind: "text"; text: string } | { kind: "image"; blob: Blob };

function PreviewBody({ wsId, preview, onDenied }: { wsId: string; preview: Preview; onDenied: () => void }) {
  const { t } = useT("layout");
  const { t: common } = useT("common");
  const [content, setContent] = useState<Content>({ kind: "loading" });
  const { file, format } = preview;
  useLayoutEffect(() => {
    if (content.kind === "denied") onDenied();
  }, [content.kind, onDenied]);
  useLayoutEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    async function load() {
      const blob = await api.downloadTeamFile(wsId, file.id, { signal, size: file.size });
      if (signal.aborted) return;
      const bytes = new Uint8Array(await (format === "text" ? blob : blob.slice(0, 8)).arrayBuffer());
      if (signal.aborted) return;
      if (format === "text") {
        const text = new TextDecoder("utf-8", { fatal: true }).decode(bytes);
        setContent(text.includes("\0") ? { kind: "failed" } : { kind: "text", text });
        return;
      }
      const signature = format === "image/png" ? [137, 80, 78, 71, 13, 10, 26, 10] : [255, 216, 255];
      if (!signature.every((byte, index) => bytes[index] === byte)) {
        setContent({ kind: "failed" });
        return;
      }
      setContent({ kind: "image", blob: blob.slice(0, blob.size, format) });
    }
    void Promise.resolve().then(() => signal.aborted ? undefined : load()).catch((error) => {
      if (signal.aborted) return;
      const denied = error instanceof ApiError && [401, 403, 404].includes(error.status);
      setContent({ kind: denied ? "denied" : "failed" });
    });
    return () => controller.abort();
  }, [wsId, file, format]);

  switch (content.kind) {
    case "denied": return null;
    case "loading": return <p role="status">{common(($) => $.loading)}</p>;
    case "failed": return <p role="alert">{t(($) => $.web.files.preview_failed)}</p>;
    case "text": return <pre className="max-h-[65dvh] min-w-0 overflow-auto whitespace-pre-wrap break-words font-mono">{content.text}</pre>;
    case "image": return <ImagePreview blob={content.blob} name={file.name} onError={() => setContent({ kind: "failed" })} />;
  }
}

export function FilePreview({ wsId, preview, onDenied, onClosed }: {
  wsId: string; preview: Preview; onDenied: () => void; onClosed: () => void;
}) {
  const [open, setOpen] = useState(true);
  return (
    <Dialog open={open} onOpenChange={setOpen} onOpenChangeComplete={(next) => { if (!next) onClosed(); }}>
      <DialogContent className="sm:max-w-3xl">
        <DialogHeader><DialogTitle className="break-all pr-8">{preview.file.name}</DialogTitle></DialogHeader>
        {open && <PreviewBody wsId={wsId} preview={preview} onDenied={onDenied} />}
      </DialogContent>
    </Dialog>
  );
}
