package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func fetchForTest(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	// Tests never use the recording proxy.
	SetWebFetchConfig("", "")
	return srv
}

func runFetch(t *testing.T, url string, extract bool) (string, error) {
	t.Helper()
	in, _ := json.Marshal(map[string]any{"url": url, "extract": extract})
	tool := NewWebFetchTool()
	res, err := tool.Call(context.Background(), in, nil)
	if err != nil {
		return "", err
	}
	if res.IsError {
		return "", &fetchError{res.Flatten()}
	}
	return res.Flatten(), nil
}

type fetchError struct{ msg string }

func (e *fetchError) Error() string { return e.msg }

// The single most common real-world failure: a GBK page arrives as mojibake, the
// model reads garbage and concludes the page is empty. This must decode.
func TestWebFetchDecodesGBK(t *testing.T) {
	// "中文测试" in GBK
	gbk := []byte{0xD6, 0xD0, 0xCE, 0xC4, 0xB2, 0xE2, 0xCA, 0xD4}
	srv := fetchForTest(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=gbk")
		_, _ = w.Write([]byte("<html><body><p>"))
		_, _ = w.Write(gbk)
		_, _ = w.Write([]byte("</p></body></html>"))
	})
	got, err := runFetch(t, srv.URL, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "中文测试") {
		t.Errorf("GBK page not decoded, got:\n%s", got)
	}
}

// A page that declares gbk in <meta> but not in the header must also decode.
func TestWebFetchDecodesGBKFromMeta(t *testing.T) {
	gbk := []byte{0xD6, 0xD0, 0xCE, 0xC4} // 中文
	srv := fetchForTest(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		body := append([]byte(`<html><head><meta charset="gbk"></head><body>`), gbk...)
		body = append(body, []byte("</body></html>")...)
		_, _ = w.Write(body)
	})
	got, err := runFetch(t, srv.URL, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "中文") {
		t.Errorf("meta-charset GBK page not decoded, got:\n%s", got)
	}
}

// A browser UA must be sent: the SDK's hard-coded "norma/0.4" gets 403'd by WAFs.
func TestWebFetchSendsBrowserUserAgent(t *testing.T) {
	var seen string
	srv := fetchForTest(t, func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Get("User-Agent")
		_, _ = w.Write([]byte("<html><body>ok</body></html>"))
	})
	if _, err := runFetch(t, srv.URL, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(seen, "Mozilla/5.0") {
		t.Errorf("user-agent = %q, want a browser UA", seen)
	}
}

func TestWebFetchRendersMarkdownAndTitle(t *testing.T) {
	srv := fetchForTest(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><title>题目页面</title></head><body>
			<h1>标题</h1><p>第一段 <strong>加粗</strong></p><ul><li>项目一</li></ul>
			<a href="/next">下一个</a></body></html>`))
	})
	got, err := runFetch(t, srv.URL, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Title: 题目页面", "# 标题", "**加粗**", "- 项目一", "[下一个](/next)"} {
		if !strings.Contains(got, want) {
			t.Errorf("markdown output missing %q, got:\n%s", want, got)
		}
	}
}

func TestWebFetchExtractRecon(t *testing.T) {
	srv := fetchForTest(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><body>
			<!-- admin page -->
			<script src="/static/app.js"></script>
			<script>fetch("/api/internal/users")</script>
			<form action="/login" method="post"><input name="csrf" type="hidden" value="tok123"></form>
			</body></html>`))
	})
	got, err := runFetch(t, srv.URL, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"=== RECON ===", "admin page", "/static/app.js", "/api/internal/users", "csrf(hidden)=tok123"} {
		if !strings.Contains(got, want) {
			t.Errorf("recon output missing %q, got:\n%s", want, got)
		}
	}
}

// Static assets are refused before any network call — the SDK had this and it
// saves a wasted round trip.
func TestWebFetchRefusesStaticAssets(t *testing.T) {
	for _, u := range []string{"https://x/a.js?v=2", "https://x/y.css", "https://x/z.png"} {
		if _, err := runFetch(t, u, false); err == nil || !strings.Contains(err.Error(), "静态资源") {
			t.Errorf("url %q should be refused as a static asset, err=%v", u, err)
		}
	}
}

// Errors must be actionable for the model, not a bare Go string.
func TestWebFetchErrorsAreActionable(t *testing.T) {
	_, err := runFetch(t, "http://127.0.0.1:1/none", false)
	if err == nil {
		t.Fatal("expected a connection error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "127.0.0.1:1") {
		t.Errorf("error should name the host: %s", msg)
	}
	if strings.Contains(msg, "Get \"http") {
		t.Errorf("raw Go error leaked: %s", msg)
	}
}

// A non-HTML body (JSON) comes back verbatim — no HTML parser interference.
func TestWebFetchReturnsJSONVerbatim(t *testing.T) {
	srv := fetchForTest(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"build":"1.7.2","ok":true}`))
	})
	got, err := runFetch(t, srv.URL, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, `{"build":"1.7.2","ok":true}`) {
		t.Errorf("JSON body altered: %s", got)
	}
	if strings.Contains(got, "Title:") {
		t.Error("a JSON response must not be treated as HTML")
	}
}

// HTTP error statuses are returned with their code so the model can tell a block
// page from real content.
func TestWebFetchSurfacesStatusCode(t *testing.T) {
	srv := fetchForTest(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("<html><body>blocked</body></html>"))
	})
	got, err := runFetch(t, srv.URL, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "403") || !strings.Contains(got, "Forbidden") {
		t.Errorf("status line missing: %s", got)
	}
}
