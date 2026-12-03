package transport

import (
	"context"
	"net/http"
	"time"

	"github.com/StuHelper/stuhelper-platform/internal/api/gen"
	"github.com/StuHelper/stuhelper-platform/module"
)

// CapabilitiesHandler serves the complete public capability announcement.
func CapabilitiesHandler(registry *module.Registry) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		capabilities, err := registry.Capabilities(ctx)
		if err != nil {
			problem(w, r, http.StatusServiceUnavailable, "capabilities_unavailable")
			return
		}
		JSON(w, http.StatusOK, gen.Capabilities{ApiVersion: gen.N1, Capabilities: capabilities})
	})
}
