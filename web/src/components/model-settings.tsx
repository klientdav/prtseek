"use client";

import * as React from "react";

import { Check, ChevronDown, Plus, Search, Settings2, Trash2 } from "lucide-react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { NativeSelect } from "@/components/ui/native-select";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { api } from "@/lib/api";
import type { LLMProfile, ModelHealth } from "@/lib/types";

export function ModelEditor({
  profile,
  onSaved,
  initial = false,
}: {
  profile?: LLMProfile;
  onSaved: () => void;
  initial?: boolean;
}) {
  const [name, setName] = React.useState(profile?.name ?? "");
  const [format, setFormat] = React.useState<LLMProfile["format"]>(profile?.format ?? "openai");
  const [baseUrl, setBaseUrl] = React.useState(profile?.base_url ?? "");
  const [key, setKey] = React.useState("");
  const [model, setModel] = React.useState(profile?.model ?? "");
  const [models, setModels] = React.useState<string[]>([]);
  const [modelQuery, setModelQuery] = React.useState("");
  const [modelsOpen, setModelsOpen] = React.useState(false);
  const [makeDefault, setMakeDefault] = React.useState(initial === true || profile?.is_default === true);
  const [busy, setBusy] = React.useState("");
  const [error, setError] = React.useState("");
  const [tested, setTested] = React.useState("");
  const id = profile ? Number(profile.id) : undefined;

  async function loadModels() {
    setBusy("models");
    setError("");
    try {
      const result = await api.fetchLLMModels(format, baseUrl.trim(), key, "", id);
      if (!result.ok || !result.models?.length)
        throw new Error(result.error || "接口没有返回模型列表，请手动填写模型 ID。");
      const complete = [...new Set(result.models)].sort((a, b) => a.localeCompare(b));
      setModels(complete);
      if (!model) setModel(result.models[0]);
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy("");
    }
  }
  async function save() {
    setError("");
    setTested("");
    if (!model.trim() || (!key.trim() && !profile?.api_key_hint)) {
      setError("请填写 API Key 和模型。");
      return;
    }
    setBusy("save");
    try {
      const result = await api.testLLM(format, model.trim(), baseUrl.trim(), key, "", "", "", id, true, "");
      if (!result.ok) throw new Error(result.error || "模型未返回有效回复");
      setTested(`连接成功 · ${result.latency_ms ?? "—"} ms${result.reply ? ` · ${result.reply}` : ""}`);
      const saved = await api.saveLLMProfile({
        ...(profile ? { ...profile, id } : {}),
        name: name.trim() || model.trim(),
        format,
        base_url: baseUrl.trim(),
        api_key: key,
        model: model.trim(),
        // Personal mode deliberately does not retain invisible request modifiers.
        proxy: "",
        session_header_key: "",
        reasoning_effort: "",
        thinking_type: "",
        streaming: true,
        pool_exclude: true,
      });
      if (makeDefault || initial) await api.activateLLMProfile(String(saved.id));
      toast.success("模型配置已验证并保存");
      window.dispatchEvent(new Event("prtseek-models-updated"));
      onSaved();
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy("");
    }
  }

  return (
    <div className="space-y-4">
      <div className="space-y-1.5">
        <Label htmlFor="model-format">接口类型</Label>
        <NativeSelect
          id="model-format"
          className="w-full"
          value={format}
          onChange={(e) => setFormat(e.target.value as LLMProfile["format"])}
          disabled={!!busy}
        >
          <option value="openai">OpenAI 兼容接口</option>
          <option value="openai-responses">Responses 接口</option>
          <option value="anthropic">Anthropic 接口</option>
        </NativeSelect>
      </div>
      <div className="space-y-1.5">
        <Label htmlFor="model-url">Base URL</Label>
        <Input
          id="model-url"
          placeholder={format === "anthropic" ? "https://api.anthropic.com" : "https://api.example.com/v1"}
          value={baseUrl}
          onChange={(e) => setBaseUrl(e.target.value)}
          disabled={!!busy}
          autoComplete="off"
        />
      </div>
      <div className="space-y-1.5">
        <Label htmlFor="model-key">API Key / SK</Label>
        <Input
          id="model-key"
          type="password"
          placeholder={profile?.api_key_hint ? `已保存 ${profile.api_key_hint}，留空保持` : "输入服务商提供的密钥"}
          value={key}
          onChange={(e) => setKey(e.target.value)}
          disabled={!!busy}
          autoComplete="new-password"
        />
      </div>
      <div className="space-y-1.5">
        <Label htmlFor="model-id">模型</Label>
        <div className="flex flex-col gap-2 sm:flex-row">
          <Input
            id="model-id"
            placeholder="选择或输入模型 ID"
            value={model}
            onChange={(e) => setModel(e.target.value)}
            disabled={!!busy}
          />
          <Button
            type="button"
            variant="outline"
            onClick={loadModels}
            disabled={!!busy || (!key && !profile?.api_key_hint)}
          >
            {busy === "models" ? "获取中…" : "获取模型"}
          </Button>
        </div>
        {models.length > 0 && (
          <Popover open={modelsOpen} onOpenChange={setModelsOpen}>
            <PopoverTrigger asChild>
              <Button type="button" variant="outline" className="w-full justify-between font-normal">
                <span>浏览全部模型</span>
                <span className="flex items-center gap-2 text-muted-foreground">
                  {models.length} 个
                  <ChevronDown className="size-4" />
                </span>
              </Button>
            </PopoverTrigger>
            <PopoverContent align="start" className="w-[var(--radix-popover-trigger-width)] gap-0 border p-0">
              <div className="flex items-center gap-2 border-b px-3">
                <Search className="size-4 shrink-0 text-muted-foreground" />
                <Input
                  aria-label="搜索模型"
                  value={modelQuery}
                  onChange={(event) => setModelQuery(event.target.value)}
                  placeholder="按模型 ID 搜索"
                  className="border-0 bg-transparent px-0 focus-visible:ring-0"
                />
              </div>
              <div role="listbox" aria-label="完整模型列表" className="max-h-80 overflow-y-auto p-1">
                {models
                  .filter((item) => item.toLowerCase().includes(modelQuery.trim().toLowerCase()))
                  .map((item) => (
                    <button
                      key={item}
                      type="button"
                      role="option"
                      aria-selected={model === item}
                      className="flex min-h-11 w-full items-center justify-between border-b px-3 py-2 text-left font-mono text-sm last:border-b-0 hover:bg-accent focus-visible:bg-accent"
                      onClick={() => {
                        setModel(item);
                        setModelsOpen(false);
                      }}
                    >
                      <span className="min-w-0 break-all">{item}</span>
                      {model === item && <Check className="ml-3 size-4 shrink-0 text-primary" />}
                    </button>
                  ))}
                {models.every((item) => !item.toLowerCase().includes(modelQuery.trim().toLowerCase())) && (
                  <p className="p-4 text-center text-sm text-muted-foreground">没有匹配的模型</p>
                )}
              </div>
            </PopoverContent>
          </Popover>
        )}
        <p className="text-xs text-muted-foreground">
          {models.length > 0
            ? `已读取全部 ${models.length} 个模型；可搜索、选择或直接填写模型 ID。`
            : "服务不支持模型列表时，可以直接填写模型 ID。"}
        </p>
      </div>
      <div className="space-y-1.5">
        <Label htmlFor="model-name">配置名称（可选）</Label>
        <Input
          id="model-name"
          placeholder="默认使用模型名称"
          value={name}
          onChange={(e) => setName(e.target.value)}
          disabled={!!busy}
        />
      </div>
      {!initial && (
        <label className="flex items-center gap-2 text-sm">
          <input
            type="checkbox"
            checked={makeDefault}
            onChange={(e) => setMakeDefault(e.target.checked)}
            disabled={!!busy}
          />
          设为默认模型
        </label>
      )}
      {profile && (profile.proxy || profile.session_header_key) && (
        <p className="text-sm text-amber-600">
          此旧配置含额外连接参数。保存为基本配置会移除这些参数，请以本次连接测试结果为准。
        </p>
      )}
      {error && (
        <p role="alert" className="rounded-md bg-destructive/10 p-3 text-sm text-destructive whitespace-pre-wrap">
          {error}
        </p>
      )}
      {tested && (
        <p role="status" className="text-sm text-emerald-600">
          {tested}
        </p>
      )}
      <Button className="w-full" onClick={save} disabled={!!busy}>
        {busy === "save" ? "正在测试并保存…" : "测试并保存"}
      </Button>
    </div>
  );
}

export function ModelSettings() {
  const [profiles, setProfiles] = React.useState<LLMProfile[]>([]);
  const [loading, setLoading] = React.useState(true);
  const [error, setError] = React.useState("");
  const [editor, setEditor] = React.useState<LLMProfile | "new" | null>(null);
  const load = React.useCallback(async () => {
    try {
      setProfiles(await api.llmProfiles());
      setError("");
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setLoading(false);
    }
  }, []);
  React.useEffect(() => {
    void load();
  }, [load]);
  async function activate(p: LLMProfile) {
    try {
      await api.activateLLMProfile(String(p.id));
      await load();
      window.dispatchEvent(new Event("prtseek-models-updated"));
    } catch (e) {
      toast.error((e as Error).message);
    }
  }
  async function remove(p: LLMProfile) {
    if (!window.confirm(`删除模型配置“${p.name}”？历史会话不会被删除。`)) return;
    try {
      await api.deleteLLMProfile(String(p.id));
      await load();
      window.dispatchEvent(new Event("prtseek-models-updated"));
    } catch (e) {
      toast.error((e as Error).message);
    }
  }
  return (
    <section className="space-y-5">
      <div className="flex items-center justify-between gap-3">
        <div>
          <h1 className="text-2xl font-semibold">模型设置</h1>
          <p className="mt-1 text-sm text-muted-foreground">
            保存连接信息，在每段对话下方选择模型和思考强度。另可在下方为「看图」和「卡住时判断」分别指定专用模型。
          </p>
        </div>
        <Button onClick={() => setEditor("new")}>
          <Plus className="size-4" />
          添加模型
        </Button>
      </div>
      {error && (
        <p role="alert" className="text-destructive">
          {error}
        </p>
      )}
      {loading ? (
        <p className="text-sm text-muted-foreground">正在读取模型…</p>
      ) : profiles.length === 0 ? (
        <div className="rounded-xl border border-dashed p-8 text-center">
          <p className="mb-4 text-muted-foreground">还没有模型配置，添加后即可开始对话。</p>
          <Button onClick={() => setEditor("new")}>配置第一个模型</Button>
        </div>
      ) : (
        <div className="space-y-3">
          {profiles.map((p) => (
            <article key={p.id} className="flex flex-wrap items-center justify-between gap-4 rounded-xl border p-4">
              <div className="min-w-0">
                <div className="flex items-center gap-2 font-medium">
                  {p.name}
                  {p.is_default && <span className="rounded bg-primary/10 px-2 py-0.5 text-xs text-primary">默认</span>}
                </div>
                <p className="mt-1 break-all text-sm text-muted-foreground">
                  {p.model} · {p.format}
                </p>
              </div>
              <div className="flex items-center gap-1">
                {!p.is_default && (
                  <Button variant="ghost" size="sm" onClick={() => activate(p)}>
                    <Check className="size-4" />
                    设为默认
                  </Button>
                )}
                <Button variant="ghost" size="sm" onClick={() => setEditor(p)}>
                  <Settings2 className="size-4" />
                  编辑
                </Button>
                <Button variant="ghost" size="icon" aria-label={`删除 ${p.name}`} onClick={() => remove(p)}>
                  <Trash2 className="size-4" />
                </Button>
              </div>
            </article>
          ))}
        </div>
      )}
      <Dialog
        open={editor !== null}
        onOpenChange={(open) => {
          if (!open) setEditor(null);
        }}
      >
        <DialogContent className="max-h-[90dvh] overflow-y-auto sm:max-w-lg">
          <DialogHeader>
            <DialogTitle>{editor === "new" ? "添加模型" : "编辑模型"}</DialogTitle>
          </DialogHeader>
          {editor && (
            <ModelEditor
              key={typeof editor === "string" ? editor : editor.id}
              profile={editor === "new" ? undefined : editor}
              initial={profiles.length === 0}
              onSaved={() => {
                setEditor(null);
                void load();
              }}
            />
          )}
        </DialogContent>
      </Dialog>
      <VisionModelCard profiles={profiles} />
      <AdvisorModelCard profiles={profiles} />
    </section>
  );
}

// VisionModelCard picks which LLM profile analyze_media uses to read images and
// video frames. Kept separate from the main model because most text models
// reject image input; the operator points this at a multimodal profile.
function VisionModelCard({ profiles }: { profiles: LLMProfile[] }) {
  const [visionId, setVisionId] = React.useState<string>("0");
  const [healthKey, setHealthKey] = React.useState(0);
  const [saving, setSaving] = React.useState(false);
  React.useEffect(() => {
    api
      .settings()
      .then((s) => setVisionId(s.vision_profile_id ? String(s.vision_profile_id) : "0"))
      .catch(() => undefined);
  }, []);
  async function save(value: string) {
    setSaving(true);
    try {
      await api.setSettings({ vision_profile_id: Number(value) });
      setVisionId(value);
      setHealthKey((k) => k + 1); // 换了模型 → 重新探测，别显示上一个模型的结论
      toast.success(value === "0" ? "已关闭视觉模型" : "视觉模型已更新");
    } catch (e) {
      toast.error((e as Error).message);
    } finally {
      setSaving(false);
    }
  }
  return (
    <div className="space-y-3 rounded-xl border p-4">
      <div>
        <h2 className="font-medium">视觉模型（图片 / 视频分析）</h2>
        <p className="mt-1 text-sm text-muted-foreground">
          选中后 agent 的 <code className="rounded bg-muted px-1">analyze_media</code>{" "}
          工具会把图片、视频帧交给该模型读内容（二维码、截图文字、UI 识别等）。需要选一个支持图片输入的配置（如 GPT-4o /
          Claude / Gemini 系）。视频分析需要本机安装 ffmpeg。
        </p>
      </div>
      <div className="flex flex-wrap items-center gap-2">
        <Select value={visionId} onValueChange={save} disabled={saving || profiles.length === 0}>
          <SelectTrigger className="min-w-[240px] flex-1">
            <SelectValue placeholder="未配置（关闭）" />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="0">未配置（关闭）</SelectItem>
            {profiles.map((p) => (
              <SelectItem key={p.id} value={String(p.id)}>
                {p.name} · {p.model}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        {saving && <span className="text-sm text-muted-foreground">保存中…</span>}
      </div>
      {visionId !== "0" && <ModelHealthRow key={`vision-${visionId}-${healthKey}`} kind="vision" />}
      {profiles.length === 0 && (
        <p className="text-sm text-muted-foreground">先添加一个模型配置，才能为视觉模型选择后端。</p>
      )}
    </div>
  );
}

// AdvisorModelCard picks the JUDGEMENT model.
//
// It is worth its own card rather than another row next to the vision picker
// because it is the one setting that must NOT default to the active profile: the
// whole value of a consult is that a different, stronger model reads the stuck
// run's dossier. Pointing it at the same model the run already uses buys nothing.
function AdvisorModelCard({ profiles }: { profiles: LLMProfile[] }) {
  const [advisorId, setAdvisorId] = React.useState<string>("0");
  const [healthKey, setHealthKey] = React.useState(0);
  const [saving, setSaving] = React.useState(false);
  React.useEffect(() => {
    api
      .settings()
      .then((s) => setAdvisorId(s.advisor_profile_id ? String(s.advisor_profile_id) : "0"))
      .catch(() => undefined);
  }, []);
  async function save(value: string) {
    setSaving(true);
    try {
      await api.setSettings({ advisor_profile_id: Number(value) });
      setAdvisorId(value);
      setHealthKey((k) => k + 1);
      toast.success(value === "0" ? "已关闭判断模型" : "判断模型已更新");
    } catch (e) {
      toast.error((e as Error).message);
    } finally {
      setSaving(false);
    }
  }
  return (
    <div className="space-y-3 rounded-xl border p-4">
      <div>
        <h2 className="font-medium">判断模型（卡住时的策略顾问）</h2>
        <p className="mt-1 text-sm text-muted-foreground">
          当一次运行被机械判定为「原地打转」——连续多次动作没有新增证据，或同一条命令被重复执行——引擎会把
          「已经试过什么、确认了哪些事实、哪条路已经证伪」整理成一份简报交给这个模型，让它给出下一步策略，再把策略注入回该运行。
        </p>
        <ul className="mt-2 list-disc space-y-1 pl-5 text-sm text-muted-foreground">
          <li>
            <strong>应该选一个比日常模型更强的</strong>（同款模型会给出同款思路，这正是卡住的原因）。
          </li>
          <li>它没有工具权限，只做一次判断，不执行任何操作；每次运行最多问它两次。</li>
          <li>不配置也没关系：卡住时仍会给通用换路径建议，只是没有针对性。</li>
        </ul>
      </div>
      <div className="flex flex-wrap items-center gap-2">
        <Select value={advisorId} onValueChange={save} disabled={saving || profiles.length === 0}>
          <SelectTrigger className="min-w-[240px] flex-1">
            <SelectValue placeholder="未配置（用通用建议）" />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="0">未配置（用通用建议）</SelectItem>
            {profiles.map((p) => (
              <SelectItem key={p.id} value={String(p.id)}>
                {p.name} · {p.model}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        {saving && <span className="text-sm text-muted-foreground">保存中…</span>}
      </div>
      {advisorId !== "0" && <ModelHealthRow key={`advisor-${advisorId}-${healthKey}`} kind="advisor" />}
      {profiles.length === 0 && (
        <p className="text-sm text-muted-foreground">先添加一个模型配置，才能为判断模型选择后端。</p>
      )}
    </div>
  );
}

// ModelHealthRow runs a REAL call against the selected profile and reports the
// outcome. It exists because of a measured failure: a campaign ran for hours with
// the vision and judgement models both pointing at a profile whose upstream
// returned "No available channel for model gpt-6-luna" on every call. Nothing in
// the UI showed it — the settings looked configured, the runs completed, the tools
// existed. The only signal was a quiet fallback to OCR-blocks and generic advice.
function ModelHealthRow({ kind }: { kind: "vision" | "advisor" }) {
  const [state, setState] = React.useState<ModelHealth | null>(null);
  const [busy, setBusy] = React.useState(false);
  // No effect on mount: every probe is a real billable model call, so opening the
  // settings page must not spend money. Only the button triggers a check.
  async function check() {
    setBusy(true);
    setState(null);
    try {
      const res = await api.modelHealth([kind]);
      setState(res[kind] ?? null);
    } catch (e) {
      setState({
        ok: false,
        profile_id: 0,
        error: (e as Error).message,
        checked_at: new Date().toISOString(),
      });
    } finally {
      setBusy(false);
    }
  }
  // Flattened deliberately: nested ternaries here were unreadable and lint-flagged.
  let tone = "text-muted-foreground";
  if (state?.ok) tone = "text-emerald-600";
  else if (state && !state.not_set_hint) tone = "text-destructive";
  let status = "尚未检查";
  if (busy) status = "正在真实调用该模型…";
  else if (state?.ok) status = `可用 · ${state.model ?? ""} · ${state.latency_ms ?? "—"} ms`;
  else if (state?.not_set_hint) status = state.not_set_hint;
  else if (state) status = `不可用：${state.error ?? "未知错误"}`;
  return (
    <div className="space-y-1.5 rounded-lg bg-muted/40 p-3">
      <div className="flex flex-wrap items-center gap-2">
        <Button size="sm" variant="outline" onClick={check} disabled={busy}>
          {busy ? "检查中…" : "检查连通性"}
        </Button>
        <span className={`text-sm ${tone}`}>{status}</span>
      </div>
      <p className="text-xs text-muted-foreground">
        这是一次真实调用（视觉模型会收到一张 1×1 图片）。配置存在、Key 有效，但上游模型路由坏掉时，只有这样才能发现。
      </p>
    </div>
  );
}
