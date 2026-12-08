package transport

import (
	"encoding/json"
	"net/http"
	"strconv"
)

// ProblemDetails is an RFC 9457 problem with StuHelper protocol extensions.
type ProblemDetails struct {
	Type              string         `json:"type"`
	Title             string         `json:"title"`
	Status            int            `json:"status"`
	Detail            string         `json:"detail,omitempty"`
	Code              string         `json:"code"`
	Subcode           string         `json:"subcode,omitempty"`
	RequestID         string         `json:"request_id"`
	RetryAfterSeconds int            `json:"retry_after_seconds,omitempty"`
	Challenge         any            `json:"challenge,omitempty"`
	Fields            map[string]any `json:"fields,omitempty"`
}

func WriteProblem(w http.ResponseWriter, r *http.Request, p ProblemDetails) {
	_, id, err := EnsureRequestID(w, r)
	if err != nil {
		p = ProblemDetails{Status: http.StatusServiceUnavailable, Code: "request_unavailable"}
	}
	p.RequestID = id
	if p.Type == "" {
		p.Type = "about:blank"
	}
	if p.Status < 400 || p.Status > 599 {
		p.Status = http.StatusInternalServerError
	}
	if p.Title == "" {
		p.Title = http.StatusText(p.Status)
	}
	w.Header().Del("ETag")
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("Cache-Control", "no-store")
	if p.RetryAfterSeconds > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(p.RetryAfterSeconds))
	}
	w.WriteHeader(p.Status)
	if r.Method != http.MethodHead {
		_ = json.NewEncoder(w).Encode(p)
	}
}
