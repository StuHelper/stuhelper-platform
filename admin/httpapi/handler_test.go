package httpapi_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/StuHelper/stuhelper-platform/account"
	"github.com/StuHelper/stuhelper-platform/admin"
	"github.com/StuHelper/stuhelper-platform/admin/httpapi"
	"github.com/StuHelper/stuhelper-platform/module"
	"github.com/StuHelper/stuhelper-platform/transport"
	"go.uber.org/fx"
	"go.uber.org/fx/fxtest"
)

type stubIdentity struct{}

func (stubIdentity) PlatformAdmin(_ context.Context, p account.Principal) (bool, error) {
	return p.Subject == "boss", nil
}

type noopStore struct{}

func (noopStore) Role(_ context.Context, id string) (admin.Role, error) {
	if id == "existing" {
		return admin.Role{ID: "existing", Name: "Existing", Capabilities: []string{"resources.manage"}}, nil
	}
	return admin.Role{}, admin.ErrNotFound
}
func (noopStore) Effective(_ context.Context, sub string) (admin.Effective, error) {
	return admin.Effective{AuthorizationMode: admin.ExplicitGrants, Subject: sub, Revision: "0", Grants: []admin.Grant{}}, nil
}
func (noopStore) CreateRole(context.Context, admin.Role) error { return nil }
func (noopStore) Change(context.Context, string, admin.Mutation, bool) (admin.Revision, error) {
	return admin.Revision{Revision: "1"}, nil
}
func (noopStore) Record(context.Context, admin.Record) error { return nil }
func (noopStore) Replay(context.Context, string, string, string, time.Time) ([]byte, error) {
	return nil, nil
}
func (noopStore) SaveReplay(context.Context, string, string, string, []byte, time.Time) error {
	return nil
}
func (noopStore) ReadAudit(context.Context, admin.AuditRequest) (admin.AuditBatch, error) {
	return admin.AuditBatch{Snapshot: "s", Records: []admin.Record{}}, nil
}

type noopRepo struct{}

func (noopRepo) View(_ context.Context, fn func(admin.Store) error) error  { return fn(noopStore{}) }
func (noopRepo) Write(_ context.Context, fn func(admin.Store) error) error { return fn(noopStore{}) }

func TestAdminRouteAndDependencyFailuresMatchContract(t *testing.T) {
	for _, check := range []struct {
		name    string
		enabled []string
	}{
		{name: "router"},
		{name: "repository", enabled: []string{"platform"}},
	} {
		t.Run(check.name, func(t *testing.T) {
			registry, err := module.New([]module.Definition{{Descriptor: module.Descriptor{
				ID: "platform", Version: "development", API: 1, Capabilities: []string{"platform.modules", admin.OpsAlertPolicyCapability},
			}}}, check.enabled)
			if err != nil {
				t.Fatal(err)
			}
			app := fxtest.New(t, fx.Invoke(registry.RegisterLifecycle))
			app.RequireStart()
			t.Cleanup(app.RequireStop)
			var entered bool
			routes := (httpapi.Handler{
				Service: admin.Service{Repo: noopRepo{}, Identity: stubIdentity{}},
				Authenticate: func(*http.Request) (account.Principal, error) {
					entered = true
					return account.Principal{Issuer: "urn:test", Subject: "boss"}, nil
				},
			}).Routes()
			for i := range routes {
				routes[i].Handler = http.HandlerFunc(routes[i].Handler.ServeHTTP)
			}
			handler, err := transport.NewHandler(registry, routes, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/platform/admin/roles", nil))
			var result struct {
				Code      string `json:"code"`
				RequestID string `json:"request_id"`
			}
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("Content-Type") != "application/problem+json" ||
				json.Unmarshal(w.Body.Bytes(), &result) != nil ||
				result.Code != "unavailable" || result.RequestID == "" || result.RequestID != w.Header().Get("X-Request-ID") {
				t.Fatalf("failure does not match contract: %d %s %s", w.Code, w.Header().Get("Content-Type"), w.Body.String())
			}
			if entered != (len(check.enabled) > 0) {
				t.Fatalf("unexpected handler invocation: %t", entered)
			}
		})
	}
}

func TestAdminHTTPHandlerValidationWithoutPostgres(t *testing.T) {
	mux := http.NewServeMux()
	httpapi.Handler{
		Service: admin.Service{
			Repo:     noopRepo{},
			Identity: stubIdentity{},
			CapabilityCatalog: func(context.Context) ([]string, error) {
				return []string{"resources.manage", "guard.read", "resources.manage"}, nil
			},
		},
		Authenticate: func(r *http.Request) (account.Principal, error) {
			sub := r.Header.Get("X-Actor")
			if sub == "" {
				return account.Principal{}, admin.ErrUnauthenticated
			}
			return account.Principal{Issuer: "urn:test", Subject: sub}, nil
		},
	}.Register(mux)

	call := func(method, target, actor, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		if actor != "" {
			req.Header.Set("X-Actor", actor)
		}
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}

	if w := call("GET", "/api/v1/platform/admin/role-templates", "", "", ""); w.Code != 401 {
		t.Fatalf("expected 401, got %d", w.Code)
	}
	if w := call("GET", "/api/v1/platform/admin/role-templates", "boss", "", ""); w.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if w := call("GET", "/api/v1/platform/admin/role-capabilities", "member", "", ""); w.Code != http.StatusForbidden {
		t.Fatalf("non-platform administrator can read the role catalogue: %d %s", w.Code, w.Body.String())
	}
	catalogue := call("GET", "/api/v1/platform/admin/role-capabilities", "boss", "", "")
	var capabilities []string
	if catalogue.Code != 200 || json.Unmarshal(catalogue.Body.Bytes(), &capabilities) != nil || !slices.Equal(capabilities, []string{"guard.read", "resources.manage"}) {
		t.Fatalf("invalid capability catalogue: %d %s", catalogue.Code, catalogue.Body.String())
	}
	if w := call("GET", "/api/v1/platform/admin/roles/missing", "boss", "", ""); w.Code != 404 {
		t.Fatalf("expected 404, got %d", w.Code)
	}
	if w := call("GET", "/api/v1/platform/admin/roles/existing", "boss", "", ""); w.Code != 200 {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if w := call("POST", "/api/v1/platform/admin/roles", "boss", "", `{"role":{"id":"r","name":"r","capabilities":["a.b"]},"reason":"ok"}`); w.Code != 400 {
		t.Fatalf("expected 400 missing Idempotency-Key, got %d", w.Code)
	}
	if w := call("POST", "/api/v1/platform/admin/roles", "boss", "old-role", `{"role":{"id":"r","name":"r","capabilities":["a.b"]},"reason":"ok"}`); w.Code != 400 {
		t.Fatalf("expected removed reason to be rejected, got %d: %s", w.Code, w.Body.String())
	}
	w := call("POST", "/api/v1/platform/admin/roles", "boss", "new-role", `{"role":{"name":"新角色","capabilities":["a.b"]}}`)
	var role admin.Role
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &role) != nil || role.ID == "" || role.Name != "新角色" {
		t.Fatalf("expected a role with a generated ID, got %d: %s", w.Code, w.Body.String())
	}
}

func (noopStore) ListRoles(context.Context, admin.RoleQuery) ([]admin.Role, error) {
	return nil, admin.ErrUnavailable
}

func (noopStore) ListAdministrators(context.Context, admin.AdministratorQuery) ([]admin.AdministratorSummary, error) {
	return nil, admin.ErrUnavailable
}

func (noopStore) ApplyGrantChanges(context.Context, string, string, []admin.GrantTarget, []admin.GrantTarget, string, time.Time) (admin.Revision, error) {
	return admin.Revision{}, admin.ErrUnavailable
}
