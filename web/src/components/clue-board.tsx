"use client";

import * as React from "react";

import { ImagePlus, Pencil, Save, X } from "lucide-react";
import { toast } from "sonner";

import styles from "@/components/chat-workspace.module.css";
import { Markdown } from "@/components/markdown";
import { Button } from "@/components/ui/button";
import { api } from "@/lib/api";
import type { ConvFolder } from "@/lib/types";

// ClueBoard is the per-folder clue page. It is written by the SOLVING AGENT —
// the run appends a section through the write_clue tool each time it establishes
// something — so a human can follow the reasoning without reading a 400-step
// transcript. The operator can also edit it by hand (corrections, extra notes,
// pasted screenshots); both kinds of text land in the same Markdown document.
//
// It is a VIEW, not agent state: nothing here is fed back to the model unless the
// operator copies it into a message. Downstream agents get shared_evidence
// instead, which only accepts re-checkable observations.
//
// Two modes, because both jobs matter and they conflict: reading (render the
// Markdown, images inline) and writing (a raw textarea, where you can paste a
// screenshot). Making the page a permanently-live textarea would break tables and
// images; making it always-rendered would make editing a two-step chore.
export function ClueBoard({
  folder,
  onUpdated,
}: {
  folder: ConvFolder;
  onUpdated: () => void;
}) {
  const [editing, setEditing] = React.useState(false);
  const [draft, setDraft] = React.useState(folder.clue_markdown);
  const [busy, setBusy] = React.useState(false);
  const textarea = React.useRef<HTMLTextAreaElement>(null);
  const picker = React.useRef<HTMLInputElement>(null);

  // Switching folders must not carry the previous folder's draft over.
  React.useEffect(() => {
    setDraft(folder.clue_markdown);
    setEditing(false);
  }, [folder.id, folder.clue_markdown]);

  async function save() {
    setBusy(true);
    try {
      await api.updateConvFolder(folder.id, { clue_markdown: draft });
      setEditing(false);
      onUpdated();
      toast.success("线索已保存");
    } catch (e) {
      toast.error((e as Error).message);
    } finally {
      setBusy(false);
    }
  }

  // Insert text at the caret, keeping the textarea's scroll position — pasting a
  // screenshot into the middle of a long page must not jump the view to the top.
  function insertAtCaret(snippet: string) {
    const el = textarea.current;
    if (!el) {
      setDraft((d) => d + "\n" + snippet + "\n");
      return;
    }
    const start = el.selectionStart ?? el.value.length;
    const end = el.selectionEnd ?? start;
    const next = el.value.slice(0, start) + snippet + el.value.slice(end);
    setDraft(next);
    requestAnimationFrame(() => {
      el.focus();
      const caret = start + snippet.length;
      el.setSelectionRange(caret, caret);
    });
  }

  async function uploadImages(files: File[]) {
    if (!files.length) return;
    setBusy(true);
    try {
      for (const file of files) {
        const res = await api.uploadClueImage(folder.id, file);
        insertAtCaret(`\n${res.markdown}\n`);
      }
      // Uploading implies intent to write, so drop into edit mode when it was a
      // "just paste a screenshot" gesture.
      setEditing(true);
      toast.success(`已插入 ${files.length} 张图，记得保存`);
    } catch (e) {
      toast.error((e as Error).message);
    } finally {
      setBusy(false);
    }
  }

  return (
    <section className={styles.clueBoard} aria-label="线索区">
      <div className={styles.clueHead}>
        <span className={styles.clueTitle}>
          线索区
          <span className={styles.clueHint}>
            {editing ? "支持 Markdown；可直接粘贴或拖入图片" : "AI 解题时自动记录，你也可以补充"}
          </span>
        </span>
        <div className={styles.clueActions}>
          {editing ? (
            <>
              <input
                ref={picker}
                className="hidden"
                type="file"
                accept="image/png,image/jpeg,image/gif,image/webp,image/bmp"
                multiple
                onChange={(e) => {
                  void uploadImages(Array.from(e.target.files ?? []));
                  e.target.value = "";
                }}
              />
              <Button variant="ghost" size="sm" disabled={busy} onClick={() => picker.current?.click()}>
                <ImagePlus /> 图片
              </Button>
              <Button variant="ghost" size="sm" disabled={busy} onClick={() => { setDraft(folder.clue_markdown); setEditing(false); }}>
                <X /> 取消
              </Button>
              <Button size="sm" disabled={busy} onClick={() => void save()}>
                <Save /> 保存
              </Button>
            </>
          ) : (
            <Button variant="ghost" size="sm" onClick={() => setEditing(true)}>
              <Pencil /> 编辑
            </Button>
          )}
        </div>
      </div>

      {editing ? (
        <textarea
          ref={textarea}
          className={styles.clueEditor}
          value={draft}
          spellCheck={false}
          placeholder={"把解题过程中的线索记在这里，例如：\n\n## 文件\n- p.bin 前 8 字节 4F 5E 12 A0，size 1048576\n\n## 接口\n- GET /api/ver → {\"build\":\"1.7.2\"}\n\n## 待验证\n- CRC 表是不是 MPEG-2 多项式\n\n（截图直接粘贴或拖进来）"}
          onChange={(e) => setDraft(e.target.value)}
          onPaste={(e) => {
            const files = Array.from(e.clipboardData.files ?? []).filter((f) => f.type.startsWith("image/"));
            if (files.length) {
              e.preventDefault();
              void uploadImages(files);
            }
          }}
          onDrop={(e) => {
            const files = Array.from(e.dataTransfer.files ?? []).filter((f) => f.type.startsWith("image/"));
            if (files.length) {
              e.preventDefault();
              void uploadImages(files);
            }
          }}
          onDragOver={(e) => e.preventDefault()}
        />
      ) : draft.trim() ? (
        <div className={styles.clueBody}>
          <Markdown text={draft} />
        </div>
      ) : (
        <button type="button" className={styles.clueEmpty} onClick={() => setEditing(true)}>
          AI 还没写下线索。它在解题过程中会通过 write_clue 自动追加；你也可以点这里手动记。
        </button>
      )}
    </section>
  );
}
