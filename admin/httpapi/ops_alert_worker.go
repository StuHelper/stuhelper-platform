package httpapi

import (
	"encoding/json"
	"net/http"

	a "github.com/StuHelper/stuhelper-platform/admin"
	"github.com/StuHelper/stuhelper-platform/transport"
)

const (
	OpsAlertAdminPath  = "/api/v1/platform/admin/ops-alert-policy"
	OpsAlertWorkerPath = "/api/v1/platform/operations/ops-alert-policy/worker"
)

// OpsAlertWorkerHandler requires a deployment credential verifier that returns
// the registered executor assigned to that credential.
func OpsAlertWorkerHandler(s *a.Service, authenticate func(*http.Request) (string, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		r, _, err := transport.EnsureRequestID(w, r)
		if err != nil || s == nil || authenticate == nil {
			failure(w, r, a.ErrUnavailable)
			return
		}
		executor, err := authenticate(r)
		if err != nil {
			failure(w, r, err)
			return
		}
		if r.URL.RawQuery != "" {
			failure(w, r, a.ErrInvalid)
			return
		}
		var out any
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			out, err = s.WorkerOpsAlertPolicy(r.Context(), executor)
		case http.MethodPost:
			var in struct {
				Revision *int64 `json:"revision"`
			}
			if err = decodeBody(w, r, &in, 1024); err == nil {
				if in.Revision == nil {
					err = a.ErrInvalid
				} else {
					out, err = s.AcknowledgeOpsAlertPolicy(r.Context(), executor, *in.Revision)
				}
			}
		default:
			w.Header().Set("Allow", "GET, HEAD, POST")
			transport.WriteProblem(w, r, transport.ProblemDetails{Status: http.StatusMethodNotAllowed, Code: "method_not_allowed"})
			return
		}
		if err != nil {
			failure(w, r, err)
			return
		}
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		_ = json.NewEncoder(w).Encode(out)
	})
}
