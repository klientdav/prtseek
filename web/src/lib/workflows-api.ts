import { http } from "@/lib/api";

export interface Delegation {
  parent_id?: number;
  id: number;
  agent_key: string;
  title: string;
  state: string;
  running: boolean;
  activities: DelegationActivity[];
}

export interface DelegationActivity {
  seq: number;
  worker: string;
  ts: string;
  kind: string;
  tool?: string;
  is_error: boolean;
  summary: string;
}

// DelegationNode is one conversation in a delegation tree (GET
// /conversations/{id}/delegation-tree). The list is flat with parent_id links;
// the root has parent_id 0. Parent and child are both ordinary conversations —
// this is the forest that the sidebar renders as collapsible folders.
export interface DelegationNode {
  id: number;
  parent_id: number;
  agent_key: string;
  title: string;
  state: string;
  running: boolean;
}

// ContextBreakdown is the per-category context split (GET
// /conversations/{id}/context). Every field is tokens.
export interface ContextBreakdown {
  system_prompt: number;
  tool_schemas: number;
  skills: number;
  memory: number;
  messages: number;
  // tool_results is the unbounded part — the number delegation targets.
  tool_results: number;
  assistant_text: number;
  user_text: number;
  total: number;
  free: number;
  // Every row above (including free) is measured against this, so they sum to
  // 100%. Distinct from total, which is only the used portion.
  denominator: number;
}

export interface ToolSchemaCost {
  name: string;
  tokens: number;
}

// ConvContext is the right-hand context panel payload (GET
// /conversations/{id}/context).
export interface ConvContext {
  conversation_id: number;
  prompt_tokens: number;
  input_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  output_tokens: number;
  spent_input_tokens: number;
  spent_output_tokens: number;
  window_tokens: number;
  compact_at_tokens: number;
  percent: number;
  steps: number;
  model: string;
  source: "live" | "result" | "none";
  categories: ContextBreakdown;
  static_overhead: number;
  effective_window: number;
  top_tools?: ToolSchemaCost[];
}

export const workflowsApi = {
  delegations: (id: number) => http<{ items: Delegation[] }>(`/conversations/${id}/delegations`),
  delegationTree: (id: number) =>
    http<{ root_id: number; items: DelegationNode[] }>(`/conversations/${id}/delegation-tree`),
  context: (id: number) => http<ConvContext>(`/conversations/${id}/context`),
};
