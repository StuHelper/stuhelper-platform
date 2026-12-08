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
}

// RespondConditionalJSON serves an authorized GET or HEAD representation.
// Authenticate, authorize, check current visibility and apply quotas before calling.
func RespondConditionalJSON(w http.ResponseWriter, r *http.Request, o ConditionalOptions) {
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || o.ScopeVary == "" || o.ETagRevision == "" || o.ComputeBody == nil {
		WriteProblem(w, r, ProblemDetails{Status: 500, Code: "internal_error"})
		return
	}
	encode := base64.RawURLEncoding.EncodeToString
	scope := sha256.Sum256([]byte(o.ScopeVary))
	tag := `"v1:` + encode(scope[:]) + ":" + encode([]byte(o.ETagRevision)) + `"`
	cacheControl := "public, no-cache"
	if !o.Public {
		cacheControl = "private, no-cache"
		addVary(w.Header(), "Cookie", "Authorization", "Accept-Language", "X-Review-Text-Encoding")
	}
	w.Header().Set("Cache-Control", cacheControl)
	w.Header().Set("ETag", tag)
	// Match If-None-Match per RFC 9110 §13.1.2 (weak comparison and wildcard '*').
	for _, line := range r.Header.Values("If-None-Match") {
		if matchesIfNoneMatch(line, tag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	body, err := o.ComputeBody()
	var encoded []byte
	if err == nil {
		encoded, err = json.Marshal(body)
	}
	if err != nil {
		WriteProblem(w, r, ProblemDetails{Status: 500, Code: "internal_error"})
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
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
