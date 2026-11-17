"use client";

import { useEffect, useMemo, useState } from "react";

import {
  Archive,
  ChevronRight,
  EllipsisVertical,
  FilePlus2,
  FileText,
  Folder,
  FolderInput,
  FolderOpen,
  FolderPlus,
  NotebookPen,
  Pencil,
  Pin,
  Plus,
  RefreshCw,
  Star,
  Trash2,
} from "lucide-react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { api } from "@/lib/api";
import type { Conversation, ConvFolder } from "@/lib/types";

// TaskManager is the sidebar: 任务夹 (folders) → conversations → delegated
// sub-sessions.
//
// Three levels, each answering a different question:
//   folder   — "which challenge am I working on"
//   session  — "which thread in it"  (top-level conversation, e.g. triage)
//   subsession — "which worker inside it" (delegated command/solver sessions)
//
// Sub-sessions are folded under the session that spawned them rather than listed
// under the folder, because a triage→command→4 solvers tree would otherwise look
// like six unrelated threads.
//
// RENDERING IS A FILE TREE, not a stack of cards. Each row is one line:
// disclosure triangle, icon, name, and — on hover — its actions. The previous
// layout gave every conversation a title block PLUS a row of three buttons
// beneath it, which at 12 sessions pushed the actual list off screen and made
// scanning impossible. Actions live where the thing they act on does.

interface ConvNode {
  conversation: Conversation;
  children: ConvNode[];
}

interface FolderGroup {
  folder: ConvFolder;
  roots: ConvNode[];
}

function buildConvTree(items: Conversation[]): ConvNode[] {
  const byId = new Map<number, ConvNode>();
  for (const item of items) byId.set(item.id, { conversation: item, children: [] });
  const roots: ConvNode[] = [];
  for (const item of items) {
    const node = byId.get(item.id);
    if (!node) continue;
    const parent = item.parent_id != null ? byId.get(item.parent_id) : undefined;
    if (parent) parent.children.push(node);
    else roots.push(node);
  }
  const order = new Map(items.map((item, index) => [item.id, index]));
  const sortLevel = (nodes: ConvNode[]) => {
    nodes.sort((a, b) => (order.get(a.conversation.id) ?? 0) - (order.get(b.conversation.id) ?? 0));
    for (const node of nodes) sortLevel(node.children);
  };
  sortLevel(roots);
  return roots;
}

export function TaskManager({
  folders,
  items,
  selectedId,
  selectedFolderId,
  clueActive,
  loading,
  error,
  onSelect,
  onSelectFolder,
  onNewConversation,
  onReload,
}: {
  folders: ConvFolder[];
  items: Conversation[];
  selectedId?: number;
  selectedFolderId?: number;
  /** 线索区 is currently open for the selected folder. */
  clueActive?: boolean;
  loading: boolean;
  error: string;
  onSelect: (conversation: Conversation) => void;
  onSelectFolder: (folder: ConvFolder) => void;
  onNewConversation: (folderId?: number) => void;
  onReload: () => Promise<void>;
}) {
  const [query, setQuery] = useState("");
  const [busy, setBusy] = useState<number>();
  const [collapsedFolders, setCollapsedFolders] = useState<Set<number>>(() => new Set());
  const [collapsedConvs, setCollapsedConvs] = useState<Set<number>>(() => new Set());
  // Batch selection. Kept separate from `selectedId` (the thread being read):
  // ticking a row must not open it, and reading a thread must not tick it.
  const [picked, setPicked] = useState<Set<number>>(() => new Set());
  const [archiving, setArchiving] = useState(false);
  // Which conversation's 归类 menu is open. A native <select> inside the hover
  // action strip rendered as a two-line box squeezed between the icons; a small
  // popover anchored to the row keeps the strip one line and reads like every
  // other action.
  const [menuFor, setMenuFor] = useState<number | null>(null);
  // 菜单朝上还是朝下。靠底部的行朝下展开会被视口裁掉（实测最后一行菜单
  // 有 300px 高、底边冲到 1005px，视口只有 781px），所以按剩余空间翻转。
  const [menuUp, setMenuUp] = useState(false);

  // MENU_MAX_H must stay in sync with .tree-menu's CSS max-height.
  const MENU_MAX_H = 300;

  function openMenu(key: number, anchor: HTMLElement) {
    if (menuFor === key) {
      setMenuFor(null);
      return;
    }
    // Measure the ROW, not the button: the menu is anchored to the row's bottom
    // edge, and the button sits inside a 32px-tall strip while the menu opens
    // 34px below it. Using the button's rect put the菜单's top ~8px higher than
    // where it actually renders, so the space calculation was optimistic and the
    // menu still ran off the bottom of the viewport.
    const rowEl = anchor.closest(".tree-row") as HTMLElement | null;
    const rect = (rowEl ?? anchor).getBoundingClientRect();
    const spaceBelow = window.innerHeight - rect.bottom - 8;
    const spaceAbove = rect.top - 8;
    // Flip up when below is too small AND above is a better fit.
    setMenuUp(spaceBelow < MENU_MAX_H && spaceAbove > spaceBelow);
    setMenuFor(key);
  }
  const [showArchived, setShowArchived] = useState(false);

  const filtering = query.trim() !== "";
  const q = query.trim().toLowerCase();

  // Archived threads are hidden unless the operator asks for them. Doing it here
  // (rather than server-side) keeps the archived rows available for the toggle
  // without a second round trip.
  const visibleItems = useMemo(
    () => items.filter((item) => (showArchived ? true : !item.archived)),
    [items, showArchived],
  );
  const archivedCount = useMemo(() => items.filter((item) => item.archived).length, [items]);

  const groups = useMemo<FolderGroup[]>(() => {
    const byFolder = new Map<number, Conversation[]>();
    const unfiled: Conversation[] = [];
    for (const item of visibleItems) {
      if (filtering && !`${item.title} ${item.agent_key}`.toLowerCase().includes(q)) continue;
      const fid = item.folder_id;
      if (fid == null) unfiled.push(item);
      else {
        const list = byFolder.get(fid) ?? [];
        list.push(item);
        byFolder.set(fid, list);
      }
    }
    const out: FolderGroup[] = [];
    for (const folder of folders) {
      const list = byFolder.get(folder.id);
      // While searching, a folder with no hits is noise; otherwise show it (an
      // empty folder is a legitimate "task I started but haven't run yet").
      if (filtering && (!list || list.length === 0)) continue;
      out.push({ folder, roots: buildConvTree(list ?? []) });
    }
    if (unfiled.length > 0) {
      out.push({
        folder: {
          id: 0,
          name: "未归类",
          description: "",
          clue_markdown: "",
          created_at: "",
          updated_at: "",
          conversation_count: unfiled.length,
        },
        roots: buildConvTree(unfiled),
      });
    }
    return out;
  }, [folders, visibleItems, filtering, q]);

  // Everything selectable in the current view. 任务 (folders) are selectable too,
  // with ids stored NEGATED so one Set can hold both kinds without collision —
  // conversations are always positive. Deleting a task only removes the folder;
  // its threads fall back to 未归类 (that promise is in the backend too).
  const visibleIds = useMemo(() => {
    const out: number[] = [];
    const walk = (nodes: ConvNode[]) => {
      for (const n of nodes) {
        out.push(n.conversation.id);
        walk(n.children);
      }
    };
    for (const g of groups) {
      if (g.folder.id !== 0) out.push(-g.folder.id);
      walk(g.roots);
    }
    return out;
  }, [groups]);

  const allPicked = visibleIds.length > 0 && visibleIds.every((id) => picked.has(id));

  function togglePick(id: number) {
    setPicked((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  }

  function togglePickAll() {
    setPicked(allPicked ? new Set() : new Set(visibleIds));
  }

  async function batchArchive(archived: boolean) {
    // 归档只对会话有意义；任务夹没有 archived_at。
    const ids = [...picked].filter((id) => id > 0);
    if (ids.length === 0) {
      toast.error("归档只适用于会话，请先勾选会话");
      return;
    }
    setArchiving(true);
    try {
      const res = await api.archiveConversations(ids, archived);
      const failed = res.items.filter((item) => !item.ok);
      if (failed.length > 0) toast.error(`${failed.length} 个会话未能${archived ? "归档" : "恢复"}（可能已不存在）`);
      else toast.success(`已${archived ? "归档" : "恢复"} ${ids.length} 个会话`);
      setPicked(new Set());
      await onReload();
    } catch (e) {
      toast.error((e as Error).message);
    } finally {
      setArchiving(false);
    }
  }

  async function batchDelete() {
    const all = [...picked];
    if (all.length === 0) return;
    const convIds = all.filter((id) => id > 0);
    const folderIds = all.filter((id) => id < 0).map((id) => -id);
    if (
      !window.confirm(
        `永久删除选中的 ${convIds.length} 个会话` +
          (folderIds.length ? `、${folderIds.length} 个任务` : "") +
          `？会话的历史记录无法撤销。` +
          (folderIds.length ? `
任务被删除后，里面的会话会回到「未归类」，不会丢失。` : "") +
          `
如果只是想从列表里收起来，用「归档」——归档会保留全部记录。`,
      )
    )
      return;
    setArchiving(true);
    try {
      const failed: string[] = [];
      if (convIds.length > 0) {
        const res = await api.deleteConversations(convIds);
        failed.push(...res.items.filter((item) => !item.ok).map(() => "会话"));
      }
      if (folderIds.length > 0) {
        const res = await api.deleteConvFolders(folderIds);
        failed.push(...res.items.filter((item) => !item.ok).map(() => "任务"));
      }
      if (failed.length > 0) toast.error(`${failed.length} 项未能删除`);
      else toast.success(`已删除 ${convIds.length} 个会话${folderIds.length ? `、${folderIds.length} 个任务` : ""}`);
      setPicked(new Set());
      await onReload();
    } catch (e) {
      toast.error((e as Error).message);
    } finally {
      setArchiving(false);
    }
  }

  async function togglePin(item: Conversation) {
    setBusy(item.id);
    try {
      await api.updateConversation(item.id, { pinned: !item.pinned });
      await onReload();
    } catch (e) {
      toast.error((e as Error).message);
    } finally {
      setBusy(undefined);
    }
  }

  async function act(item: Conversation, kind: "rename" | "delete") {
    let title: string | null = null;
    if (kind === "rename") {
      title = window.prompt("重命名会话", item.title);
      if (!title?.trim()) return;
    }
    if (
      kind === "delete" &&
      !window.confirm(
        `删除会话「${item.title || "未命名会话"}」及其历史记录？${item.child_count ? `它下面还有 ${item.child_count} 个子会话，一并删除。` : ""}${item.running ? "该会话正在运行，删除也会停止运行。" : ""}`,
      )
    )
      return;
    setBusy(item.id);
    try {
      if (kind === "rename" && title) await api.renameConversation(item.id, title.trim());
      if (kind === "delete") await api.deleteConversation(item.id);
      await onReload();
    } catch (e) {
      toast.error((e as Error).message);
    } finally {
      setBusy(undefined);
    }
  }

  async function moveTo(item: Conversation, folderId: number) {
    setBusy(item.id);
    try {
      if (folderId === 0) await api.unfileConversation(item.id);
      else await api.setConversationFolder(folderId, item.id);
      await onReload();
    } catch (e) {
      toast.error((e as Error).message);
    } finally {
      setBusy(undefined);
    }
  }

  // 菜单只在鼠标还在这一行（或菜单本身，它是这一行的子元素）时存在。
  // 之前点开后一直挂着，直到再点一次——点开另一个会话时旧菜单还浮在列表上，
  // 看起来像卡住了。
  function closeMenuOf(key: number) {
    setMenuFor((cur) => (cur === key ? null : cur));
  }

  // 点菜单以外的地方 / 按 Esc 也关掉。mouseleave 覆盖不到"点进中间栏再回来"
  // 这种情况（指针离开时菜单已经关了，但如果指针一直停在行上点了别处，
  // 菜单会一直跟着），所以补一个文档级监听。
  useEffect(() => {
    if (menuFor == null) return;
    const onDown = (e: MouseEvent) => {
      const target = e.target as HTMLElement | null;
      if (target?.closest(".tree-menu") || target?.closest(".tree-actions")) return;
      setMenuFor(null);
    };
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") setMenuFor(null);
    };
    document.addEventListener("mousedown", onDown);
    document.addEventListener("keydown", onKey);
    return () => {
      document.removeEventListener("mousedown", onDown);
      document.removeEventListener("keydown", onKey);
    };
  }, [menuFor]);

  function toggleFolder(id: number) {
    setCollapsedFolders((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  }

  function toggleConv(id: number) {
    setCollapsedConvs((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  }

  // Row actions float over the right edge on hover, the way a file explorer
  // shows them — they must not reserve width, or a long title would always be
  // truncated to make room for buttons nobody is pointing at.
  function convRow(item: Conversation, depth: number, expanded: boolean) {
    const hasKids = (item.child_count ?? 0) > 0;
    const active = selectedId === item.id;
    const isPicked = picked.has(item.id);
    return (
      <div
        key={`${item.id}-${depth}`}
        className="tree-row group"
        data-active={active || undefined}
        data-picked={isPicked || undefined}
        data-archived={item.archived || undefined}
        style={depth > 0 ? { paddingLeft: 8 + depth * 14 } : undefined}
        onMouseLeave={() => closeMenuOf(item.id)}
      >
        <input
          type="checkbox"
          className="tree-pick"
          checked={isPicked}
          aria-label={`选择：${item.title || "未命名会话"}`}
          onChange={() => togglePick(item.id)}
          onClick={(e) => e.stopPropagation()}
        />
        {hasKids ? (
          <button
            type="button"
            className="tree-twist"
            aria-label={expanded ? "折叠子会话" : "展开子会话"}
            aria-expanded={expanded}
            onClick={(e) => {
              e.stopPropagation();
              toggleConv(item.id);
            }}
          >
            <ChevronRight className={expanded ? "rotate-90" : undefined} />
          </button>
        ) : (
          <span className="tree-twist" aria-hidden />
        )}
        <button
          type="button"
          className="tree-label"
          aria-current={active ? "true" : undefined}
          onClick={() => onSelect(item)}
          title={item.title || "未命名会话"}
        >
          <FileText className="tree-icon" data-kind={depth > 0 ? "child" : "session"} />
          <span className="tree-name">
            {item.pinned && <Star className="tree-pin" aria-label="已置顶" />}
            {item.title || "未命名会话"}
          </span>
          {hasKids ? (
            <span className="tree-badge" title="子会话数">
              {item.child_count}
            </span>
          ) : null}
          {item.running && <span className="tree-live" role="img" aria-label="运行中" />}
        </button>
        {/* 一个「更多」按钮代替四五个图标：这一行在 240px 的侧栏里，
            并排四个图标会把标题挤成省略号。点开后所有操作竖排显示。

            菜单必须挂在这个 span 内部：.tree-actions 是绝对定位且浮在行上层，
            挂在行上会被它整块盖住，点不到任何一项。 */}
        <span className="tree-actions">
          <Button
            variant="ghost"
            size="icon-xs"
            disabled={busy !== undefined}
            aria-label={`操作：${item.title}`}
            aria-haspopup="menu"
            aria-expanded={menuFor === item.id}
            title="操作"
            onClick={(e) => {
              e.stopPropagation();
              openMenu(item.id, e.currentTarget);
            }}
          >
            <EllipsisVertical />
          </Button>
          {menuFor === item.id && (
            <div className="tree-menu" role="menu" data-up={menuUp || undefined}>
              <p className="tree-menu-head">归类到任务</p>
              <button
                type="button"
                role="menuitem"
                className="tree-menu-item"
                data-current={(item.folder_id ?? 0) === 0 || undefined}
                onClick={() => {
                  setMenuFor(null);
                  void moveTo(item, 0);
                }}
              >
                <FolderInput /> 未归类
              </button>
              {folders.map((f) => (
                <button
                  key={f.id}
                  type="button"
                  role="menuitem"
                  className="tree-menu-item"
                  data-current={item.folder_id === f.id || undefined}
                  onClick={() => {
                    setMenuFor(null);
                    void moveTo(item, f.id);
                  }}
                >
                  <FolderOpen /> {f.name}
                </button>
              ))}
              <div className="tree-menu-sep" />
              <button
                type="button"
                role="menuitem"
                className="tree-menu-item"
                disabled={busy !== undefined}
                onClick={() => {
                  setMenuFor(null);
                  void togglePin(item);
                }}
              >
                <Pin /> {item.pinned ? "取消置顶" : "置顶"}
              </button>
              <button
                type="button"
                role="menuitem"
                className="tree-menu-item"
                disabled={busy !== undefined}
                onClick={() => {
                  setMenuFor(null);
                  void act(item, "rename");
                }}
              >
                <Pencil /> 重命名
              </button>
              <button
                type="button"
                role="menuitem"
                className="tree-menu-item"
                data-danger="true"
                disabled={busy !== undefined}
                onClick={() => {
                  setMenuFor(null);
                  void act(item, "delete");
                }}
              >
                <Trash2 /> 删除
              </button>
            </div>
          )}
        </span>
      </div>
    );
  }

  function renderConv(node: ConvNode, depth: number): React.ReactNode {
    const expanded = !collapsedConvs.has(node.conversation.id);
    return (
      <div key={node.conversation.id}>
        {convRow(node.conversation, depth, expanded)}
        {expanded && node.children.map((child) => renderConv(child, depth + 1))}
      </div>
    );
  }

  async function createFolder() {
    const name = window.prompt("新任务名称（例如：强网杯-ThemeForge）");
    if (!name?.trim()) return;
    try {
      const folder = await api.createConvFolder(name.trim());
      await onReload();
      onSelectFolder(folder);
    } catch (e) {
      toast.error((e as Error).message);
    }
  }

  async function editFolder(folder: ConvFolder, kind: "rename" | "pin" | "delete") {
    if (folder.id === 0) return; // synthetic 未归类
    let name: string | null = null;
    if (kind === "rename") {
      name = window.prompt("重命名任务", folder.name);
      if (!name?.trim()) return;
    }
    if (kind === "delete" && !window.confirm(`删除任务「${folder.name}」？里面的会话不会被删除，会回到「未归类」。`))
      return;
    try {
      if (kind === "rename" && name) await api.updateConvFolder(folder.id, { name: name.trim() });
      if (kind === "pin") await api.updateConvFolder(folder.id, { pinned: !folder.pinned });
      if (kind === "delete") await api.deleteConvFolder(folder.id);
      await onReload();
    } catch (e) {
      toast.error((e as Error).message);
    }
  }

  return (
    <aside className="conversation-sidebar" aria-label="任务管理">
      <div className="tree-head">
        <div className="tree-head-title">
          <h2>会话管理</h2>
          <Button variant="ghost" size="icon-sm" aria-label="刷新" disabled={loading} onClick={() => void onReload()}>
            <RefreshCw />
          </Button>
        </div>
        <div className="tree-head-actions">
          <Button variant="outline" size="sm" className="flex-1" onClick={createFolder} disabled={loading}>
            <FolderPlus /> 新任务
          </Button>
          <Button size="sm" className="flex-1" onClick={() => onNewConversation(selectedFolderId)} disabled={loading}>
            <Plus /> 新对话
          </Button>
        </div>
        <Input
          aria-label="搜索"
          placeholder="搜索任务、会话、Agent…"
          value={query}
          onChange={(e) => setQuery(e.target.value)}
        />
        {/* 批量操作条：勾选后可归档（保留记录）或删除（不可撤销）。
            归档放在前面，因为它是这两者里安全的那个。 */}
        <div className="tree-batch">
          <label className="tree-pickall">
            <input
              type="checkbox"
              checked={allPicked}
              ref={(el) => {
                if (el) el.indeterminate = picked.size > 0 && !allPicked;
              }}
              onChange={togglePickAll}
              aria-label="全选当前列表"
            />
            <span>{picked.size > 0 ? `已选 ${picked.size}` : "全选"}</span>
          </label>
          <Button
            variant="outline"
            size="xs"
            disabled={picked.size === 0 || archiving}
            onClick={() => void batchArchive(!showArchived)}
            title={showArchived ? "把选中的会话恢复到工作列表" : "从工作列表收起，保留全部记录"}
          >
            <Archive /> {showArchived ? "恢复" : "归档"}
          </Button>
          <Button
            variant="ghost"
            size="xs"
            className="text-destructive"
            disabled={picked.size === 0 || archiving}
            onClick={() => void batchDelete()}
            title="永久删除，无法撤销"
          >
            <Trash2 /> 删除
          </Button>
        </div>
        {archivedCount > 0 && (
          <button type="button" className="tree-archived-toggle" onClick={() => setShowArchived(!showArchived)}>
            {showArchived ? "隐藏已归档" : `显示已归档（${archivedCount}）`}
          </button>
        )}
      </div>

      <div className="tree-body">
        {error && (
          <p role="alert" className="p-2 text-destructive">
            加载失败：{error}
          </p>
        )}
        {loading && (
          <p role="status" className="p-2 text-muted-foreground">
            正在加载…
          </p>
        )}
        {!loading && !error && groups.length === 0 && (
          <p className="p-2 text-muted-foreground">{query ? "没有匹配项" : "还没有任务。点「新任务」建一个。"}</p>
        )}

        {groups.map(({ folder, roots }) => {
          const open = !collapsedFolders.has(folder.id);
          const active = selectedFolderId === folder.id;
          return (
            <div key={folder.id || "unfiled"} className="tree-group">
              <div
                className="tree-row"
                data-active={active || undefined}
                data-picked={picked.has(-folder.id) || undefined}
                onMouseLeave={() => closeMenuOf(-folder.id)}
              >
                {folder.id !== 0 ? (
                  <input
                    type="checkbox"
                    className="tree-pick"
                    checked={picked.has(-folder.id)}
                    aria-label={`选择任务：${folder.name}`}
                    onChange={() => togglePick(-folder.id)}
                    onClick={(e) => e.stopPropagation()}
                  />
                ) : (
                  <span className="tree-pick-spacer" aria-hidden />
                )}
                <button
                  type="button"
                  className="tree-twist"
                  aria-label={open ? "收起任务" : "展开任务"}
                  aria-expanded={open}
                  onClick={() => toggleFolder(folder.id)}
                >
                  <ChevronRight className={open ? "rotate-90" : undefined} />
                </button>
                <button type="button" className="tree-label" onClick={() => onSelectFolder(folder)} title="打开线索区">
                  {open ? (
                    <FolderOpen className="tree-icon" data-kind="open" />
                  ) : (
                    <Folder className="tree-icon" data-kind="folder" />
                  )}
                  <span className="tree-name">
                    {folder.pinned && <Star className="tree-pin" aria-label="已置顶" />}
                    {folder.name}
                  </span>
                  <span className="tree-count">{folder.conversation_count}</span>
                </button>
                {folder.id !== 0 && (
                  <>
                    <span className="tree-actions">
                      <Button
                        variant="ghost"
                        size="icon-xs"
                        aria-label={`任务操作：${folder.name}`}
                        aria-haspopup="menu"
                        aria-expanded={menuFor === -folder.id}
                        title="操作"
                        onClick={(e) => {
                          e.stopPropagation();
                          openMenu(-folder.id, e.currentTarget);
                        }}
                      >
                        <EllipsisVertical />
                      </Button>
                    </span>
                    {menuFor === -folder.id && (
                      <div className="tree-menu" role="menu" data-up={menuUp || undefined}>
                        <button
                          type="button"
                          role="menuitem"
                          className="tree-menu-item"
                          onClick={() => {
                            setMenuFor(null);
                            void editFolder(folder, "pin");
                          }}
                        >
                          <Pin /> {folder.pinned ? "取消置顶" : "置顶"}
                        </button>
                        <button
                          type="button"
                          role="menuitem"
                          className="tree-menu-item"
                          onClick={() => {
                            setMenuFor(null);
                            void editFolder(folder, "rename");
                          }}
                        >
                          <Pencil /> 重命名
                        </button>
                        <button
                          type="button"
                          role="menuitem"
                          className="tree-menu-item"
                          data-danger="true"
                          onClick={() => {
                            setMenuFor(null);
                            void editFolder(folder, "delete");
                          }}
                        >
                          <Trash2 /> 删除
                        </button>
                      </div>
                    )}
                  </>
                )}
              </div>

              {open && (
                <div className="tree-children">
                  {/* 线索区 is a first-class entry under the task, next to (not
                      behind) the conversations: it is where the operator writes,
                      and burying it behind a folder click made it feel like a
                      mode you get stuck in rather than a place you visit. */}
                  <div className="tree-row" data-active={clueActive ? true : undefined} data-clue="true">
                    <span className="tree-twist" aria-hidden />
                    <button
                      type="button"
                      className="tree-label"
                      aria-current={clueActive ? "true" : undefined}
                      onClick={() => onSelectFolder(folder)}
                    >
                      <NotebookPen className="tree-icon" data-kind="clue" />
                      <span className="tree-name">线索区</span>
                      <span className="tree-count">{folder.clue_markdown.trim() ? "有" : "空"}</span>
                    </button>
                  </div>

                  {roots.length === 0 ? (
                    <button type="button" className="tree-empty" onClick={() => onNewConversation(folder.id)}>
                      <FilePlus2 className="size-3.5" /> 在这个任务里新建对话
                    </button>
                  ) : (
                    roots.map((root) => renderConv(root, 0))
                  )}
                </div>
              )}
            </div>
          );
        })}
      </div>
    </aside>
  );
}
