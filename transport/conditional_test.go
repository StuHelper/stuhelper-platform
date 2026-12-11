package transport

import (
	"context"
	"encoding/json"
	"errors"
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

func TestRespondConditionalRevisionAndBytesZeroDoubleMarshal(t *testing.T) {
	var loads int
	req := httptest.NewRequest("GET", "/api/v1/demo", nil)
	first := httptest.NewRecorder()
	if err := RespondConditionalRevision(first, req, "demo:school-1", "rev-42", false, func() (any, error) {
		loads++
		return map[string]int{"count": 3}, nil
	}); err != nil {
		t.Fatalf("first unexpected err: %v", err)
	}
	tag := first.Header().Get("ETag")
	if first.Code != 200 || loads != 1 || first.Body.String() != `{"count":3}` || first.Header().Get("Cache-Control") != "private, no-cache" {
		t.Fatalf("first: code=%d loads=%d body=%q headers=%v", first.Code, loads, first.Body.String(), first.Header())
	}

	req.Header.Set("If-None-Match", tag)
	hit := httptest.NewRecorder()
	if err := RespondConditionalRevision(hit, req, "demo:school-1", "rev-42", false, func() (any, error) {
		loads++
		return nil, nil
	}); err != nil {
		t.Fatalf("304 unexpected err: %v", err)
	}
	if hit.Code != 304 || loads != 1 || hit.Body.Len() != 0 {
		t.Fatalf("304 hit called loadBody: code=%d loads=%d", hit.Code, loads)
	}

	// On miss, errors returned by loadBody must propagate intact without writing ETag or overwriting Cache-Control.
	errCases := []error{
		errors.New("invalid_input"),
		ErrForbidden,
		context.Canceled,
		ErrUnavailable,
	}
	for _, wantErr := range errCases {
		errReq := httptest.NewRequest("GET", "/api/v1/demo", nil)
		errReq.Header.Set("If-None-Match", `"v1:stale:etag"`)
		errResp := httptest.NewRecorder()
		errResp.Header().Set("Cache-Control", "no-store")
		gotErr := RespondConditionalRevision(errResp, errReq, "demo:school-1", "rev-42", false, func() (any, error) {
			return nil, wantErr
		})
		if !errors.Is(gotErr, wantErr) {
			t.Fatalf("got err %v, want %v", gotErr, wantErr)
		}
		if errResp.Header().Get("ETag") != "" {
			t.Fatalf("dirty ETag header written on loadBody error: %v", errResp.Header())
		}
		if errResp.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("Cache-Control overwritten on loadBody error: %v", errResp.Header())
		}
		if errResp.Body.Len() != 0 || errResp.Flushed {
			t.Fatalf("unexpected response written on loadBody error: code=%d body=%q", errResp.Code, errResp.Body.String())
		}
	}

	payload, err := EncodeJSONPayload("rev-42", map[string]string{"title": "cached"})
	if err != nil {
		t.Fatal(err)
	}
	bytesReq := httptest.NewRequest("GET", "/api/v1/demo", nil)
	bytesResp := httptest.NewRecorder()
	RespondConditionalBytes(bytesResp, bytesReq, "demo:school-1", false, payload)
	if bytesResp.Code != 200 || bytesResp.Body.String() != `{"title":"cached"}` || bytesResp.Header().Get("ETag") != tag || bytesResp.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("bytes 200: code=%d body=%q headers=%v", bytesResp.Code, bytesResp.Body.String(), bytesResp.Header())
	}
	bytesReq.Header.Set("If-None-Match", tag)
	bytes304 := httptest.NewRecorder()
	RespondConditionalBytes(bytes304, bytesReq, "demo:school-1", false, payload)
	if bytes304.Code != 304 || bytes304.Body.Len() != 0 {
		t.Fatalf("bytes 304: code=%d body=%q", bytes304.Code, bytes304.Body.String())
	}
}

func TestWithETagTransformerShortCircuits304WithoutComputeBody(t *testing.T) {
	transform := func(upstream string) string {
		return FormatConditionalETag("outer", upstream)
	}
	rawTag := FormatConditionalETag("inner", "rev-9")
	wantTag := transform(rawTag)
	if rawTag == wantTag {
		t.Fatal("transformed tag must differ from internal upstream tag")
	}

	var loads int
	req := httptest.NewRequest("GET", "/api/v1/demo", nil)
	req = req.WithContext(WithETagTransformer(req.Context(), transform))
	first := httptest.NewRecorder()
	if err := RespondConditionalRevision(first, req, "inner", "rev-9", false, func() (any, error) {
		loads++
		return map[string]int{"ok": 1}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if first.Code != 200 || loads != 1 || first.Header().Get("ETag") != wantTag {
		t.Fatalf("first: code=%d loads=%d etag=%q want=%q", first.Code, loads, first.Header().Get("ETag"), wantTag)
	}

	// Internal upstream tag must NOT match when boundary transformer is active.
	rawReq := httptest.NewRequest("GET", "/api/v1/demo", nil)
	rawReq = rawReq.WithContext(WithETagTransformer(rawReq.Context(), transform))
	rawReq.Header.Set("If-None-Match", rawTag)
	rawMiss := httptest.NewRecorder()
	if err := RespondConditionalRevision(rawMiss, rawReq, "inner", "rev-9", false, func() (any, error) {
		loads++
		return map[string]int{"ok": 1}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if rawMiss.Code != 200 || loads != 2 {
		t.Fatalf("raw internal ETag unexpectedly matched: code=%d loads=%d", rawMiss.Code, loads)
	}

	// Boundary-transformed tag short-circuits 304 without calling loadBody.
	hitReq := httptest.NewRequest("GET", "/api/v1/demo", nil)
	hitReq = hitReq.WithContext(WithETagTransformer(hitReq.Context(), transform))
	hitReq.Header.Set("If-None-Match", wantTag)
	hitResp := httptest.NewRecorder()
	if err := RespondConditionalRevision(hitResp, hitReq, "inner", "rev-9", false, func() (any, error) {
		loads++
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if hitResp.Code != 304 || loads != 2 || hitResp.Header().Get("ETag") != wantTag || hitResp.Body.Len() != 0 {
		t.Fatalf("304 hit failed: code=%d loads=%d etag=%q body=%q", hitResp.Code, loads, hitResp.Header().Get("ETag"), hitResp.Body.String())
	}

	// RespondConditionalBytes also honors WithETagTransformer.
	payload, err := EncodeJSONPayload("rev-9", map[string]int{"ok": 1})
	if err != nil {
		t.Fatal(err)
	}
	bytesHit := httptest.NewRecorder()
	RespondConditionalBytes(bytesHit, hitReq, "inner", false, payload)
	if bytesHit.Code != 304 || bytesHit.Header().Get("ETag") != wantTag || bytesHit.Body.Len() != 0 {
		t.Fatalf("bytes 304 hit failed: code=%d etag=%q", bytesHit.Code, bytesHit.Header().Get("ETag"))
	}
}
