package vision

// Video frame extraction. Video understanding is done by sampling frames with
// ffmpeg and sending them as a batch of images — the same approach every vision
// model supports, and it keeps this package free of video-specific APIs.
//
// ffmpeg is optional: when absent, the caller gets a clear actionable error and
// can fall back to the agent extracting frames itself via Bash.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// VideoExtensions are the container formats we treat as video.
var VideoExtensions = map[string]bool{
	".mp4": true, ".mkv": true, ".avi": true, ".mov": true, ".webm": true,
	".flv": true, ".wmv": true, ".m4v": true, ".ts": true, ".mpg": true, ".mpeg": true,
	".gif": true, // animated gif is sampled as frames too
}

// SupportedVideo reports whether path looks like a video container.
func SupportedVideo(path string) bool {
	return VideoExtensions[strings.ToLower(filepath.Ext(path))]
}

// FFmpegPathEnv lets the host point at a specific ffmpeg binary (mirrors the
// python-interpreter pattern: detect, then allow override).
const FFmpegPathEnv = "prtseek_FFMPEG_PATH"

// FindFFmpeg resolves the ffmpeg binary: env override → PATH.
func FindFFmpeg() string {
	if p := strings.TrimSpace(os.Getenv(FFmpegPathEnv)); p != "" {
		return p
	}
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		return p
	}
	return ""
}

// ProbeResult is the subset of ffprobe metadata we surface to the model.
type ProbeResult struct {
	DurationSec float64 `json:"duration_sec"`
	Width       int     `json:"width"`
	Height      int     `json:"height"`
	FPS         float64 `json:"fps"`
	Codec       string  `json:"codec"`
}

// ExtractFrames samples n frames evenly across the video into dir, returning
// their paths in chronological order. dir must already exist.
//
// Frames are scaled to fit maxEdge (default 1280) so ten frames stay well
// inside a vision model's image budget while keeping text legible — CTF video
// challenges usually hide text/labels, which survive downscaling.
func ExtractFrames(ctx context.Context, videoPath, dir string, n, maxEdge int) ([]string, error) {
	ff := FindFFmpeg()
	if ff == "" {
		return nil, fmt.Errorf("未找到 ffmpeg：请安装 ffmpeg 并加入 PATH，或设置环境变量 %s 指向 ffmpeg 可执行文件", FFmpegPathEnv)
	}
	if n <= 0 {
		n = 10
	}
	if n > 40 {
		n = 40
	}
	if maxEdge <= 0 {
		maxEdge = 1280
	}
	if st, err := os.Stat(videoPath); err != nil {
		return nil, err
	} else if st.IsDir() {
		return nil, fmt.Errorf("%s 是目录", videoPath)
	}

	// Even sampling: fps=1/<interval> with interval = duration/n. Use select on
	// frame timestamps instead of frame counts so VFR videos behave.
	probe, _ := Probe(ctx, videoPath)
	var args []string
	args = append(args, "-hide_banner", "-loglevel", "error", "-y", "-i", videoPath)
	if probe.DurationSec > 0 {
		interval := probe.DurationSec / float64(n)
		if interval < 0.05 {
			interval = 0.05
		}
		args = append(args, "-vf", fmt.Sprintf("fps=1/%g,scale='min(%d,iw)':-2", interval, maxEdge))
	} else {
		// Unknown duration: fall back to one frame per second, capped at n.
		args = append(args, "-vf", fmt.Sprintf("fps=1,scale='min(%d,iw)':-2", maxEdge), "-frames:v", strconv.Itoa(n))
	}
	outPattern := filepath.Join(dir, "frame_%03d.jpg")
	args = append(args, "-q:v", "3", outPattern)

	runCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(runCtx, ff, args...)
	cmd.WaitDelay = 2 * time.Second
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("ffmpeg 抽帧失败: %v: %s", err, truncate(string(out), 500))
	}

	matches, err := filepath.Glob(filepath.Join(dir, "frame_*.jpg"))
	if err != nil {
		return nil, err
	}
	sort.Strings(matches)
	if len(matches) == 0 {
		return nil, fmt.Errorf("ffmpeg 未产出任何帧（视频可能损坏或无视频轨）")
	}
	if len(matches) > n {
		matches = matches[:n]
	}
	return matches, nil
}

// Probe reads duration/size/fps/codec via ffprobe. Missing ffprobe → zero
// struct with nil error (callers treat it as "unknown, still usable").
func Probe(ctx context.Context, videoPath string) (ProbeResult, error) {
	fp := ""
	if p := strings.TrimSpace(os.Getenv(FFmpegPathEnv)); p != "" {
		// if env points at ffmpeg, look for ffprobe beside it
		if strings.EqualFold(filepath.Base(p), "ffprobe.exe") || strings.EqualFold(filepath.Base(p), "ffprobe") {
			fp = p
		} else {
			cand := filepath.Join(filepath.Dir(p), "ffprobe")
			if _, err := os.Stat(cand); err == nil {
				fp = cand
			}
		}
	}
	if fp == "" {
		if p, err := exec.LookPath("ffprobe"); err == nil {
			fp = p
		}
	}
	if fp == "" {
		return ProbeResult{}, nil
	}
	runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, fp, "-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "stream=width,height,r_frame_rate,codec_name:format=duration",
		"-of", "default=noprint_wrappers=1", videoPath)
	out, err := cmd.Output()
	if err != nil {
		return ProbeResult{}, nil // metadata is best-effort
	}
	var res ProbeResult
	for _, line := range strings.Split(string(out), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch k {
		case "width":
			res.Width, _ = strconv.Atoi(v)
		case "height":
			res.Height, _ = strconv.Atoi(v)
		case "codec_name":
			res.Codec = v
		case "duration":
			res.DurationSec, _ = strconv.ParseFloat(v, 64)
		case "r_frame_rate":
			if a, b, ok := strings.Cut(v, "/"); ok {
				num, _ := strconv.ParseFloat(a, 64)
				den, _ := strconv.ParseFloat(b, 64)
				if den > 0 {
					res.FPS = num / den
				}
			}
		}
	}
	return res, nil
}
