package agent

// Cross-task lessons (安全底座④): agent-facing tools. save_lesson lets the
// writeup agent persist reusable lessons when a task closes; list_lessons lets
// triage pull prior lessons for the challenge's challenge type before planning.
// Both no-op with a clear error when the host hasn't wired the DB callbacks,
// so existing deployments keep working unchanged.

import (
	"context"
	"encoding/json"

	"github.com/Autumn-27/artex/db"
	actool "github.com/Autumn-27/norma/tool"
)

// LessonSave / LessonQuery are host-wired callbacks (set in server assembly).
// Splitting them from the ToolSet keeps the agent package free of the DB.
var (
	LessonSave  func(ctx context.Context, taskID int64, l db.Lesson) (int64, error)
	LessonQuery func(ctx context.Context, tags []string, limit int) ([]db.Lesson, error)
)

func lessonsEnabled() bool { return LessonSave != nil && LessonQuery != nil }

func (t *ToolSet) saveLesson() actool.CoreTool {
	return writeTool(
		"save_lesson",
		"沉淀一条跨任务可复用经验到全局经验库（供后续任意任务的 triage 检索）。只在任务收尾/重要阶段转换时用，每次最多 3-5 条。kind: technique=有效手法(带适用条件)、failure_route=失败路线(带为什么失败、什么条件下别再试)、lesson=其他。scope 填题型/漏洞类标签(逗号分隔, 如 web,sqli 或 pwn,ret2libc)。title 一句话概括，body 写清适用条件与结论，不贴大段输出。",
		obj(map[string]any{
			"entries": map[string]any{
				"type": "array", "minItems": 1, "maxItems": 5,
				"items": obj(map[string]any{
					"title": str("一句话概括这条经验"),
					"body":  str("适用条件 + 结论/反证。例：『该 CMS 的 /api/search 在未登录时也回显查询字段名，可先枚举字段再构造 union』"),
					"kind":  map[string]any{"type": "string", "enum": []string{"technique", "failure_route", "lesson"}},
					"scope": str("题型/漏洞类标签，逗号分隔。如 web,sqli / pwn / crypto,rsa / reverse / forensics"),
				}, "title", "body"),
			},
		}),
		func(ctx context.Context, raw json.RawMessage) (actool.Result, error) {
			if !lessonsEnabled() {
				return actool.Errorf("经验库未启用"), nil
			}
			var in struct {
				Entries []struct {
					Title string `json:"title"`
					Body  string `json:"body"`
					Kind  string `json:"kind"`
					Scope string `json:"scope"`
				} `json:"entries"`
			}
			if err := json.Unmarshal(raw, &in); err != nil || len(in.Entries) == 0 {
				return actool.Errorf("无效参数：需要至少一条 entry"), nil
			}
			taskID := t.taskID
			if taskID <= 0 {
				taskID = RunInfoFrom(ctx).TaskID
			}
			var ids []int64
			for _, e := range in.Entries {
				id, err := LessonSave(ctx, taskID, db.Lesson{
					TaskID: intPtr(taskID), Title: e.Title, Body: e.Body, Kind: e.Kind, Scope: e.Scope,
				})
				if err != nil {
					return actool.Errorf("保存失败: " + err.Error()), nil
				}
				ids = append(ids, id)
			}
			return jsonResult(map[string]any{"saved": len(ids), "ids": ids})
		},
	)
}

func (t *ToolSet) listLessons() actool.CoreTool {
	return readTool(
		"list_lessons",
		"查询历史任务沉淀的经验教训（按题型/标签过滤），在开始规划前调用一次，避免重复踩坑、复用已验证手法。tags 填题型标签（如 web, sqli, pwn）；不填返回最近经验。",
		obj(map[string]any{
			"tags":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "题型/漏洞类标签过滤，如 [\"web\",\"sqli\"]"},
			"limit": map[string]any{"type": "integer", "description": "最多返回条数，默认 8"},
		}),
		func(ctx context.Context, raw json.RawMessage) (actool.Result, error) {
			if !lessonsEnabled() {
				return actool.Errorf("经验库未启用"), nil
			}
			var in struct {
				Tags  []string `json:"tags"`
				Limit int      `json:"limit"`
			}
			_ = json.Unmarshal(raw, &in)
			ls, err := LessonQuery(ctx, in.Tags, in.Limit)
			if err != nil {
				return actool.Errorf("查询失败: " + err.Error()), nil
			}
			return jsonResult(map[string]any{"lessons": ls})
		},
	)
}

// intPtr copies taskID so each lesson row references its origin task (0 → nil,
// a lesson not tied to any task).
func intPtr(id int64) *int64 {
	if id <= 0 {
		return nil
	}
	return &id
}

// tNewToolSetLessons builds the two lesson tools without a per-task ToolSet
// (chat sessions have no exploration store). Callers append them to the base
// tool list only when lessonsEnabled().
func tNewToolSetLessons() []actool.CoreTool {
	t := &ToolSet{}
	return []actool.CoreTool{t.listLessons(), t.saveLesson()}
}
