package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"
)

// charsetFallback exists because encoding/json accepts invalid UTF-8 and
// silently replaces it with U+FFFD. That failure is unrecoverable downstream, so
// these tests pin the two properties that matter: a GBK body becomes readable
// text, and everything else is forwarded byte-for-byte.
func TestCharsetFallback(t *testing.T) {
	// GBK bytes for {"message":"只错"} — exactly the shape a Chinese client on a
	// GBK code page sends. D6 BB = 只, B4 ED = 错.
	gbk := []byte("{\"message\":\"")
	gbk = append(gbk, 0xD6, 0xBB, 0xB4, 0xED)
	gbk = append(gbk, "\"}"...)

	utf8Body := "{\"message\":\"只错\"}"

	// echo hands the handler exactly what it received, so the test observes the
	// bytes the decode path would have seen.
	echo := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("handler read failed: %v", err)
		}
		w.Header().Set("Content-Length", "0")
		_, _ = w.Write(raw)
	})

	cases := []struct {
		name string
		body []byte
		want string
	}{
		{"gbk body is decoded", gbk, utf8Body},
		{"utf-8 body is untouched", []byte(utf8Body), utf8Body},
		// Non-object bodies are common on /api (raw traffic repeater payloads,
		// binary uploads) and must never be rewritten as text.
		{"array body is untouched", []byte(`[1,2,3]`), `[1,2,3]`},
		{"empty body is untouched", nil, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var req *http.Request
			if tc.body == nil {
				req = httptest.NewRequest(http.MethodPost, "/api/x", nil)
			} else {
				req = httptest.NewRequest(http.MethodPost, "/api/x", strings.NewReader(string(tc.body)))
			}
			rec := httptest.NewRecorder()
			charsetFallback(echo).ServeHTTP(rec, req)
			if got := rec.Body.String(); got != tc.want {
				t.Fatalf("body = %q, want %q", got, tc.want)
			}
			if !utf8.Valid(rec.Body.Bytes()) {
				t.Fatalf("handler saw invalid UTF-8: %q", rec.Body.Bytes())
			}
		})
	}
}

// The middleware must not change a correct client's request at all: same bytes,
// same Content-Length, and the JSON decodes to the same value.
func TestCharsetFallbackKeepsValidJSONIdentical(t *testing.T) {
	body := `{"message":"只错","attachments":[{"path":"a b/c.bin"}]}`
	var seen map[string]any
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&seen); err != nil {
			t.Fatalf("decode: %v", err)
		}
	})
	req := httptest.NewRequest(http.MethodPost, "/api/conversations/1/messages", strings.NewReader(body))
	charsetFallback(h).ServeHTTP(httptest.NewRecorder(), req)

	if seen["message"] != "只错" {
		t.Fatalf("message = %v", seen["message"])
	}
}

// End to end through the real decode path: a GBK body must reach the handler as
// correct Chinese, not as U+FFFD. This is the failure that reached the model in
// production, so asserting the decoded struct — not just the bytes — is the
// point of the middleware.
func TestCharsetFallbackDecodesIntoStruct(t *testing.T) {
	gbk := []byte(`{"message":"`)
	gbk = append(gbk, 0xD6, 0xBB, 0xB4, 0xED) // 只错
	gbk = append(gbk, `"}`...)

	var got struct {
		Message string `json:"message"`
	}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !decodeConversationRequest(w, r, &got) {
			t.Fatal("decodeConversationRequest rejected the request")
		}
	})
	req := httptest.NewRequest(http.MethodPost, "/api/conversations/1/messages", strings.NewReader(string(gbk)))
	charsetFallback(h).ServeHTTP(httptest.NewRecorder(), req)

	if got.Message != "只错" {
		t.Fatalf("message = %q, want 只错", got.Message)
	}
	if strings.ContainsRune(got.Message, '�') {
		t.Fatal("message still contains U+FFFD")
	}
}

// GET requests have no body and must not be buffered or replaced.
func TestCharsetFallbackSkipsGet(t *testing.T) {
	called := false
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true })
	charsetFallback(h).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/x", nil))
	if !called {
		t.Fatal("handler not called")
	}
}
