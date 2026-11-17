package agent

// analyze_media: hand an image (or sampled video frames) to a configured vision
// model and return its textual reading. Built for CTF challenges whose material
// is visual — QR codes on a kiosk screen, stego images, video frames carrying
// text, screenshots of a console. The main solver model may be text-only, so
// this is a separate outbound call to whatever vision profile the operator
// configured.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Autumn-27/artex/vision"
	actool "github.com/Autumn-27/norma/tool"
)

// VisionResolver resolves the vision model config for one call. The host wires
// it from the vision profile setting; nil = feature off (tool errors clearly).
var VisionResolver func(ctx context.Context) (vision.Config, bool)

func visionEnabled() bool { return VisionResolver != nil }

// VisionAvailable reports whether analyze_media resolves to a usable config.
// It deliberately does NOT call the resolver: this runs on the hot pre-tool path
// and must not read the database or block behind a profile lookup on every call.
func VisionAvailable() bool { return visionEnabled() }

type mediaQuery struct {
	Path     string `json:"path"`
	Question string `json:"question"`
	Frames   int    `json:"frames"`
}

// analyzeMedia handles both single images and videos (sampled to frames).
func (t *ToolSet) analyzeMedia() actool.CoreTool {
	return readTool(
		"analyze_media",
		"把图片或视频交给视觉模型读内容并返回文字描述。图片支持 png/jpg/jpeg/gif/webp/bmp/tiff；视频(mp4/mkv/mov/webm/flv/ts…)自动按 frames 抽帧后一起分析。适用于：二维码/截图/隐写图/视频里出现的文字(flag、密码、提示)、UI 界面识别、验证码以外的视觉信息。**question 要写清你想知道什么**（如『读出图中所有文字』『这个二维码编码了什么』『画面里有没有数字或字母』）。视频题先用 frames=8~12 看整体，锁定时间点后再用大 frames 细看。",
		obj(map[string]any{
			"path":     str("图片或视频的绝对路径（附件的绝对路径，或你下载/解压出来的文件）"),
			"question": str("要视觉模型回答的问题；越具体越好，例如『逐行读出图中的所有文字』"),
			"frames":   map[string]any{"type": "integer", "description": "视频抽帧数（默认 10，范围 1-40）；图片忽略此项"},
		}, "path", "question"),
		func(ctx context.Context, raw json.RawMessage) (actool.Result, error) {
			if !visionEnabled() {
				return actool.Errorf("未配置视觉模型：请在 系统 → 设置 中选择一个支持图片输入的 LLM 配置作为视觉模型"), nil
			}
			var q mediaQuery
			if err := json.Unmarshal(raw, &q); err != nil {
				return actool.Errorf("无效参数: "+err.Error()), nil
			}
			question := strings.TrimSpace(q.Question)
			if question == "" || len([]rune(question)) > 8000 {
				return actool.Errorf("question 必填且不超过8000字"), nil
			}
			path := strings.TrimSpace(q.Path)
			if path == "" {
				return actool.Errorf("path 不能为空"), nil
			}
			if st, err := os.Stat(path); err != nil {
				return actool.Errorf("文件不存在或不可读: " + err.Error()), nil
			} else if st.IsDir() {
				return actool.Errorf(path + " 是目录，请传具体文件"), nil
			}
			cfg, ok := VisionResolver(ctx)
			if !ok {
				return actool.Errorf("视觉模型配置无效（未选择或缺少 API Key）"), nil
			}

			var images []vision.Image
			var note string
			switch {
			case vision.Supported(path):
				img, err := vision.LoadImage(path)
				if err != nil {
					return actool.Errorf(err.Error()), nil
				}
				images = append(images, img)
			case vision.SupportedVideo(path):
				frames := q.Frames
				if frames <= 0 {
					frames = 10
				}
				tmp, err := os.MkdirTemp("", "prtseek-frames-*")
				if err != nil {
					return actool.Errorf("创建临时目录失败: " + err.Error()), nil
				}
				defer os.RemoveAll(tmp)
				paths, err := vision.ExtractFrames(ctx, path, tmp, frames, 1280)
				if err != nil {
					return actool.Errorf(err.Error()), nil
				}
				for _, p := range paths {
					if img, err := vision.LoadImage(p); err == nil {
						images = append(images, img)
					}
				}
				if len(images) == 0 {
					return actool.Errorf("抽帧后没有可用图片"), nil
				}
				if pr, _ := vision.Probe(ctx, path); pr.DurationSec > 0 {
					note = fmt.Sprintf("（视频 %.1fs，%dx%d，抽 %d 帧）", pr.DurationSec, pr.Width, pr.Height, len(images))
				} else {
					note = fmt.Sprintf("（视频，抽 %d 帧）", len(images))
				}
			default:
				return actool.Errorf("不支持的媒体类型: " + strings.ToLower(filepath.Ext(path)) +
					"（图片 png/jpg/jpeg/gif/webp/bmp/tiff；视频 mp4/mkv/mov/webm/flv/ts）"), nil
			}

			if note != "" {
				question = note + " " + question
			}
			out, err := vision.Analyze(ctx, cfg, images, question)
			if err != nil {
				// Structured marker only after Analyze: validation errors above must
				// never grant an OCR fallback credit.
				b, _ := json.Marshal(map[string]any{"vision_attempted": true, "error": "视觉模型调用失败: " + boundedMediaText(strings.ReplaceAll(err.Error(), cfg.APIKey, "[redacted]"), 500)})
				return actool.Errorf(string(b)), nil
			}
			return jsonResult(map[string]any{
				"vision_attempted": true,
				"path":     path,
				"images":   len(images),
				"question": q.Question,
				"answer":   boundedMediaText(out, 20000),
			})
		},
	)
}

func boundedMediaText(text string, max int) string {
	runes := []rune(text)
	if len(runes) > max {
		return string(runes[:max]) + "…（已截断）"
	}
	return text
}

// tNewAnalyzeMedia builds the tool without a per-task ToolSet (chat sessions).
func tNewAnalyzeMedia() actool.CoreTool {
	t := &ToolSet{}
	return t.analyzeMedia()
}
