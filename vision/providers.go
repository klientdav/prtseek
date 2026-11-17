package vision

// Provider-specific wire formats. Kept in separate files so the two APIs'
// quirks (image_url data URIs vs base64 source blocks; max_tokens naming) stay
// auditable side by side.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// --- OpenAI chat/completions ---

type oaImageURL struct {
	URL string `json:"url"`
}

type oaContentPart struct {
	Type     string      `json:"type"`
	Text     string      `json:"text,omitempty"`
	ImageURL *oaImageURL `json:"image_url,omitempty"`
}

type oaMessage struct {
	Role    string          `json:"role"`
	Content []oaContentPart `json:"content"`
}

type oaRequest struct {
	Model     string      `json:"model"`
	Messages  []oaMessage `json:"messages"`
	MaxTokens int         `json:"max_tokens,omitempty"`
}

type oaResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func analyzeOpenAI(ctx context.Context, cfg Config, images []Image, question string) (string, error) {
	parts := make([]oaContentPart, 0, len(images)+1)
	parts = append(parts, oaContentPart{Type: "text", Text: question})
	for _, img := range images {
		parts = append(parts, oaContentPart{
			Type:     "image_url",
			ImageURL: &oaImageURL{URL: "data:" + img.MIME + ";base64," + b64(img)},
		})
	}
	body := oaRequest{
		Model:    cfg.Model,
		Messages: []oaMessage{{Role: "user", Content: parts}},
		// Vision answers are short descriptions; cap output so a runaway model
		// can't burn the budget. Providers accept max_tokens on chat/completions.
		MaxTokens: 2048,
	}
	url := cfg.baseURL("https://api.openai.com/v1") + "/chat/completions"
	data, err := doJSON(ctx, cfg, url, map[string]string{
		"Authorization": "Bearer " + cfg.APIKey,
	}, body)
	if err != nil {
		return "", err
	}
	var resp oaResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", fmt.Errorf("解析视觉模型响应失败: %w", err)
	}
	if resp.Error != nil && resp.Error.Message != "" {
		return "", errors.New(resp.Error.Message)
	}
	if len(resp.Choices) == 0 {
		return "", errors.New("视觉模型未返回任何内容")
	}
	out := strings.TrimSpace(resp.Choices[0].Message.Content)
	if out == "" {
		return "", errors.New("视觉模型返回空内容")
	}
	return out, nil
}

// --- Anthropic messages ---

type anImageSource struct {
	Type      string `json:"type"`       // "base64"
	MediaType string `json:"media_type"` // image/png …
	Data      string `json:"data"`
}

type anBlock struct {
	Type   string         `json:"type"`             // "text" | "image"
	Text   string         `json:"text,omitempty"`
	Source *anImageSource `json:"source,omitempty"`
}

type anMessage struct {
	Role    string    `json:"role"`
	Content []anBlock `json:"content"`
}

type anRequest struct {
	Model     string      `json:"model"`
	MaxTokens int         `json:"max_tokens"`
	Messages  []anMessage `json:"messages"`
}

type anResponse struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func analyzeAnthropic(ctx context.Context, cfg Config, images []Image, question string) (string, error) {
	blocks := make([]anBlock, 0, len(images)+1)
	// Anthropic recommends images before text for best results.
	for _, img := range images {
		blocks = append(blocks, anBlock{
			Type:   "image",
			Source: &anImageSource{Type: "base64", MediaType: img.MIME, Data: b64(img)},
		})
	}
	blocks = append(blocks, anBlock{Type: "text", Text: question})
	body := anRequest{
		Model:     cfg.Model,
		MaxTokens: 2048,
		Messages:  []anMessage{{Role: "user", Content: blocks}},
	}
	url := cfg.baseURL("https://api.anthropic.com") + "/v1/messages"
	data, err := doJSON(ctx, cfg, url, map[string]string{
		"x-api-key":         cfg.APIKey,
		"anthropic-version": "2023-06-01",
	}, body)
	if err != nil {
		return "", err
	}
	var resp anResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", fmt.Errorf("解析视觉模型响应失败: %w", err)
	}
	if resp.Error != nil && resp.Error.Message != "" {
		return "", errors.New(resp.Error.Message)
	}
	var sb strings.Builder
	for _, b := range resp.Content {
		if b.Type == "text" && b.Text != "" {
			if sb.Len() > 0 {
				sb.WriteString("\n")
			}
			sb.WriteString(b.Text)
		}
	}
	out := strings.TrimSpace(sb.String())
	if out == "" {
		return "", errors.New("视觉模型返回空内容")
	}
	return out, nil
}

// parseProxy accepts http/https/socks5 proxies. socks5 is not supported by
// http.Transport directly — callers that need it should configure the global
// egress proxy instead; here we accept http(s) and reject others with a clear
// error surfaced at request time.
func parseProxy(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	switch u.Scheme {
	case "http", "https":
		return u, nil
	default:
		return nil, fmt.Errorf("视觉模型代理仅支持 http/https，当前为 %q", u.Scheme)
	}
}
