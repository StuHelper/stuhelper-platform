package transport

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
)

type ConditionalOptions struct {
	// ScopeVary identifies the resource and any authorization or representation
	// variants which can change the bytes at an identical revision.
	ScopeVary    string
	ETagRevision string
	Public       bool
	ComputeBody  func() (any, error)
	// OnError handles errors returned by ComputeBody or JSON marshaling without
	// writing ETag or Cache-Control headers. When nil, a 500 ProblemDetails is written.
	OnError func(error)
}

// EncodedPayload pairs a revision token with UTF-8 JSON bytes already encoded once
// during an L3 ReadThroughCache miss, allowing RespondConditionalBytes to serve 304
// or 200 responses with zero additional JSON serialization.
type EncodedPayload struct {
	ETagRevision string
	RawJSON      []byte
}

// EncodeJSONPayload encodes body once into an EncodedPayload for L3 cache storage.
func EncodeJSONPayload(etagRevision string, body any) (EncodedPayload, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return EncodedPayload{}, err
	}
	return EncodedPayload{ETagRevision: etagRevision, RawJSON: raw}, nil
}

func formatConditionalETag(scopeVary, etagRevision string) string {
	encode := base64.RawURLEncoding.EncodeToString
	scope := sha256.Sum256([]byte(scopeVary))
	return `"v1:` + encode(scope[:]) + ":" + encode([]byte(etagRevision)) + `"`
}

func writeConditionalHeaders(w http.ResponseWriter, scopeVary, etagRevision string, public bool) string {
	tag := formatConditionalETag(scopeVary, etagRevision)
	cacheControl := "public, no-cache"
	if !public {
		cacheControl = "private, no-cache"
		addVary(w.Header(), "Cookie", "Authorization", "Accept-Language", "X-Review-Text-Encoding")
	}
	w.Header().Set("Cache-Control", cacheControl)
	w.Header().Set("ETag", tag)
	return tag
}

func matchedConditionalRequest(r *http.Request, tag string) bool {
	// Match If-None-Match per RFC 9110 §13.1.2 (weak comparison and wildcard '*').
	for _, line := range r.Header.Values("If-None-Match") {
		if matchesIfNoneMatch(line, tag) {
			return true
		}
	}
	return false
}

// RespondConditionalRevision checks If-None-Match against a lightweight business
// revision after live auth/authorization/guard checks. On 304 hit, loadBody is
// never called; on miss, loadBody is invoked once and marshaled once. Any error
// returned by loadBody or JSON marshaling is returned to the caller without
// mutating ETag or Cache-Control response headers.
func RespondConditionalRevision(w http.ResponseWriter, r *http.Request, scopeVary, etagRevision string, public bool, loadBody func() (any, error)) error {
	var loadErr error
	RespondConditionalJSON(w, r, ConditionalOptions{
		ScopeVary:    scopeVary,
		ETagRevision: etagRevision,
		Public:       public,
		ComputeBody:  loadBody,
		OnError: func(err error) {
			loadErr = err
		},
	})
	return loadErr
}

// RespondConditionalBytes serves a pre-encoded L3 cached payload after live
// auth/authorization/guard checks with zero JSON serialization on both 304 and 200.
func RespondConditionalBytes(w http.ResponseWriter, r *http.Request, scopeVary string, public bool, payload EncodedPayload) {
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || scopeVary == "" || payload.ETagRevision == "" || len(payload.RawJSON) == 0 {
		WriteProblem(w, r, ProblemDetails{Status: 500, Code: "internal_error"})
		return
	}
	tag := writeConditionalHeaders(w, scopeVary, payload.ETagRevision, public)
	if matchedConditionalRequest(r, tag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(payload.RawJSON)
	}
}

// RespondConditionalJSON serves an authorized GET or HEAD representation.
// Authenticate, authorize, check current visibility and apply quotas before calling.
func RespondConditionalJSON(w http.ResponseWriter, r *http.Request, o ConditionalOptions) {
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || o.ScopeVary == "" || o.ETagRevision == "" || o.ComputeBody == nil {
		WriteProblem(w, r, ProblemDetails{Status: 500, Code: "internal_error"})
		return
	}
	tag := formatConditionalETag(o.ScopeVary, o.ETagRevision)
	if matchedConditionalRequest(r, tag) {
		writeConditionalHeaders(w, o.ScopeVary, o.ETagRevision, o.Public)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	body, err := o.ComputeBody()
	var encoded []byte
	if err == nil {
		encoded, err = json.Marshal(body)
	}
	if err != nil {
		if o.OnError != nil {
			o.OnError(err)
			return
		}
		WriteProblem(w, r, ProblemDetails{Status: 500, Code: "internal_error"})
		return
	}
	writeConditionalHeaders(w, o.ScopeVary, o.ETagRevision, o.Public)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(encoded)
	}
}

func matchesIfNoneMatch(line, tag string) bool {
	trimmed := strings.Trim(line, " \t")
	if trimmed == "*" {
		return true
	}
	line = trimmed
	for emptyElements := 0; line != ""; {
		line = strings.TrimLeft(line, " \t")
		if line == "" {
			return false
		}
		if line[0] == ',' {
			emptyElements++
			if emptyElements > 32 {
				return false
			}
			line = line[1:]
			continue
		}
		if strings.HasPrefix(line, "W/") {
			line = line[2:]
		}
		if !strings.HasPrefix(line, `"`) {
			return false
		}
		closeQuote := strings.IndexByte(line[1:], '"')
		if closeQuote < 0 {
			return false
		}
		token, rest := line[:closeQuote+2], strings.TrimLeft(line[closeQuote+2:], " \t")
		if rest != "" && rest[0] != ',' {
			return false
		}
		if token == tag {
			return true
		}
		if rest == "" {
			return false
		}
		line = rest[1:]
	}
	return false
}

func addVary(headers http.Header, names ...string) {
	vary := strings.Join(headers.Values("Vary"), ", ")
	for _, name := range names {
		if slices.ContainsFunc(strings.Split(vary, ","), func(v string) bool {
			v = strings.TrimSpace(v)
			return v == "*" || strings.EqualFold(v, name)
		}) {
			continue
		}
		if vary != "" {
			vary += ", "
		}
		vary += name
	}
	headers.Set("Vary", vary)
}
