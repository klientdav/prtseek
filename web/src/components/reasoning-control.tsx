"use client";

import * as React from "react";

import { BrainIcon, CheckIcon, ChevronDownIcon } from "lucide-react";
import { toast } from "sonner";

import { personalApi } from "@/lib/personal-api";
import { cn } from "@/lib/utils";
import styles from "@/components/chat-workspace.module.css";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";

const labels: Record<string, string> = {
  none: "关闭",
  minimal: "最少",
  low: "低",
  medium: "中",
  high: "高",
  xhigh: "最高",
  max: "最大",
  ultra: "极高",
};

// ReasoningControl is the thinking-intensity picker that sits next to the model
// picker. It is a popover (a dropdown list) rather than a native <select> so the
// effort levels can carry a one-line explanation each — "低" vs "高" is not
// self-explanatory, and the wrong choice here is expensive (high effort on a
// trivial recon step burns tokens; low effort on crypto wastes the whole run).
export function ReasoningControl({
  profileId,
  value,
  onChange,
  disabled = false,
  align = "end",
}: {
  profileId?: number;
  value: string;
  onChange: (value: string) => void | Promise<void>;
  disabled?: boolean;
  align?: "start" | "end";
}) {
  const [efforts, setEfforts] = React.useState<string[]>([]);
  const [busy, setBusy] = React.useState(false);
  const [loading, setLoading] = React.useState(false);
  const [open, setOpen] = React.useState(false);
  const [hint, setHint] = React.useState("");
  const version = React.useRef(0);

  React.useEffect(() => {
    const current = ++version.current;
    setEfforts([]);
    setBusy(false);
    setHint("");
    if (!profileId) {
      setLoading(false);
      return;
    }
    setLoading(true);
    personalApi
      .capabilities(profileId)
      .then((result) => {
        if (version.current !== current) return;
        setEfforts(result.reasoning_efforts.filter(Boolean));
        setHint(
          result.reasoning_efforts.filter(Boolean).length
            ? "选择非默认强度时会先验证接口是否支持，下一轮生效"
            : "该模型尚未确认可调强度，使用模型默认",
        );
      })
      .catch(() => {
        if (version.current === current) setHint("无法读取模型能力，暂用模型默认");
      })
      .finally(() => {
        if (version.current === current) setLoading(false);
      });
    return () => {
      version.current++;
    };
  }, [profileId]);

  async function choose(next: string) {
    if (!profileId || busy) return;
    const current = version.current;
    setBusy(true);
    try {
      if (next) {
        const result = await personalApi.verifyEffort(profileId, next);
        if (!result.verified) throw new Error(result.error || "接口没有确认此强度，请使用模型默认");
      }
      if (version.current === current) await onChange(next);
      setOpen(false);
    } catch (e) {
      if (version.current === current) toast.error((e as Error).message);
    } finally {
      if (version.current === current) setBusy(false);
    }
  }

  const currentLabel = value ? labels[value] ?? value : "默认";

  return (
    <Popover open={open} onOpenChange={disabled || busy ? undefined : setOpen}>
      <PopoverTrigger asChild>
        <button
          type="button"
          disabled={disabled || busy || loading || !profileId}
          className={cn(styles.profileButton, "disabled:pointer-events-none disabled:opacity-40")}
          title={hint || "思考强度"}
        >
          <BrainIcon className="size-3.5 shrink-0" />
          <span className="truncate">{busy ? "验证中…" : `思考 ${currentLabel}`}</span>
          <ChevronDownIcon className="size-3" />
        </button>
      </PopoverTrigger>
      <PopoverContent align={align} className={cn(styles.profileMenu, "w-64 max-w-[calc(100vw-24px)]")}>
        <p className={cn(styles.eyebrow, "px-2 py-2")}>THINKING / 思考强度</p>
        <button
          type="button"
          onClick={() => void choose("")}
          className={cn(styles.profileOption, !value && styles.profileOptionActive)}
        >
          <span className="flex items-center gap-2 text-sm">
            {!value && <CheckIcon className="size-3" />}模型默认
          </span>
          <span className="text-muted-foreground text-xs">不发送强度参数，用模型自身默认</span>
        </button>
        {value && !efforts.includes(value) && (
          <button type="button" onClick={() => void choose(value)} className={cn(styles.profileOption, styles.profileOptionActive)}>
            <span className="flex items-center gap-2 text-sm">
              <CheckIcon className="size-3" />
              {labels[value] ?? value}（待确认）
            </span>
          </button>
        )}
        {efforts.map((effort) => (
          <button
            key={effort}
            type="button"
            onClick={() => void choose(effort)}
            className={cn(styles.profileOption, value === effort && styles.profileOptionActive)}
          >
            <span className="flex items-center gap-2 text-sm">
              {value === effort && <CheckIcon className="size-3" />}
              {labels[effort] ?? effort}
            </span>
            <span className="text-muted-foreground text-xs">{effortHint(effort)}</span>
          </button>
        ))}
        {efforts.length === 0 && !loading && (
          <p className="px-2 py-2 text-xs text-muted-foreground">{hint}</p>
        )}
      </PopoverContent>
    </Popover>
  );
}

// effortHint explains what each level buys, so the choice is not a guess.
function effortHint(effort: string): string {
  switch (effort) {
    case "minimal":
      return "几乎不思考，最快，适合纯执行步骤";
    case "low":
      return "少量思考，快；适合检索/枚举等机械步骤";
    case "medium":
      return "平衡";
    case "high":
      return "深入思考，慢；适合逆向/密码分析";
    case "xhigh":
      return "更深入，更慢更贵";
    case "max":
      return "最大强度，最慢最贵；留给最难的题";
    case "ultra":
      return "极高，仅在确实需要时使用";
    default:
      return "";
  }
}
