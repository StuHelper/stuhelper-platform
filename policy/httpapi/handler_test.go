package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/StuHelper/stuhelper-platform/account"
	"github.com/StuHelper/stuhelper-platform/admin"
	"github.com/StuHelper/stuhelper-platform/policy"
	"github.com/StuHelper/stuhelper-platform/transport"
)

type stubAuthn struct {
	fn func(*http.Request) (account.Principal, error)
}

func (s stubAuthn) Authenticate(r *http.Request) (account.Principal, error) { return s.fn(r) }

type stubAuthz struct {
	fn func(context.Context, account.Principal, string, admin.Scope) error
}

func (s stubAuthz) Evaluate(ctx context.Context, p account.Principal, cap string, scope admin.Scope) error {
	return s.fn(ctx, p, cap, scope)
}

type stubPolicyRepo struct {
	policy.Repository
}

func (stubPolicyRepo) Effective(context.Context, policy.Target) (policy.Persisted, error) {
	return policy.Persisted{}, policy.ErrNotFound
}

func testPolicyStore(t *testing.T) *policy.Store {
	t.Helper()
	reg := policy.NewPlatformRegistry()
	if err := reg.Register(policy.Descriptor{
		Key: "reviews.enabled", Module: "reviews", Scope: policy.SchoolOverridable,
		ValueType: policy.Bool, Default: json.RawMessage("true"),
		TitleKey: "reviews.enabled.title", DescriptionKey: "reviews.enabled.description",
	}); err != nil {
		t.Fatal(err)
	}
	return policy.NewStore(reg, stubPolicyRepo{}, time.Minute)
}

func mountMux(routes []transport.Route) *http.ServeMux {
	mux := http.NewServeMux()
	for _, route := range routes {
		mux.Handle(route.Method+" "+route.Path, route.Handler)
	}
	return mux
}

func TestPolicyRoutesDependencyAndAuthFailures(t *testing.T) {
	principal := account.Principal{Issuer: "https://sso.example", Subject: "admin-1"}
	cases := []struct {
		name   string
		routes []transport.Route
		status int
		code   string
	}{
		{
			name:   "nil dependencies",
			routes: NewRoutes(nil, nil, nil),
			status: http.StatusServiceUnavailable,
			code:   "unavailable",
		},
		{
			name: "unauthenticated",
			routes: NewRoutes(testPolicyStore(t), stubAuthn{func(*http.Request) (account.Principal, error) {
				return account.Principal{}, transport.ErrUnauthenticated
			}}, stubAuthz{func(context.Context, account.Principal, string, admin.Scope) error { return nil }}),
			status: http.StatusUnauthorized,
			code:   "authentication_required",
		},
		{
			name: "authn forbidden",
			routes: NewRoutes(testPolicyStore(t), stubAuthn{func(*http.Request) (account.Principal, error) {
				return account.Principal{}, transport.ErrForbidden
			}}, stubAuthz{func(context.Context, account.Principal, string, admin.Scope) error { return nil }}),
			status: http.StatusForbidden,
			code:   "permission_denied",
		},
		{
			name: "authn outage",
			routes: NewRoutes(testPolicyStore(t), stubAuthn{func(*http.Request) (account.Principal, error) {
				return account.Principal{}, errors.New("idp down")
			}}, stubAuthz{func(context.Context, account.Principal, string, admin.Scope) error { return nil }}),
			status: http.StatusServiceUnavailable,
			code:   "unavailable",
		},
		{
			name: "authz denied",
			routes: NewRoutes(testPolicyStore(t), stubAuthn{func(*http.Request) (account.Principal, error) {
				return principal, nil
			}}, stubAuthz{func(context.Context, account.Principal, string, admin.Scope) error { return admin.ErrForbidden }}),
			status: http.StatusForbidden,
			code:   "permission_denied",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux := mountMux(tc.routes)
			req := httptest.NewRequest(http.MethodGet, basePath+"/schema", nil)
			res := httptest.NewRecorder()
			mux.ServeHTTP(res, req)
			if res.Code != tc.status || res.Header().Get("Content-Type") != "application/problem+json" ||
				res.Header().Get("Cache-Control") != "no-store" || res.Header().Get("X-Request-ID") == "" {
				t.Fatalf("got %d %v %s", res.Code, res.Header(), res.Body.String())
			}
			var body transport.ProblemDetails
			if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil || body.Code != tc.code {
				t.Fatalf("body=%+v err=%v", body, err)
			}
		})
	}
}

func TestPolicyRoutesQueryAndWriteInputValidation(t *testing.T) {
	principal := account.Principal{Issuer: "https://sso.example", Subject: "admin-1"}
	var gotScope admin.Scope
	mux := mountMux(NewRoutes(
		testPolicyStore(t),
		stubAuthn{func(*http.Request) (account.Principal, error) { return principal, nil }},
		stubAuthz{func(_ context.Context, _ account.Principal, _ string, scope admin.Scope) error {
			gotScope = scope
			return nil
		}},
	))

	// School-scoped schema lists only school-overridable descriptors.
	req := httptest.NewRequest(http.MethodGet, basePath+"/schema?school_id=school-a", nil)
	res := httptest.NewRecorder()
	mux.ServeHTTP(res, req)
	if res.Code != http.StatusOK || gotScope.School != "school-a" {
		t.Fatalf("school schema: code=%d scope=%+v body=%s", res.Code, gotScope, res.Body.String())
	}
	var descriptors []map[string]any
	if err := json.Unmarshal(res.Body.Bytes(), &descriptors); err != nil || len(descriptors) != 1 || descriptors[0]["key"] != "reviews.enabled" {
		t.Fatalf("unexpected descriptors: %v %v", descriptors, err)
	}

	// Bad queries and bad write payloads return 400 problem+json.
	badRequests := []struct {
		method, path, contentType, body string
		idemHeaders                     []string
	}{
		{http.MethodGet, basePath + "/schema?unknown=1", "", "", nil},
		{http.MethodGet, basePath + "/schema?school_id=bad/school", "", "", nil},
		{http.MethodGet, basePath + "?school_id=a&school_id=b", "", "", nil},
		{http.MethodGet, basePath + "/reviews.enabled/revisions?limit=0", "", "", nil},
		{http.MethodPut, basePath + "/reviews.enabled", "text/plain", `{}`, []string{"k1"}},
		{http.MethodPut, basePath + "/reviews.enabled", "application/json", `{"expected_revision":0,"value":false,"reason":"valid reason"}`, nil},
		{http.MethodPut, basePath + "/reviews.enabled", "application/json", `{"expected_revision":0,"value":false,"reason":"valid reason"}`, []string{"k1", "k2"}},
		{http.MethodPut, basePath + "/reviews.enabled", "application/json", `{"expected_revision":0,"value":false,"reason":"valid reason","extra":1}`, []string{"k1"}},
		{http.MethodPut, basePath + "/reviews.enabled", "application/json", `{"expected_revision":0,"value":false,"reason":"valid reason"} trailing`, []string{"k1"}},
		{http.MethodPost, basePath + "/reviews.enabled/rollback", "application/json", `{"expected_revision":1,"reason":"valid reason"}`, []string{"k1"}},
		{http.MethodPut, basePath + "/reviews.enabled", "application/json", `{"expected_revision":0,"value":false,"reason":"` + strings.Repeat("a", 70000) + `"}`, []string{"k1"}},
	}
	for _, tc := range badRequests {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		if tc.contentType != "" {
			req.Header.Set("Content-Type", tc.contentType)
		}
		for _, k := range tc.idemHeaders {
			req.Header.Add("Idempotency-Key", k)
		}
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		if res.Code != http.StatusBadRequest || res.Header().Get("Content-Type") != "application/problem+json" {
			t.Fatalf("%s %s: expected 400 problem+json, got %d %s", tc.method, tc.path, res.Code, res.Body.String())
		}
	}
}
