package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
)

func postJSON(t *testing.T, h http.HandlerFunc, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(body)))
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

func patchJSON(t *testing.T, h http.HandlerFunc, id int64, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPatch, "/", bytes.NewReader([]byte(body)))
	r.SetPathValue("id", strconv.FormatInt(id, 10))
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

func deleteReq(h http.HandlerFunc, id int64) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodDelete, "/", nil)
	r.SetPathValue("id", strconv.FormatInt(id, 10))
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

func newMultipartRequest(path string, body []byte, contentType string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	r.Header.Set("Content-Type", contentType)
	return r
}

func newPathRequest(path string, values map[string]string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range values {
		r.SetPathValue(k, v)
	}
	return r
}

func newRecorder() *httptest.ResponseRecorder { return httptest.NewRecorder() }

func removeAllQuiet(p string) error { return os.RemoveAll(p) }
