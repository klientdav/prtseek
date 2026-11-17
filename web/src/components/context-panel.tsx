"use client";

import * as React from "react";

import { ChevronRight, Layers } from "lucide-react";

import styles from "@/components/chat-workspace.module.css";
import type { ConvContext, DelegationNode } from "@/lib/workflows-api";
import { cn } from "@/lib/utils";

// ContextPanel is the right-hand rail beside the transcript: how full the
// model's context window is, what is filling it, and when it will be compacted.
//
// The breakdown answers the question a single percentage cannot: "what is
// eating my context". In practice it is almost always tool output — the agent
// dumps a 30k-char decompiler listing and three of those are most of the window
// — so that row is called out and the delegation remedy is stated next to it.

function humanTokens(n: number): string {
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(2)}M`;
  if (n >= 1_000) return `${(n / 1_000).toFixed(n >= 100_000 ? 0 : 1)}k`;
  return String(n);
}

// Category rows, ordered the way Claude Code presents them. `key` indexes into
// the breakdown; `tone` selects the swatch colour.
const CATEGORY_ROWS: { key: keyof ConvContext["categories"]; label: string; tone: string }[] = [
  { key: "tool_results", label: "工具输出", tone: "tool" },
  { key: "assistant_text", label: "助手回复 / 思考", tone: "assistant" },
  { key: "user_text", label: "用户消息", tone: "user" },
  { key: "tool_schemas", label: "工具定义", tone: "tools" },
  { key: "system_prompt", label: "系统提示", tone: "system" },
  { key: "skills", label: "技能", tone: "skills" },
  { key: "memory", label: "历史经验", tone: "memory" },
];

function Row({
  label,
  tokens,
  total,
  tone,
  hint,
}: {
  label: string;
  tokens: number;
  total: number;
  tone: string;
  hint?: string;
}) {
  const pct = total > 0 ? Math.round((tokens / total) * 100) : 0;
  if (tokens <= 0) return null;
  return (
    <div className={styles.contextCatRow} title={hint}>
      <span className={styles.contextCatSwatch} data-tone={tone} />
      <span className={styles.contextCatLabel}>{label}</span>
      {/* A bar next to the number: the percentage tells you the rank, the bar
          tells you the shape of the distribution at a glance, which is what
          "what is eating my context" actually asks. */}
      <span className={styles.contextCatBar}>
        <span className={styles.contextCatBarFill} data-tone={tone} style={{ width: `${Math.min(100, pct)}%` }} />
      </span>
      <span className={styles.contextCatValue}>{humanTokens(tokens)}</span>
      <span className={styles.contextCatPct}>{pct}%</span>
    </div>
  );
}

export function ContextPanel({
  context,
  tree,
  selectedId,
  onSelect,
}: {
  context: ConvContext | null;
  tree: DelegationNode[];
  selectedId: number;
  onSelect: (id: number) => void;
}) {
  const [open, setOpen] = React.useState(true);
  const [showTools, setShowTools] = React.useState(false);

  const compactAt = context?.compact_at_tokens ?? 0;
  const promptTokens = context?.prompt_tokens ?? 0;
  // Occupancy measured against the compaction line: 100% == compaction imminent.
  // Scaling to the raw window would sit at 60% while compaction is about to fire.
  const toCompact = compactAt > 0 ? Math.min(100, Math.round((promptTokens / compactAt) * 100)) : 0;
  const danger = toCompact >= 80;
  const remaining = Math.max(0, compactAt - promptTokens);
  const cats = context?.categories;
  // Two different questions, two different denominators:
  //   used  — "of everything I'm carrying, what is this?"  → the category rows
  //   whole — "how full is the window?"                    → the free row
  // Using one number for both was the bug: rows summed to ~130% because `total`
  // counted only the used portion while `free` was measured against the window.
  const used = cats?.total ?? 0;
  const windowDenom = cats?.denominator || used;
  const windowTokens = context?.window_tokens ?? 0;

  const children = tree.filter((n) => n.parent_id === selectedId);
  const self = tree.find((n) => n.id === selectedId);
  const siblings =
    self && self.parent_id ? tree.filter((n) => n.parent_id === self.parent_id) : [];

  return (
    <aside className={styles.contextRail} aria-label="上下文占用">
      <div className={styles.contextHeading}>
        <span className={styles.contextCode}>CONTEXT / 上下文</span>
        <button
          type="button"
          className="text-muted-foreground"
          aria-label={open ? "收起" : "展开"}
          onClick={() => setOpen(!open)}
        >
          <ChevronRight className={cn("size-3.5 transition-transform", open && "rotate-90")} />
        </button>
      </div>

      <div className={styles.contextBody}>
        <div className={styles.contextGauge}>
          <div className={styles.contextGaugeHead}>
            <span className={styles.contextGaugeValue}>{toCompact}%</span>
            <span className={styles.contextGaugeLabel}>距压缩线</span>
            <span className={styles.contextGaugeMeta2}>{humanTokens(compactAt)}</span>
          </div>
          <div className={styles.contextBar}>
            <span
              className={styles.contextBarFill}
              data-danger={danger || undefined}
              style={{ width: `${Math.min(100, toCompact)}%` }}
            />
          </div>
          <div className={styles.contextGaugeMeta}>
            <span>{humanTokens(promptTokens)} / {humanTokens(compactAt)}</span>
            <span data-danger={danger || undefined}>剩余 {humanTokens(remaining)}</span>
          </div>
          {context?.source === "none" && <p className={styles.contextHint}>本轮还没有模型调用，占用为 0。</p>}
        </div>

        {open && cats && (
          <>
            <div className={styles.contextSection}>
              <span className={styles.contextSectionTitle}><Layers className="size-3" /> 占用分解</span>
              {CATEGORY_ROWS.map((row) => (
                <Row
                  key={row.key}
                  label={row.label}
                  tokens={cats[row.key] as number}
                  total={used}
                  tone={row.tone}
                  hint={row.key === "tool_results" ? "工具输出的原始内容——重复性的大产出应该派给子 agent" : undefined}
                />
              ))}
              {cats.free > 0 && (
                <div className={styles.contextCatRow} data-muted>
                  <span className={styles.contextCatSwatch} data-tone="free" />
                  <span className={styles.contextCatLabel}>可用余量</span>
                  <span className={styles.contextCatBar}>
                    <span
                      className={styles.contextCatBarFill}
                      data-tone="free"
                      style={{
                        width: `${windowDenom > 0 ? Math.min(100, Math.round((cats.free / windowDenom) * 100)) : 0}%`,
                      }}
                    />
                  </span>
                  <span className={styles.contextCatValue}>{humanTokens(cats.free)}</span>
                  <span className={styles.contextCatPct}>
                    {windowDenom > 0 ? `${Math.round((cats.free / windowDenom) * 100)}%` : ""}
                  </span>
                </div>
              )}
              {used > 0 && cats.tool_results > used * 0.4 && (
                <p className={styles.contextWarn}>
                  工具输出占了 {Math.round((cats.tool_results / used) * 100)}%——重复性的大产出应通过 delegate_agent 交给子会话，别灌进主上下文。
                </p>
              )}
            </div>

            {context?.top_tools && context.top_tools.length > 0 && (
              <div className={styles.contextSection}>
                <button
                  type="button"
                  className={styles.contextSectionTitle}
                  onClick={() => setShowTools(!showTools)}
                >
                  <ChevronRight className={cn("size-3 transition-transform", showTools && "rotate-90")} />
                  最占上下文的工具（{context.top_tools.length}）
                </button>
                {showTools &&
                  context.top_tools.map((t) => (
                    <div key={t.name} className={styles.contextCatRow} data-muted>
                      <span className={styles.contextCatLabel} title={t.name}>{t.name}</span>
                      <span className={styles.contextCatValue}>{humanTokens(t.tokens)}</span>
                    </div>
                  ))}
              </div>
            )}

            <div className={styles.contextSection}>
              <span className={styles.contextSectionTitle}>本次会话累计</span>
              <div className={styles.contextCatRow} data-muted>
                <span className={styles.contextCatLabel}>输入</span>
                <span className={styles.contextCatValue}>{humanTokens(context?.spent_input_tokens ?? 0)}</span>
              </div>
              <div className={styles.contextCatRow} data-muted>
                <span className={styles.contextCatLabel}>输出</span>
                <span className={styles.contextCatValue}>{humanTokens(context?.spent_output_tokens ?? 0)}</span>
              </div>
              <div className={styles.contextCatRow} data-muted>
                <span className={styles.contextCatLabel}>压缩线 / 窗口</span>
                <span className={styles.contextCatValue}>
                  {humanTokens(compactAt)} / {humanTokens(windowTokens)}
                </span>
              </div>
              {/* Below 1280 the rail is a drawer, so say so rather than letting a
                  narrow window look like a broken panel. */}
              <p className={styles.contextHint}>
                窗口宽度小于 1280px 时，点顶栏「上下文 N%」按钮开合本面板。
              </p>
            </div>

            {children.length > 0 && (
              <div className={styles.contextSection}>
                <span className={styles.contextSectionTitle}>子会话（{children.length}）</span>
                {children.map((child) => (
                  <button key={child.id} type="button" className={styles.contextChild} onClick={() => onSelect(child.id)}>
                    <span className={styles.contextChildDot} data-live={child.running || undefined} />
                    <span className="min-w-0 flex-1 truncate">{child.title || `会话 #${child.id}`}</span>
                    <span className="text-muted-foreground text-[10px]">{child.agent_key}</span>
                  </button>
                ))}
              </div>
            )}

            {siblings.length > 1 && (
              <div className={styles.contextSection}>
                <span className={styles.contextSectionTitle}>同级会话（{siblings.length}）</span>
                {siblings.map((sib) => (
                  <button
                    key={sib.id}
                    type="button"
                    className={styles.contextChild}
                    data-active={sib.id === selectedId || undefined}
                    onClick={() => onSelect(sib.id)}
                  >
                    <span className={styles.contextChildDot} data-live={sib.running || undefined} />
                    <span className="min-w-0 flex-1 truncate">{sib.title || `会话 #${sib.id}`}</span>
                  </button>
                ))}
              </div>
            )}
          </>
        )}
      </div>
    </aside>
  );
}
