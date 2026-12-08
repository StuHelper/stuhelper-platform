// Package httpapi adapts the policy store to platform administration routes.
package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"

	"github.com/StuHelper/stuhelper-platform/account"
	"github.com/StuHelper/stuhelper-platform/admin"
	"github.com/StuHelper/stuhelper-platform/policy"
	sdk "github.com/StuHelper/stuhelper-platform/sdk/policy"
	"github.com/StuHelper/stuhelper-platform/transport"
)

const basePath = "/api/v1/platform/admin/policies"

type Authorizer interface {
	Evaluate(context.Context, account.Principal, string, admin.Scope) error
}

type handler struct {
	store *policy.Store
}

type actorKey struct{}
type allowedModulesKey struct{}

// NewRoutes checks authentication (including host CSRF policy for writes) and
// current admin grants before invoking the generated strict server.
func NewRoutes(store *policy.Store, authn transport.Authenticator, authz Authorizer) []transport.Route {
	strict := sdk.NewStrictHandlerWithOptions(handler{store}, nil, sdk.StrictHTTPServerOptions{
		RequestErrorHandlerFunc: invalid, ResponseErrorHandlerFunc: failure,
	})
	server := sdk.HandlerWithOptions(strict, sdk.StdHTTPServerOptions{ErrorHandlerFunc: invalid})
	httpHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		r, _, err := transport.EnsureRequestID(w, r)
		if err != nil || authn == nil || authz == nil || store == nil {
			failure(w, r, policy.ErrUnavailable)
			return
		}
		principal, err := authn.Authenticate(r)
		if err != nil || !principal.Valid() {
			switch {
			case errors.Is(err, transport.ErrForbidden):
				err = admin.ErrForbidden
			case err == nil || errors.Is(err, transport.ErrUnauthenticated):
				err = admin.ErrUnauthenticated
			default:
				err = policy.ErrUnavailable
			}
			failure(w, r, err)
			return
		}
		school, err := requestSchool(r)
		if err != nil {
			failure(w, r, err)
			return
		}
		scope := admin.Global
		if school != "" {
			scope.School = school
		}
		ctx := r.Context()
		if key := r.PathValue("key"); key != "" {
			if d, ok := store.Lookup(key); ok {
				scope.Module = d.Module
			}
			if err := authz.Evaluate(ctx, principal, policy.Capability, scope); err != nil {
				failure(w, r, err)
				return
			}
		} else {
			allowed, err := authorizeList(ctx, authz, principal, store, school, scope)
			if err != nil {
				failure(w, r, err)
				return
			}
			if allowed != nil {
				ctx = context.WithValue(ctx, allowedModulesKey{}, allowed)
			}
		}
		if r.Method == http.MethodPut || r.Method == http.MethodPost {
			if err := validateWrite(w, r); err != nil {
				failure(w, r, err)
				return
			}
		}
		server.ServeHTTP(w, r.WithContext(context.WithValue(ctx, actorKey{}, principal.Key())))
	})
	routes := []transport.Route{
		{Method: http.MethodGet, Path: basePath + "/schema"},
		{Method: http.MethodGet, Path: basePath},
		{Method: http.MethodPut, Path: basePath + "/{key}"},
		{Method: http.MethodGet, Path: basePath + "/{key}/revisions"},
		{Method: http.MethodPost, Path: basePath + "/{key}/rollback"},
	}
	for i := range routes {
		// Like the admin adapter, this route performs its own live scoped
		// authorization. The host still checks module capability availability.
		routes[i].Module, routes[i].Capability, routes[i].Access, routes[i].Handler =
			"platform", policy.Capability, transport.Public, httpHandler
	}
	return routes
}

func requestSchool(r *http.Request) (string, error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", policy.ErrInvalid
	}
	revisions := strings.HasSuffix(r.URL.Path, "/revisions")
	for key, values := range q {
		if len(values) != 1 || values[0] == "" ||
			(key != "school_id" && (!revisions || (key != "limit" && key != "before_revision"))) {
			return "", policy.ErrInvalid
		}
	}
	school := q.Get("school_id")
	if school != "" && !policy.ValidSchool(school) {
		return "", policy.ErrInvalid
	}
	return school, nil
}

func validateWrite(w http.ResponseWriter, r *http.Request) error {
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if len(r.Header.Values("Idempotency-Key")) != 1 || err != nil || kind != "application/json" {
		return policy.ErrInvalid
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		return policy.ErrInvalid
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	var target any = new(sdk.UpdatePolicy)
	if r.Method == http.MethodPost {
		target = new(sdk.RollbackPolicy)
	}
	if decoder.Decode(target) != nil || decoder.Decode(new(any)) != io.EOF {
		return policy.ErrInvalid
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return nil
}

func invalid(w http.ResponseWriter, r *http.Request, _ error) { failure(w, r, policy.ErrInvalid) }

func failure(w http.ResponseWriter, r *http.Request, err error) {
	status, code := http.StatusServiceUnavailable, "unavailable"
	switch {
	case errors.Is(err, policy.ErrInvalid), errors.Is(err, admin.ErrInvalid):
		status, code = http.StatusBadRequest, "invalid_input"
	case errors.Is(err, admin.ErrUnauthenticated):
		status, code = http.StatusUnauthorized, "authentication_required"
	case errors.Is(err, admin.ErrForbidden):
		status, code = http.StatusForbidden, "permission_denied"
	case errors.Is(err, policy.ErrNotFound):
		status, code = http.StatusNotFound, "not_found"
	case errors.Is(err, policy.ErrConflict):
		status, code = http.StatusConflict, "conflict"
	}
	transport.WriteProblem(w, r, transport.ProblemDetails{Status: status, Code: code})
}

func authorizeList(ctx context.Context, authz Authorizer, principal account.Principal, store *policy.Store, school string, base admin.Scope) (map[string]bool, error) {
	if err := authz.Evaluate(ctx, principal, policy.Capability, base); err == nil {
		return nil, nil
	} else if !errors.Is(err, admin.ErrForbidden) {
		return nil, err
	}
	seen := make(map[string]bool)
	allowed := make(map[string]bool)
	for _, d := range store.Descriptors() {
		if (school != "" && d.Scope == policy.Global) || seen[d.Module] {
			continue
		}
		seen[d.Module] = true
		modScope := base
		modScope.Module = d.Module
		err := authz.Evaluate(ctx, principal, policy.Capability, modScope)
		if err == nil {
			allowed[d.Module] = true
			continue
		}
		if !errors.Is(err, admin.ErrForbidden) {
			return nil, err
		}
	}
	if len(allowed) == 0 {
		return nil, admin.ErrForbidden
	}
	return allowed, nil
}

func moduleAllowed(ctx context.Context, module string) bool {
	allowed, ok := ctx.Value(allowedModulesKey{}).(map[string]bool)
	return !ok || allowed[module]
}

func (h handler) ListPolicySchema(ctx context.Context, r sdk.ListPolicySchemaRequestObject) (sdk.ListPolicySchemaResponseObject, error) {
	school := orZero(r.Params.SchoolId)
	out := make(sdk.ListPolicySchema200JSONResponse, 0)
	for _, d := range h.store.Descriptors() {
		if (school != "" && d.Scope == policy.Global) || !moduleAllowed(ctx, d.Module) {
			continue
		}
		wire := sdk.Descriptor{Key: d.Key, Module: d.Module, Scope: sdk.DescriptorScope(d.Scope), ValueType: sdk.DescriptorValueType(d.ValueType),
			Unit: nonempty(d.Unit), Default: d.Default, Min: d.Min, Max: d.Max, TitleKey: d.TitleKey, DescriptionKey: d.DescriptionKey}
		if len(d.EnumValues) > 0 {
			wire.EnumValues = &d.EnumValues
		}
		out = append(out, wire)
	}
	return out, nil
}

func (h handler) ListPolicies(ctx context.Context, r sdk.ListPoliciesRequestObject) (sdk.ListPoliciesResponseObject, error) {
	school := orZero(r.Params.SchoolId)
	if school != "" && !policy.ValidSchool(school) {
		return nil, policy.ErrInvalid
	}
	out := make(sdk.ListPolicies200JSONResponse, 0)
	for _, d := range h.store.Descriptors() {
		if (school != "" && d.Scope == policy.Global) || !moduleAllowed(ctx, d.Module) {
			continue
		}
		v, err := h.store.Read(ctx, d.Key, school)
		if err != nil {
			return nil, err
		}
		out = append(out, policyValue(v))
	}
	return out, nil
}

func (h handler) UpdatePolicy(ctx context.Context, r sdk.UpdatePolicyRequestObject) (sdk.UpdatePolicyResponseObject, error) {
	if r.Body == nil || r.Body.ExpectedRevision == nil || r.Body.Value == nil {
		return nil, policy.ErrInvalid
	}
	v, err := h.store.Update(ctx, change(ctx, r.Key, r.Params.SchoolId, r.Params.IdempotencyKey, r.Body.Reason, *r.Body.ExpectedRevision), r.Body.Value)
	if err != nil {
		return nil, err
	}
	return sdk.UpdatePolicy200JSONResponse(policyValue(v)), nil
}

func (h handler) ListPolicyRevisions(ctx context.Context, r sdk.ListPolicyRevisionsRequestObject) (sdk.ListPolicyRevisionsResponseObject, error) {
	limit := 50
	if r.Params.Limit != nil {
		limit = *r.Params.Limit
	}
	rows, err := h.store.History(ctx, policy.Target{Key: r.Key, SchoolID: orZero(r.Params.SchoolId)}, orZero(r.Params.BeforeRevision), limit)
	if err != nil {
		return nil, err
	}
	out := make(sdk.ListPolicyRevisions200JSONResponse, 0, len(rows))
	for _, v := range rows {
		out = append(out, sdk.Revision{Revision: v.Revision, Value: v.Value, PreviousValue: v.PreviousValue,
			UpdatedBy: v.UpdatedBy, Reason: v.Reason, UpdatedAt: v.UpdatedAt})
	}
	return out, nil
}

func (h handler) RollbackPolicy(ctx context.Context, r sdk.RollbackPolicyRequestObject) (sdk.RollbackPolicyResponseObject, error) {
	if r.Body == nil || r.Body.ExpectedRevision == nil || r.Body.TargetRevision == nil {
		return nil, policy.ErrInvalid
	}
	v, err := h.store.Rollback(ctx, change(ctx, r.Key, r.Params.SchoolId, r.Params.IdempotencyKey, r.Body.Reason, *r.Body.ExpectedRevision), *r.Body.TargetRevision)
	if err != nil {
		return nil, err
	}
	return sdk.RollbackPolicy200JSONResponse(policyValue(v)), nil
}

func change(ctx context.Context, key string, school *string, idem, reason string, expected int64) policy.Change {
	actor, _ := ctx.Value(actorKey{}).(string)
	return policy.Change{Target: policy.Target{Key: key, SchoolID: orZero(school)}, Actor: actor,
		IdempotencyKey: idem, Reason: reason, ExpectedRevision: expected}
}

func policyValue(v policy.Current) sdk.Policy {
	return sdk.Policy{Key: v.Key, SchoolId: nonempty(v.SchoolID), Source: sdk.PolicySource(v.Source), Revision: v.Revision, Value: v.Value}
}

func nonempty(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

func orZero[T any](v *T) (zero T) {
	if v == nil {
		return zero
	}
	return *v
}
