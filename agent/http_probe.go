package agent

// http_probe: one call that answers "what is this web service", which otherwise
// costs the model a dozen hand-written curl commands.
//
// The failure it removes: a Web challenge starts with GET / — then robots.txt,
// then /.git/config, then a HEAD to see the server, then a redirect check, then
// a favicon hash… each one a Bash round trip whose raw output lands in the
// context. This sweeps the standard first-pass probes concurrently, and returns
// a compact table: status, size, content type and any interesting headers, plus
// the bodies of the few paths that are worth reading.
//
// Scope discipline: it only requests paths derived from the given base URL, uses
// GET/HEAD, never submits forms, and caps concurrency — it is a reconnaissance
// sweep, not a fuzzer.

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	actool "github.com/Autumn-27/norma/tool"
)

const (
	probeTimeout     = 45 * time.Second
	probePerReq      = 8 * time.Second
	probeConcurrency = 6
	probeBodyLimit   = 4000
	probeMaxPaths    = 40
)

// probePaths are the first-pass probes worth firing at any web target, with a
// note on what a hit means.
var probePaths = []struct{ path, why string }{
	{"/", "首页"},
	{"/robots.txt", "可能暴露隐藏路径"},
	{"/sitemap.xml", "页面清单"},
	{"/favicon.ico", "图标哈希可指纹识别（用 sha256 比对）"},
	{"/.git/config", "源码泄露（git 目录暴露）"},
	{"/.git/HEAD", "源码泄露"},
	{"/.env", "环境变量泄露（密钥）"},
	{"/.svn/entries", "老版本源码泄露"},
	{"/backup.zip", "备份文件"},
	{"/www.zip", "备份文件"},
	{"/admin/", "管理后台"},
	{"/login", "登录入口"},
	{"/api/", "接口根"},
	{"/swagger-ui.html", "OpenAPI 文档"},
	{"/v2/api-docs", "Spring 接口清单"},
	{"/actuator", "Spring Boot 端点"},
	{"/actuator/env", "Spring 环境变量"},
	{"/phpinfo.php", "PHP 信息泄露"},
	{"/server-status", "Apache 状态"},
	{"/console", "调试控制台"},
	{"/debug", "调试入口"},
	{"/flag", "直接找 flag（有时就这么简单）"},
	{"/flag.txt", "直接找 flag"},
	{"/crossdomain.xml", "Flash 跨域策略"},
	{"/health", "健康检查端点"},
	{"/status", "状态页"},
}

const httpProbeDesc = `对一个 Web 目标做首轮侦察：并发请求标准路径 + 读取指纹信息，返回紧凑表格。

一次返回：目标响应头（Server/X-Powered-By/框架特征）、重定向链、favicon 哈希（可用于指纹识别）、
以及 26 个常见路径的状态码/大小/类型。只对感兴趣的路径取正文（限量），不会把整页灌进上下文。

用途：Web 题开局、拿到新域名/新端口时先扫一遍，比逐个手写 curl 省十几轮。
不适用：需要认证的深层接口、需要 POST 的提交——那些用 WebFetch 或 Bash 的 curl。`

func httpProbe() actool.CoreTool {
	return readTool("http_probe", httpProbeDesc,
		obj(map[string]any{
			"url":       str("目标 URL（http:// 或 https:// 开头）"),
			"paths":     str("可选：自定义路径列表，逗号分隔。留空用内置 26 个常见路径。"),
			"with_body": map[string]any{"type": "boolean", "description": "true = 对 200 的页面取正文（限 4000 字符）"},
		}, "url"),
		func(ctx context.Context, raw json.RawMessage) (actool.Result, error) {
			var in struct {
				URL      string `json:"url"`
				Paths    string `json:"paths"`
				WithBody bool   `json:"with_body"`
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				return actool.Errorf("无效参数: " + err.Error()), nil
			}
			base := strings.TrimSpace(in.URL)
			if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
				return actool.Errorf("url 必须以 http:// 或 https:// 开头"), nil
			}
			u, err := url.Parse(base)
			if err != nil {
				return actool.Errorf("URL 解析失败: " + err.Error()), nil
			}
			root := u.Scheme + "://" + u.Host

			paths := probePaths
			if strings.TrimSpace(in.Paths) != "" {
				var custom []struct{ path, why string }
				for _, p := range strings.Split(in.Paths, ",") {
					p = strings.TrimSpace(p)
					if p == "" {
						continue
					}
					if !strings.HasPrefix(p, "/") {
						p = "/" + p
					}
					custom = append(custom, struct{ path, why string }{p, "自定义"})
				}
				if len(custom) > probeMaxPaths {
					custom = custom[:probeMaxPaths]
				}
				paths = custom
			}

			client := probeClient()
			runCtx, cancel := context.WithTimeout(ctx, probeTimeout)
			defer cancel()

			// Root first: its headers characterise the target.
			rootRes := doProbe(runCtx, client, root+"/", false)

			results := make([]probeResult, len(paths))
			var wg sync.WaitGroup
			sem := make(chan struct{}, probeConcurrency)
			for i, p := range paths {
				i, p := i, p
				wg.Add(1)
				go func() {
					defer wg.Done()
					select {
					case sem <- struct{}{}:
						defer func() { <-sem }()
					case <-runCtx.Done():
						return
					}
					wantBody := in.WithBody && looksInteresting(p.path)
					results[i] = doProbe(runCtx, client, root+p.path, wantBody)
					results[i].Why = p.why
				}()
			}
			wg.Wait()

			hits := make([]map[string]any, 0, len(results))
			for _, r := range results {
				if r.Err != "" && r.Status == 0 {
					continue // connection-level failures are noise per-path
				}
				item := map[string]any{
					"path":   r.Path,
					"status": r.Status,
					"size":   r.Size,
					"why":    r.Why,
				}
				if r.Type != "" {
					item["type"] = r.Type
				}
				if r.Location != "" {
					item["location"] = r.Location
				}
				if r.Body != "" {
					item["body"] = r.Body
				}
				hits = append(hits, item)
			}

			out := map[string]any{
				"target": root,
				"root":   rootRes.summary(),
				"probes": hits,
				"note":   "status=200 且 size>0 的路径值得看；403 可能是存在但受限；404 多为不存在。",
			}
			// The favicon hash comes from whichever probe hit /favicon.ico, not
			// from the root request — that was the bug: the root path is "/".
			for _, r := range results {
				if r.FaviconHash != "" {
					out["favicon_sha256"] = r.FaviconHash
					break
				}
			}
			return jsonResult(out)
		})
}

type probeResult struct {
	Path        string
	Status      int
	Size        int64
	Type        string
	Location    string
	Body        string
	Server      string
	PoweredBy   string
	FaviconHash string
	Err         string
	Why         string
}

func (p probeResult) summary() map[string]any {
	m := map[string]any{"status": p.Status, "size": p.Size, "type": p.Type}
	if p.Server != "" {
		m["server"] = p.Server
	}
	if p.PoweredBy != "" {
		m["powered_by"] = p.PoweredBy
	}
	if p.Location != "" {
		m["location"] = p.Location
	}
	if p.Err != "" {
		m["error"] = p.Err
	}
	return m
}

// looksInteresting decides which paths deserve a body read.
func looksInteresting(path string) bool {
	for _, p := range []string{"/", "/robots.txt", "/.git/config", "/.env", "/flag", "/flag.txt", "/login", "/api/"} {
		if path == p {
			return true
		}
	}
	return false
}

func probeClient() *http.Client {
	return &http.Client{
		Timeout: probePerReq,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return http.ErrUseLastResponse
			}
			return nil
		},
		Transport: &http.Transport{
			Proxy:               nil,                                   // never inherit env proxies
			TLSClientConfig:     &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // recon target may be self-signed
			TLSHandshakeTimeout: 6 * time.Second,
			MaxIdleConns:        probeConcurrency,
		},
	}
}

func doProbe(ctx context.Context, client *http.Client, target string, wantBody bool) probeResult {
	res := probeResult{Path: strings.TrimPrefix(target, "http://"), Err: ""}
	if u, err := url.Parse(target); err == nil {
		res.Path = u.Path
		if res.Path == "" {
			res.Path = "/"
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		res.Err = err.Error()
		return res
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; prtseek-probe)")
	resp, err := client.Do(req)
	if err != nil {
		res.Err = shortErr(err)
		return res
	}
	defer resp.Body.Close()
	res.Status = resp.StatusCode
	res.Type = resp.Header.Get("Content-Type")
	res.Server = resp.Header.Get("Server")
	res.PoweredBy = resp.Header.Get("X-Powered-By")
	res.Location = resp.Header.Get("Location")
	body, _ := io.ReadAll(io.LimitReader(resp.Body, probeBodyLimit))
	res.Size = int64(len(body))
	if wantBody {
		res.Body = clipChars(string(body), probeBodyLimit)
	}
	// favicon hash is a well-known fingerprint (Shodan-style mmh3 substitute:
	// sha256 of the body, stable across servers).
	if strings.HasSuffix(strings.ToLower(res.Path), "favicon.ico") && len(body) > 0 {
		sum := sha256.Sum256(body)
		res.FaviconHash = hex.EncodeToString(sum[:8])
	}
	return res
}

func shortErr(err error) string {
	s := err.Error()
	if i := strings.IndexByte(s, ':'); i > 0 && i < 40 {
		return strings.TrimSpace(s[:i])
	}
	if len(s) > 80 {
		return s[:80]
	}
	return s
}

func tNewHTTPProbe() actool.CoreTool { return httpProbe() }
