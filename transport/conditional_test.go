package transport

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

type liveAuthorizer func() error

func (a liveAuthorizer) Authorize(context.Context, Principal, string, Resource) error { return a() }

func TestConditionalJSONChecksLivePermissionBeforeETag(t *testing.T) {
	var revoked bool
	var calls int
	const path = "/api/v1/example"
	routes := []Route{{Method: "GET", Path: path, Module: "example", Capability: "example.read", Access: Protected,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			RespondConditionalJSON(w, r, ConditionalOptions{ScopeVary: "example:authorized-user", ETagRevision: "7",
				ComputeBody: func() (any, error) { calls++; return map[string]bool{"visible": true}, nil }})
		})}}
	h, err := NewHandler(registry(t, true), routes, authenticator{}, liveAuthorizer(func() error {
		if revoked {
			return ErrForbidden
		}
		return nil
	}), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	get := func(tag string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("If-None-Match", tag)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	w := get("")
	tag := w.Header().Get("ETag")
	if w.Code != 200 || tag == "" || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Cache-Control") != "private, no-cache" || w.Header().Get("Vary") != "Cookie, Authorization, Accept-Language, X-Review-Text-Encoding" {
		t.Fatal(w.Code, w.Header())
	}
	if w := get("W/" + tag); w.Code != 304 || w.Body.Len() != 0 || calls != 1 {
		t.Fatal(w.Code, calls)
	}
	if w := get("*"); w.Code != 304 || w.Body.Len() != 0 || calls != 1 {
		t.Fatal(w.Code, calls)
	}
	if w := get(`"other,tag", , ` + tag); w.Code != 304 || w.Body.Len() != 0 || calls != 1 {
		t.Fatal(w.Code, w.Body.String(), calls)
	}
	revoked = true
	if w := get(tag); w.Code != 403 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("ETag") != "" || calls != 1 {
		t.Fatal(w.Code, w.Header(), calls)
	}
	if w := get("*"); w.Code != 403 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("ETag") != "" || calls != 1 {
		t.Fatal(w.Code, w.Header(), calls)
	}
}

func TestWriteProblemSetsRFC9457Headers(t *testing.T) {
	w := httptest.NewRecorder()
	w.Header().Set("ETag", `"old"`)
	WriteProblem(w, httptest.NewRequest("GET", "/", nil), ProblemDetails{
		Status: 429, Code: "rate_limited", RetryAfterSeconds: 7,
	})
	var body ProblemDetails
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if w.Code != 429 || body.RequestID == "" || body.RequestID != w.Header().Get("X-Request-ID") ||
		w.Header().Get("Content-Type") != "application/problem+json" || w.Header().Get("Cache-Control") != "no-store" ||
		w.Header().Get("Retry-After") != "7" || w.Header().Get("ETag") != "" || body.Type != "about:blank" {
		t.Fatal(w.Code, w.Header(), body)
	}
}

func TestCapabilitiesHandlerUsesPublicStrongETag(t *testing.T) {
	h := CapabilitiesHandler(registry(t, true))
	req := httptest.NewRequest("GET", "/api/v1/system/capabilities", nil)
	first := httptest.NewRecorder()
	h.ServeHTTP(first, req)
	tag := first.Header().Get("ETag")
	if first.Code != 200 || len(tag) < 2 || tag[0] != '"' || first.Header().Get("Cache-Control") != "public, no-cache" {
		t.Fatal(first.Code, first.Header(), first.Body)
	}
	req.Header.Set("If-None-Match", tag)
	second := httptest.NewRecorder()
	h.ServeHTTP(second, req)
	if second.Code != 304 || second.Body.Len() != 0 || second.Header().Get("ETag") != tag {
		t.Fatal(second.Code, second.Header(), second.Body)
	}
}
