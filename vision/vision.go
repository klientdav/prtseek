// Package vision sends images (and video frames) to a multimodal LLM.
//
// norma's unified message model has no image content block, so this package
// talks to the provider APIs directly over HTTP instead of through llm.Provider.
// Two wire formats are supported, matching the two formats prtseek's LLM
// profiles already use:
//
//	openai    → POST {base}/chat/completions  with image_url data: URIs
//	anthropic → POST {base}/v1/messages       with base64 image blocks
//
// The caller supplies a Config (typically sourced from the vision profile row),
// so no credentials live in this package.
package vision

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Config is one vision model endpoint.
type Config struct {
	Format  string // "openai" | "anthropic"
	BaseURL string // e.g. https://api.openai.com/v1  (empty → provider default)
	APIKey  string
	Model   string
	Proxy   string // optional egress proxy (http/https/socks5); empty = default transport
	Timeout time.Duration
}

// Image is one image to analyze, already decoded.
type Image struct {
	MIME string // image/png, image/jpeg, …
	Data []byte
}

// SupportedMIME maps a file extension to the MIME type the provider APIs accept.
// Anything outside this set is rejected up front rather than sent and 400'd.
var SupportedMIME = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
	".bmp":  "image/bmp",
	".tif":  "image/tiff",
	".tiff": "image/tiff",
}

// MaxImageBytes bounds one image before base64 inflation (~20 MiB raw).
const MaxImageBytes = 20 << 20

// SupportedImages returns true when path's extension is a supported image type.
func Supported(path string) bool {
	_, ok := SupportedMIME[strings.ToLower(filepath.Ext(path))]
	return ok
}

// LoadImage reads and validates one image file.
func LoadImage(path string) (Image, error) {
	ext := strings.ToLower(filepath.Ext(path))
	mime, ok := SupportedMIME[ext]
	if !ok {
		return Image{}, fmt.Errorf("不支持的图片类型 %q（支持 png/jpg/jpeg/gif/webp/bmp/tiff）", ext)
	}
	st, err := os.Stat(path)
	if err != nil {
		return Image{}, err
	}
	if st.IsDir() {
		return Image{}, fmt.Errorf("%s 是目录", path)
	}
	if st.Size() > MaxImageBytes {
		return Image{}, fmt.Errorf("图片 %.1f MiB 超过上限 %d MiB", float64(st.Size())/(1<<20), MaxImageBytes>>20)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Image{}, err
	}
	if len(data) == 0 {
		return Image{}, fmt.Errorf("%s 是空文件", path)
	}
	return Image{MIME: mime, Data: data}, nil
}

// Analyze sends the images plus a question to the vision model and returns the
// model's text answer. At least one image and a non-empty question are required.
func Analyze(ctx context.Context, cfg Config, images []Image, question string) (string, error) {
	if len(images) == 0 {
		return "", errors.New("需要至少一张图片")
	}
	question = strings.TrimSpace(question)
	if question == "" {
		return "", errors.New("question 不能为空")
	}
	if strings.TrimSpace(cfg.APIKey) == "" {
		return "", errors.New("视觉模型未配置 API Key")
	}
	if strings.TrimSpace(cfg.Model) == "" {
		return "", errors.New("视觉模型未指定模型 ID")
	}
	switch strings.ToLower(cfg.Format) {
	case "anthropic":
		return analyzeAnthropic(ctx, cfg, images, question)
	case "openai", "openai-responses":
		// openai-responses shares the chat/completions shape for image inputs in
		// every gateway prtseek talks to; treat it as openai here.
		return analyzeOpenAI(ctx, cfg, images, question)
	default:
		return "", fmt.Errorf("不支持的视觉模型格式 %q", cfg.Format)
	}
}

func newClient(cfg Config) *http.Client {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if p := strings.TrimSpace(cfg.Proxy); p != "" {
		if u, err := parseProxy(p); err == nil {
			tr.Proxy = http.ProxyURL(u)
		}
	}
	return &http.Client{Transport: tr, Timeout: timeout}
}

func doJSON(ctx context.Context, cfg Config, url string, headers map[string]string, body any) ([]byte, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := newClient(cfg).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("视觉模型返回 HTTP %d: %s", resp.StatusCode, truncate(string(data), 600))
	}
	return data, nil
}

// baseURL normalizes a profile base URL: strip a trailing slash, and append the
// provider's standard path when the user configured only the root.
func (c Config) baseURL(defaultHost string) string {
	u := strings.TrimSuffix(strings.TrimSpace(c.BaseURL), "/")
	if u == "" {
		u = defaultHost
	}
	return u
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func b64(img Image) string { return base64.StdEncoding.EncodeToString(img.Data) }
