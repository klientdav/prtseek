package agent

// WebFetch replacement (host-owned).
//
// Why we ship our own instead of using norma's: the SDK version fails in ways
// that are invisible and unrecoverable from the agent's side.
//
//	1. Hard-coded `user-agent: norma/0.4`. A large share of the sites a CTF or a
//	   pentest touches sit behind a WAF/CDN that 403s or challenges that string,
//	   and the model receives a "page" that is really a block page.
//	2. No charset handling. `?charset=gbk` pages (still common on Chinese sites)
//	   arrive as mojibake, so the model reads garbage and concludes the page is
//	   empty. This is the single most common "WebFetch 出错了" report.
//	3. The no-proxy fallback client is `&http.Client{}` → `http.DefaultTransport`
//	   → honors HTTP_PROXY/HTTPS_PROXY from the environment. On a machine with a
//	   system proxy that means the "direct retry" goes through the same broken
//	   proxy again, or through an unrelated one.
//	4. A timeout is an error, not a retry trigger: `proxyLikelyErr` explicitly
//	   returns false for "timeout"/"context deadline".
//	5. Non-HTML bodies are returned as raw bytes cast to string.
//
// This version fixes all five, adds a readable error taxonomy, and returns the
// page's title so the model can tell a real document from a block page.
//
// Wire-up: agentcore stops injecting the SDK tool (EnableWebFetch=false) and
// every agent appends NewWebFetchTool() instead. Name stays "WebFetch" so all
// existing prompts, intercept rules and the tools table keep working.

import (
	"compress/flate"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	actool "github.com/Autumn-27/norma/tool"
	"golang.org/x/net/html"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/transform"
)

const (
	webFetchMaxBytes  = 4 << 20  // read cap (decompressed)
	webFetchMaxOutput = 40000    // chars returned to the model
	webFetchTimeout   = 45       // seconds, per attempt
	webFetchAttempts  = 2        // one retry on transient failure
	browserUserAgent  = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

// WebFetchProxy/CACert are set by the host so the tool follows the recording
// proxy (and trusts its CA) the same way the other agents do.
type webFetchConfig struct {
	proxy    string
	caCert   string
	direct   bool // explicit: bypass env proxies on the direct path
}

var webFetchCfg webFetchConfig

// SetWebFetchConfig wires the recording proxy + CA into the fetch tool.
func SetWebFetchConfig(proxy, caCert string) { webFetchCfg = webFetchConfig{proxy: proxy, caCert: caCert, direct: true} }

// NewWebFetchTool builds the host-owned WebFetch.
func NewWebFetchTool() actool.CoreTool {
	return readTool("WebFetch",
		"抓取一个 http(s) 页面并返回其正文（HTML 会转成 Markdown，纯文本/JSON 原样返回），自动处理 GBK/GB2312 等中文编码。"+
			"用于读文档、题面、接口返回、后台页面。**不要**用它抓 .js/.css/.png 等静态资源——去抓引用它的那个页面。"+
			"extract=true 时额外输出侦察信息（注释、script src、内联脚本里的端点、表单含隐藏字段、链接、meta）。",
		obj(map[string]any{
			"url":     str("完整的 http(s) URL"),
			"extract": map[string]any{"type": "boolean", "description": "true = 附加侦察段（注释/脚本端点/表单/链接/meta）"},
		}, "url"),
		func(ctx context.Context, raw json.RawMessage) (actool.Result, error) {
			var in struct {
				URL     string `json:"url"`
				Extract bool   `json:"extract"`
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				return actool.Errorf("无效参数: " + err.Error()), nil
			}
			page, err := fetchPage(ctx, in.URL, in.Extract)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			return actool.Text(page), nil
		})
}

// assetExts are URLs we refuse outright: fetching them is always the wrong move
// and would waste a round trip (the SDK had the same gate).
var assetExts = map[string]bool{
	".js": true, ".mjs": true, ".cjs": true, ".css": true, ".map": true,
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".svg": true,
	".webp": true, ".avif": true, ".ico": true, ".bmp": true,
	".woff": true, ".woff2": true, ".ttf": true, ".otf": true, ".eot": true,
	".wasm": true, ".mp4": true, ".webm": true, ".mp3": true, ".wav": true, ".ogg": true,
}

func assetExtension(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	p := strings.ToLower(u.Path)
	if i := strings.LastIndex(p, "."); i >= 0 && i > strings.LastIndex(p, "/") {
		return p[i:]
	}
	return ""
}

// fetchClient builds the HTTP client for one mode. `useProxy` selects the
// recording proxy; otherwise the transport is built with Proxy=nil so the
// process's HTTP_PROXY can never silently redirect us.
func fetchClient(useProxy bool) *http.Client {
	tr := &http.Transport{
		Proxy: nil, // never inherit env proxies — see the file header
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		MaxIdleConns:          8,
		IdleConnTimeout:       60 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	if useProxy && webFetchCfg.proxy != "" {
		if pu, err := url.Parse(webFetchCfg.proxy); err == nil {
			tr.Proxy = http.ProxyURL(pu)
		}
		if pool := loadCA(webFetchCfg.caCert); pool != nil {
			tr.TLSClientConfig = tlsConfigWithPool(pool)
		}
	}
	return &http.Client{Transport: tr, Timeout: webFetchTimeout * time.Second}
}

// fetchPage performs the request with one retry, decodes the charset, and
// renders HTML to Markdown.
func fetchPage(ctx context.Context, rawURL string, extract bool) (string, error) {
	if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
		return "", fmt.Errorf("url 必须以 http:// 或 https:// 开头")
	}
	if ext := assetExtension(rawURL); assetExts[ext] {
		return "", fmt.Errorf("WebFetch 不抓静态资源（%s）——请抓引用它的那个页面", ext)
	}

	var lastErr error
	for attempt := 0; attempt < webFetchAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", fmt.Errorf("%s", describeFetchError(ctx.Err(), rawURL))
			case <-time.After(700 * time.Millisecond):
			}
		}
		out, err, retryable := fetchOnce(ctx, rawURL, extract, attempt == 0)
		if err == nil {
			return out, nil
		}
		lastErr = err
		if !retryable {
			break
		}
	}
	return "", fmt.Errorf("%s", describeFetchError(lastErr, rawURL))
}

// fetchOnce does a single attempt. `useProxy` is true on the first try when a
// proxy is configured; the retry goes direct (env proxies still disabled).
func fetchOnce(ctx context.Context, rawURL string, extract, useProxy bool) (string, error, bool) {
	client := fetchClient(useProxy && webFetchCfg.proxy != "")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err, false
	}
	req.Header.Set("User-Agent", browserUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,application/json;q=0.8,*/*;q=0.7")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	// Deliberately NOT setting Accept-Encoding: Go's Transport adds gzip and
	// decompresses transparently, but ONLY when the header is absent. Setting it
	// by hand turns that off and hands the model raw gzip bytes — which is
	// exactly the "WebFetch 返回乱码" failure.

	resp, err := client.Do(req)
	if err != nil {
		return "", err, isTransient(err)
	}
	defer resp.Body.Close()
	// Defence in depth: if a proxy or server hands us compressed bytes anyway
	// (some MITM proxies strip the transport's auto-decompress path), unwrap them
	// so the model never sees binary.
	var reader io.Reader = io.LimitReader(resp.Body, webFetchMaxBytes)
	switch strings.ToLower(resp.Header.Get("Content-Encoding")) {
	case "gzip":
		if gz, gerr := gzip.NewReader(reader); gerr == nil {
			defer gz.Close()
			reader = io.LimitReader(gz, webFetchMaxBytes)
		}
	case "deflate":
		reader = io.LimitReader(flate.NewReader(reader), webFetchMaxBytes)
	}
	body, readErr := io.ReadAll(reader)
	if readErr != nil && len(body) == 0 {
		return "", readErr, isTransient(readErr)
	}

	text := decodeBody(body, resp.Header.Get("Content-Type"))
	ctype := strings.ToLower(resp.Header.Get("Content-Type"))

	var b strings.Builder
	fmt.Fprintf(&b, "[%d %s] %s\n", resp.StatusCode, http.StatusText(resp.StatusCode), rawURL)
	if ct := ctype; ct != "" {
		b.WriteString("Content-Type: " + ct + "\n")
	}
	if sv := resp.Header.Get("Server"); sv != "" {
		b.WriteString("Server: " + sv + "\n")
	}
	if xp := resp.Header.Get("X-Powered-By"); xp != "" {
		b.WriteString("X-Powered-By: " + xp + "\n")
	}

	isHTML := strings.Contains(ctype, "html") || (ctype == "" && looksLikeHTML(text))
	if isHTML {
		doc, perr := html.Parse(strings.NewReader(text))
		if perr == nil {
			if title := pageTitle(doc); title != "" {
				b.WriteString("Title: " + title + "\n")
			}
			b.WriteString("\n")
			b.WriteString(renderMarkdown(doc))
			if extract {
				if recon := extractRecon(doc); recon != "" {
					b.WriteString("\n\n" + recon)
				}
			}
		} else {
			b.WriteString("\n" + text)
		}
	} else {
		b.WriteString("\n" + text)
	}
	return clipChars(strings.TrimSpace(b.String()), webFetchMaxOutput), nil, false
}

// decodeBody converts the response body to UTF-8, honoring the Content-Type
// charset and otherwise sniffing GBK/GB18030 (the common failure that turned
// Chinese pages into mojibake) before falling back to UTF-8.
func decodeBody(body []byte, contentType string) string {
	if len(body) == 0 {
		return ""
	}
	charset := ""
	if _, params, err := mime.ParseMediaType(contentType); err == nil {
		charset = strings.ToLower(strings.TrimSpace(params["charset"]))
	}
	// A meta charset in the first 2KB is authoritative when the header is silent.
	if charset == "" {
		charset = sniffMetaCharset(body)
	}
	switch {
	case charset == "gbk" || charset == "gb2312" || charset == "gb18030" || charset == "x-gbk":
		if out, _, err := transform.Bytes(simplifiedchinese.GB18030.NewDecoder(), body); err == nil {
			return string(out)
		}
	case charset == "big5":
		if out, _, err := transform.Bytes(traditionalchinese.Big5.NewDecoder(), body); err == nil {
			return string(out)
		}
	}
	if utf8.Valid(body) {
		return string(body)
	}
	// Declared UTF-8 (or unknown) but invalid: try GB18030, which is a superset
	// of GBK and decodes almost any Chinese byte sequence.
	if out, _, err := transform.Bytes(simplifiedchinese.GB18030.NewDecoder(), body); err == nil && utf8.Valid(out) {
		return string(out)
	}
	return strings.ToValidUTF8(string(body), "")
}

var metaCharsetRe = regexp.MustCompile(`(?i)<meta[^>]+charset\s*=\s*["']?\s*([a-z0-9_-]+)`)

func sniffMetaCharset(body []byte) string {
	head := body
	if len(head) > 4096 {
		head = head[:4096]
	}
	if m := metaCharsetRe.FindSubmatch(head); len(m) > 1 {
		return strings.ToLower(string(m[1]))
	}
	return ""
}

func looksLikeHTML(s string) bool {
	head := s
	if len(head) > 1024 {
		head = head[:1024]
	}
	low := strings.ToLower(head)
	return strings.Contains(low, "<!doctype html") || strings.Contains(low, "<html")
}

// isTransient reports whether a failed attempt is worth retrying once.
func isTransient(err error) bool {
	if err == nil {
		return false
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	s := strings.ToLower(err.Error())
	for _, n := range []string{"timeout", "connection reset", "connection refused", "eof", "broken pipe", "no such host", "tls handshake", "temporarily unavailable"} {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}

// describeFetchError turns a transport error into a sentence the model can act
// on, instead of a bare Go string it has no idea what to do with.
func describeFetchError(err error, rawURL string) string {
	if err == nil {
		return "抓取失败"
	}
	s := strings.ToLower(err.Error())
	host := ""
	if u, perr := url.Parse(rawURL); perr == nil {
		host = u.Host
	}
	switch {
	case strings.Contains(s, "no such host"):
		return fmt.Sprintf("域名解析失败：%s。检查域名拼写，或该站点已下线。", host)
	case strings.Contains(s, "connection refused") || strings.Contains(s, "actively refused") || strings.Contains(s, "connectex"):
		return fmt.Sprintf("连接被拒绝：%s。端口没开或被防火墙挡了。", host)
	case strings.Contains(s, "timeout") || strings.Contains(s, "deadline"):
		return fmt.Sprintf("连接超时：%s。站点慢或不可达；换个入口（https/http、www/裸域）或改用其他来源。", host)
	case strings.Contains(s, "certificate") || strings.Contains(s, "x509"):
		return fmt.Sprintf("TLS 证书校验失败：%s。目标是自签/过期证书；如果是内部服务，用 Bash + curl -k 抓，或先在浏览器确认。", host)
	case strings.Contains(s, "redirect"):
		return fmt.Sprintf("重定向次数过多：%s。直接用最终落地的 URL 重试。", host)
	case strings.Contains(s, "context canceled"):
		return "抓取被取消（本轮已停止或超出预算）。"
	}
	return "抓取失败：" + err.Error()
}

// ---------- HTML → Markdown ----------

// skipTags are dropped wherever they appear. style/script can legally appear in
// <body> (real sites do it constantly), so this must not be a head-only rule —
// the rendering bug was raw CSS text leaking into the model's context.
var skipTags = map[string]bool{
	"script": true, "style": true, "noscript": true, "svg": true, "template": true,
}

func renderMarkdown(doc *html.Node) string {
	var b strings.Builder
	renderNode(&b, doc)
	out := b.String()
	out = regexp.MustCompile(`[ \t]+\n`).ReplaceAllString(out, "\n")
	out = regexp.MustCompile(`\n{3,}`).ReplaceAllString(out, "\n\n")
	out = regexp.MustCompile(`[ \t]{2,}`).ReplaceAllString(out, " ")
	out = stripRawMarkup(out)
	return strings.TrimSpace(out)
}

// stripRawMarkup is the belt to skipTags' braces. Malformed or truncated pages
// (Baidu, most Chinese portals) can leave a <style>/<script> body as a bare text
// node that the tree walk never sees as an element, and it then floods the
// model's context with minified CSS. Strip those spans textually, including the
// unterminated tail a truncation produces.
func stripRawMarkup(s string) string {
	s = rawStyleRe.ReplaceAllString(s, " ")
	s = rawScriptRe.ReplaceAllString(s, " ")
	// Truncated page: an opening <style/<script with no matching close leaves its
	// body as prose. Only cut when the tail really is code — a short tail, or one
	// still containing HTML structure, is left alone so we never eat real content.
	if loc := unterminatedRawRe.FindStringIndex(s); loc != nil {
		tail := s[loc[1]:]
		if len(tail) > 200 && !strings.Contains(tail, "</") && !strings.Contains(tail, "<p") && !strings.Contains(tail, "<div") {
			s = s[:loc[0]]
		}
	}
	return s
}

var (
	rawStyleRe  = regexp.MustCompile(`(?is)<style\b[^>]*>.*?</style\s*>`)
	rawScriptRe = regexp.MustCompile(`(?is)<script\b[^>]*>.*?</script\s*>`)
	// Also catch a <style/<script whose body looks like markup soup with no close.
	unterminatedRawRe = regexp.MustCompile(`(?is)<(?:style|script)\b[^>]*>`)
)

func renderNode(b *strings.Builder, n *html.Node) {
	if n.Type == html.ElementNode && skipTags[n.Data] {
		return
	}
	if n.Type == html.TextNode {
		// Preserve the original leading/trailing whitespace as a single space.
		// Collapsing it to nothing would join adjacent inline words
		// ("Hello <b>world</b> again" → "Helloworldagain"); keeping it verbatim
		// would put the space inside emphasis markers ("**bold **").
		raw := n.Data
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			if strings.ContainsAny(raw, " \t\n") {
				b.WriteString(" ")
			}
			return
		}
		if strings.HasPrefix(raw, " ") || strings.HasPrefix(raw, "\n") || strings.HasPrefix(raw, "\t") {
			b.WriteString(" ")
		}
		b.WriteString(trimmed)
		if strings.HasSuffix(raw, " ") || strings.HasSuffix(raw, "\n") || strings.HasSuffix(raw, "\t") {
			b.WriteString(" ")
		}
		return
	}
	if n.Type == html.ElementNode {
		switch n.Data {
		case "h1", "h2", "h3", "h4", "h5", "h6":
			level := int(n.Data[1] - '0')
			b.WriteString("\n\n" + strings.Repeat("#", level) + " ")
		case "p", "div", "section", "article", "header", "footer", "tr", "br", "hr":
			b.WriteString("\n")
		case "li":
			b.WriteString("\n- ")
		case "pre":
			b.WriteString("\n```\n")
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if c.Type == html.TextNode {
					b.WriteString(c.Data)
				} else {
					renderNode(b, c)
				}
			}
			b.WriteString("\n```\n")
			return
		case "code":
			b.WriteString("`")
		case "a":
			if href := attr(n, "href"); href != "" {
				b.WriteString("[")
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					renderNode(b, c)
				}
				b.WriteString("](" + href + ")")
				return
			}
		case "strong", "b":
			b.WriteString("**")
		case "em", "i":
			b.WriteString("*")
		}
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		renderNode(b, c)
	}
	if n.Type == html.ElementNode {
		switch n.Data {
		case "code":
			b.WriteString("`")
		case "strong", "b":
			b.WriteString("**")
		case "em", "i":
			b.WriteString("*")
		}
	}
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func pageTitle(doc *html.Node) string {
	var title string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if title != "" || n == nil {
			return
		}
		if n.Type == html.ElementNode && n.Data == "title" && n.FirstChild != nil {
			title = strings.TrimSpace(n.FirstChild.Data)
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return title
}

var endpointRe = regexp.MustCompile(`["'` + "`" + `](/[a-zA-Z0-9_\-./]{2,80})["'` + "`" + `]`)

// extractRecon emits the recon section: comments, script sources, endpoints
// found in inline scripts, forms (including hidden fields), links and meta.
func extractRecon(doc *html.Node) string {
	var comments, scripts, endpoints, forms, links, metas []string
	seen := map[string]bool{}
	add := func(dst *[]string, v string) {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] || len(*dst) >= 120 {
			return
		}
		seen[v] = true
		*dst = append(*dst, v)
	}
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.CommentNode {
			if c := strings.TrimSpace(n.Data); c != "" {
				add(&comments, c)
			}
		}
		if n.Type == html.ElementNode {
			switch n.Data {
			case "script":
				if src := attr(n, "src"); src != "" {
					add(&scripts, src)
				} else if n.FirstChild != nil && n.FirstChild.Type == html.TextNode {
					for _, m := range endpointRe.FindAllStringSubmatch(n.FirstChild.Data, -1) {
						add(&endpoints, m[1])
					}
				}
			case "form":
				f := "form action=" + attr(n, "action") + " method=" + attr(n, "method")
				var inputs []string
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					if c.Type == html.ElementNode && (c.Data == "input" || c.Data == "textarea" || c.Data == "select") {
						name := attr(c, "name")
						if name == "" {
							continue
						}
						val := attr(c, "value")
						typ := attr(c, "type")
						if typ != "" {
							inputs = append(inputs, fmt.Sprintf("%s(%s)=%s", name, typ, val))
						} else {
							inputs = append(inputs, fmt.Sprintf("%s=%s", name, val))
						}
					}
				}
				if len(inputs) > 0 {
					f += " [" + strings.Join(inputs, ", ") + "]"
				}
				add(&forms, f)
			case "a":
				if href := attr(n, "href"); href != "" {
					add(&links, href)
				}
			case "meta":
				if name := attr(n, "name"); name != "" {
					add(&metas, name+"="+attr(n, "content"))
				} else if prop := attr(n, "property"); prop != "" {
					add(&metas, prop+"="+attr(n, "content"))
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	var b strings.Builder
	b.WriteString("=== RECON ===\n")
	section := func(title string, rows []string) {
		if len(rows) == 0 {
			return
		}
		b.WriteString(title + ":\n")
		for _, r := range rows {
			b.WriteString("  " + clipChars(r, 300) + "\n")
		}
	}
	section("注释", comments)
	section("脚本", scripts)
	section("内联端点", endpoints)
	section("表单", forms)
	section("meta", metas)
	section("链接", links)
	return strings.TrimSpace(b.String())
}

func clipChars(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}
