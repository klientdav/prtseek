package server

// Special-model health: explicit, operator-triggered connectivity checks.
//
// THE FAILURE. A campaign ran for hours without a single successful vision or
// judgement call. The settings pointed at a profile and the runs completed. The
// profile returned a routing error on every call; the vision gate then had no
// successful read to unlock OCR and the advisor silently fell back. This endpoint
// makes one real call so the operator can see that before a long run.
//
// BILLING CONTRACT. Loading the settings page must never spend money. Probes are
// POST-only, scoped to the model the operator explicitly checks, and never touch
// the advisor's runtime budget (a successful probe is not a consult).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/advisor"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/vision"
)

// probeCacheTTL keeps repeated explicit checks from hammering a paid endpoint.
const probeCacheTTL = 60 * time.Second
const probeTimeout = 45 * time.Second
const probeErrorChars = 400

type probeResult struct {
	OK         bool   `json:"ok"`
	ProfileID  int64  `json:"profile_id"`
	Model      string `json:"model,omitempty"`
	LatencyMS  int64  `json:"latency_ms,omitempty"`
	Error      string `json:"error,omitempty"`
	CheckedAt  string `json:"checked_at"`
	FromCache  bool   `json:"from_cache,omitempty"`
	NotSetHint string `json:"not_set_hint,omitempty"`
}

type probeCacheEntry struct {
	at  time.Time
	res probeResult
}

// POST /api/settings/model-health
// Body: {"targets":["vision"|"advisor"]} — at least one, at most both.
func (s *Server) modelHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "使用 POST 触发显式连通性检查")
		return
	}
	var req struct {
		Targets []string `json:"targets"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if len(req.Targets) == 0 || len(req.Targets) > 2 {
		writeErr(w, 400, "targets 必须包含 vision 或 advisor")
		return
	}
	seen := map[string]bool{}
	for _, t := range req.Targets {
		if t != "vision" && t != "advisor" || seen[t] {
			writeErr(w, 400, "targets 只能是 vision 或 advisor，且不能重复")
			return
		}
		seen[t] = true
	}
	ctx, cancel := context.WithTimeout(r.Context(), probeTimeout+5*time.Second)
	defer cancel()
	out := make(map[string]any, len(req.Targets))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, kind := range req.Targets {
		kind := kind
		wg.Add(1)
		go func() {
			defer wg.Done()
			res := s.probeSpecial(ctx, kind, false)
			mu.Lock()
			out[kind] = res
			mu.Unlock()
		}()
	}
	wg.Wait()
	if r.Context().Err() != nil {
		return // client gone; no billing beyond the aborted call
	}
	writeJSON(w, 200, out)
}

// probeSpecial runs or reuses one probe. Cache identity includes a fingerprint
// of the profile's endpoint fields, so editing the same profile cannot serve the
// previous configuration's verdict.
func (s *Server) probeSpecial(ctx context.Context, kind string, force bool) probeResult {
	id := s.specialProfileID(kind)
	p, _ := s.profileForProbe(id)
	key := fmt.Sprintf("%s:%d:%s", kind, id, profileFingerprint(p))
	s.probeMu.Lock()
	if s.probeCache == nil {
		s.probeCache = map[string]probeCacheEntry{}
	}
	if !force {
		if e, ok := s.probeCache[key]; ok && time.Since(e.at) < probeCacheTTL {
			res := e.res
			res.FromCache = true
			s.probeMu.Unlock()
			return res
		}
	}
	s.probeMu.Unlock()

	var res probeResult
	switch kind {
	case "vision":
		res = s.probeVision(ctx, p)
	case "advisor":
		res = s.probeAdvisor(ctx, p)
	default:
		res = probeResult{Error: "未知模型类型"}
	}
	res.CheckedAt = time.Now().Format(time.RFC3339)
	if ctx.Err() == nil {
		s.probeMu.Lock()
		s.probeCache[key] = probeCacheEntry{at: time.Now(), res: res}
		s.probeMu.Unlock()
	}
	return res
}

// profileForProbe loads the selected profile. A missing row returns nil so the
// probe reports it explicitly rather than panicking.
func (s *Server) profileForProbe(id int64) (*db.LLMProfile, error) {
	if id <= 0 || s.m == nil || s.m.pg == nil {
		return nil, nil
	}
	return s.m.pg.ProfileByID(id)
}

// profileFingerprint covers every field the probes send to the endpoint. The API
// key is included so a key rotation also invalidates a cached failure.
func profileFingerprint(p *db.LLMProfile) string {
	if p == nil {
		return "-"
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s|%s|%s|%t|%d|%s",
		p.Format, p.BaseURL, p.Model, p.Proxy, p.APIKey, p.Streaming, p.MaxTokens, p.SessionHeaderKey)
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// specialProfileID reports the profile a given special-model kind is bound to.
func (s *Server) specialProfileID(kind string) int64 {
	if kind == "vision" {
		return s.visionProfileID()
	}
	return s.advisorProfileID()
}

func (s *Server) probeVision(ctx context.Context, p *db.LLMProfile) probeResult {
	id := s.visionProfileID()
	if id <= 0 {
		return probeResult{NotSetHint: "未配置视觉模型：analyze_media 不可用，OCR 会被模态守门拦下"}
	}
	if p == nil {
		return probeResult{ProfileID: id, Error: "所选模型配置已不存在"}
	}
	if strings.TrimSpace(p.APIKey) == "" {
		return probeResult{ProfileID: id, Model: p.Model, Error: "所选模型配置缺少 API Key"}
	}
	cfg := vision.Config{
		Format:  p.Format,
		BaseURL: p.BaseURL,
		APIKey:  p.APIKey,
		Model:   p.Model,
		Proxy:   p.Proxy,
		Timeout: 40 * time.Second,
	}
	start := time.Now()
	// A 1x1 PNG is enough to prove the multimodal path works end to end.
	_, err := vision.Analyze(ctx, cfg, []vision.Image{{MIME: "image/png", Data: onePixelPNG}}, "这张图是什么颜色？一个词回答。")
	lat := time.Since(start)
	if err != nil {
		return probeResult{ProfileID: id, Model: p.Model, LatencyMS: lat.Milliseconds(), Error: redactProbeError(err, p.APIKey)}
	}
	return probeResult{OK: true, ProfileID: id, Model: p.Model, LatencyMS: lat.Milliseconds()}
}

func (s *Server) probeAdvisor(ctx context.Context, p *db.LLMProfile) probeResult {
	id := s.advisorProfileID()
	if id <= 0 {
		return probeResult{NotSetHint: "未配置判断模型：卡住时只有通用换路径建议，没有针对性策略"}
	}
	if p == nil {
		return probeResult{ProfileID: id, Error: "所选模型配置已不存在"}
	}
	// Health probes must not consume or bypass the runtime consult budget.
	if advisorProbe == nil {
		return probeResult{ProfileID: id, Model: p.Model, Error: "判断模型未接线"}
	}
	cfg, ok := advisorProbe(id)
	if !ok || cfg.Provider == nil {
		return probeResult{ProfileID: id, Model: p.Model, Error: "判断模型不可用（缺少 API Key 或配置已失效）"}
	}
	// A one-word answer is enough: it proves routing, auth and model existence.
	adv := advisor.ConsultConfigured(ctx, cfg, advisor.Brief{
		Role:      "probe",
		Objective: "这是一次连通性检查，只回复 OK 两个字。",
		StuckOn:   "配置检查",
	})
	if adv.Fallback {
		return probeResult{ProfileID: id, Model: cfg.Model, LatencyMS: adv.Elapsed.Milliseconds(), Error: redactProbeError(fmt.Errorf("%s", adv.Error), p.APIKey)}
	}
	return probeResult{OK: true, ProfileID: id, Model: cfg.Model, LatencyMS: adv.Elapsed.Milliseconds()}
}

// redactProbeError keeps a probe error to one readable line and strips this
// installation's own API key, which upstream errors sometimes echo.
func redactProbeError(err error, apiKey string) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if key := strings.TrimSpace(apiKey); key != "" {
		msg = strings.ReplaceAll(msg, key, "[redacted]")
	}
	msg = strings.Join(strings.Fields(msg), " ")
	if len([]rune(msg)) > probeErrorChars {
		msg = string([]rune(msg)[:probeErrorChars]) + "…"
	}
	return msg
}

// onePixelPNG is a 1x1 transparent PNG, used to exercise a multimodal endpoint
// without shipping a binary asset.
var onePixelPNG = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d,
	0x49, 0x48, 0x44, 0x52, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4, 0x89, 0x00, 0x00, 0x00,
	0x0a, 0x49, 0x44, 0x41, 0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00, 0x00, 0x00, 0x00, 0x49,
	0x45, 0x4e, 0x44, 0xae, 0x42, 0x60, 0x82,
}
