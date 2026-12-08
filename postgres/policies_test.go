package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/StuHelper/stuhelper-platform/account"
	"github.com/StuHelper/stuhelper-platform/admin"
	"github.com/StuHelper/stuhelper-platform/eligibility"
	"github.com/StuHelper/stuhelper-platform/module"
	"github.com/StuHelper/stuhelper-platform/policy"
	policyhttp "github.com/StuHelper/stuhelper-platform/policy/httpapi"
	"github.com/StuHelper/stuhelper-platform/postgres"
	policysdk "github.com/StuHelper/stuhelper-platform/sdk/policy"
	"github.com/StuHelper/stuhelper-platform/transport"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/fx"
)

func policyRepo(t *testing.T, repo *postgres.Repository) postgres.PolicyRepository {
	t.Helper()
	var db, role string
	if err := repo.DB.QueryRow(`SELECT current_database(),current_user`).Scan(&db, &role); err != nil {
		t.Fatal(err)
	}
	dsn := os.Getenv("STUHELPER_PLATFORM_TEST_DSN") + " dbname=" + db + " user=" + role
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return postgres.PolicyRepository{Pool: pool}
}

func withSchoolPolicy(t *testing.T) *policy.Registry {
	t.Helper()
	registry := policy.NewPlatformRegistry()
	if err := registry.Register(policy.Descriptor{Key: "reviews.feature_enabled", Module: "reviews", Scope: policy.SchoolOverridable,
		ValueType: policy.Bool, Default: json.RawMessage("true"), TitleKey: "feature.title", DescriptionKey: "feature.description"}); err != nil {
		t.Fatal(err)
	}
	return registry
}

type policyAuth struct{}

func (policyAuth) Authenticate(r *http.Request) (account.Principal, error) {
	switch r.Header.Get("X-Test-Actor") {
	case "owner":
		return boss, nil
	case "member":
		return member, nil
	default:
		return account.Principal{}, transport.ErrUnauthenticated
	}
}

func TestPolicyAdminHTTPValidationAuthorizationAndRollback(t *testing.T) {
	authorization, repo := service(t)
	store := policy.NewStore(withSchoolPolicy(t), policyRepo(t, repo), time.Minute)
	mux := http.NewServeMux()
	for _, route := range policyhttp.NewRoutes(store, policyAuth{}, authorization) {
		mux.Handle(route.Method+" "+route.Path, route.Handler)
	}
	server := httptest.NewServer(mux)
	defer server.Close()
	const base = "/api/v1/platform/admin/policies"
	path := base + "/" + policy.EligibilityCacheTTLKey
	do := func(method, path, body, actor, key string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-Test-Actor", actor)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		if res.Code != status || res.Header().Get("Cache-Control") != "no-store" || res.Header().Get("X-Request-ID") == "" {
			t.Fatalf("%s %s: %d %s %s", method, path, res.Code, res.Header(), res.Body)
		}
		if status >= 400 && res.Header().Get("Content-Type") != "application/problem+json" {
			t.Fatalf("problem response: %s", res.Header())
		}
		return res
	}
	do("GET", base+"/schema", "", "", "", 401)
	do("GET", base+"/schema", "", "member", "", 403)
	client, err := policysdk.NewClientWithResponses(server.URL, policysdk.WithRequestEditorFn(func(_ context.Context, req *http.Request) error {
		req.Header.Set("X-Test-Actor", "owner")
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	schema, err := client.ListPolicySchemaWithResponse(t.Context(), nil)
	if err != nil || schema.JSON200 == nil || len(*schema.JSON200) != 3 {
		t.Fatal(schema, err)
	}

	role(t, authorization, "policy-maintainers", policy.Capability)
	schoolScope := admin.Scope{School: "school-a", Group: "*", Module: "*"}
	rev := grant(t, authorization, member, "policy-maintainers", "0", schoolScope)
	schoolSchema := do("GET", base+"/schema?school_id=school-a", "", "member", "", 200)
	if !strings.Contains(schoolSchema.Body.String(), `"reviews.feature_enabled"`) || strings.Contains(schoolSchema.Body.String(), policy.EligibilityCacheTTLKey) {
		t.Fatal(schoolSchema.Body.String())
	}
	do("GET", base+"/schema?school_id=school-b", "", "member", "", 403)
	do("GET", base+"?school_id=school-a", "", "member", "", 200)
	do("GET", base+"?school_id=school-b", "", "member", "", 403)
	do("GET", base, "", "member", "", 403)
	do("PUT", path, `{"expected_revision":0,"value":8,"reason":"调高读缓存"}`, "member", "scope", 403)
	replay := `{"expected_revision":0,"value":8,"reason":"调高读缓存"}`
	do("PUT", path, `{"expected_revision":0,"value":61,"reason":"调高读缓存"}`, "owner", "range", 400)
	do("PUT", path, `{"expected_revision":0,"value":8,"reason":" 理 由 "}`, "owner", "reason", 400)
	do("PUT", path, `{"value":8,"reason":"调高读缓存"}`, "owner", "missing", 400)
	do("PUT", path, replay, "owner", "", 400)
	w := do("PUT", path, replay, "owner", "write", 200)
	same := do("PUT", path, replay, "owner", "write", 200)
	if same.Body.String() != w.Body.String() || !strings.Contains(w.Body.String(), `"revision":1`) {
		t.Fatal(w.Body.String(), same.Body.String())
	}
	do("PUT", path, strings.Replace(replay, ":8", ":9", 1), "owner", "write", 409)
	do("PUT", path, replay, "owner", "stale", 409)
	rolled := do("POST", path+"/rollback", `{"expected_revision":1,"target_revision":0,"reason":"恢复默认值"}`, "owner", "rollback", 200)
	if !strings.Contains(rolled.Body.String(), `"value":5`) || !strings.Contains(rolled.Body.String(), `"revision":2`) {
		t.Fatal(rolled.Body.String())
	}
	history, err := client.ListPolicyRevisionsWithResponse(t.Context(), policy.EligibilityCacheTTLKey, &policysdk.ListPolicyRevisionsParams{})
	if err != nil || history.JSON200 == nil || len(*history.JSON200) != 2 || string((*history.JSON200)[0].PreviousValue) != "8" {
		t.Fatal(history, err)
	}
	var n int
	if err := repo.DB.QueryRow(`SELECT count(*) FROM platform.audit WHERE target=$1 AND (
		(action='policy.update' AND data->'previous_value'='5' AND data->'value'='8') OR
		(action='policy.rollback' AND data->'previous_value'='8' AND data->'value'='5'))`, policy.EligibilityCacheTTLKey).Scan(&n); err != nil || n != 2 {
		t.Fatal(n, err)
	}
	opsPage, err := authorization.Operations(t.Context(), boss, admin.Filter{Scope: admin.Global, Target: policy.EligibilityCacheTTLKey, Limit: 10})
	if err != nil || len(opsPage.MissingModules) != 0 || len(opsPage.Items) != 2 {
		t.Fatalf("operations audit list dropped platform policy records: page=%+v err=%v", opsPage, err)
	}
	rev2, err := authorization.Change(t.Context(), boss, member.Key(), "revoke-policy", admin.Mutation{
		RoleID: "policy-maintainers", Scope: schoolScope, ExpectedRevision: rev,
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	do("GET", base+"?school_id=school-a", "", "member", "", 403)

	// Module-scoped school admin can list/edit only their authorized module's school-overridable policies.
	modScope := admin.Scope{School: "school-a", Group: "*", Module: "reviews"}
	grant(t, authorization, member, "policy-maintainers", rev2.Revision, modScope)
	modSchema := do("GET", base+"/schema?school_id=school-a", "", "member", "", 200)
	if !strings.Contains(modSchema.Body.String(), `"reviews.feature_enabled"`) || strings.Contains(modSchema.Body.String(), policy.EligibilityCacheTTLKey) {
		t.Fatal(modSchema.Body.String())
	}
	modList := do("GET", base+"?school_id=school-a", "", "member", "", 200)
	if !strings.Contains(modList.Body.String(), `"reviews.feature_enabled"`) || strings.Contains(modList.Body.String(), policy.EligibilityCacheTTLKey) {
		t.Fatal(modList.Body.String())
	}
	do("PUT", base+"/reviews.feature_enabled?school_id=school-a", `{"expected_revision":0,"value":false,"reason":"模块范围调整"}`, "member", "mod-write", 200)
	do("PUT", path+"?school_id=school-a", `{"expected_revision":0,"value":6,"reason":"越权尝试"}`, "member", "mod-deny", 403)

	// Mounting through real transport.NewHandler returns RFC 9457 ProblemDetails on 503.
	reg, err := module.New([]module.Definition{{
		Descriptor: module.Descriptor{ID: "platform", Version: "development", API: 1, Capabilities: []string{policy.Capability}},
		Ready:      func(context.Context) error { return errors.New("synthetic down") },
	}}, []string{"platform"})
	if err != nil {
		t.Fatal(err)
	}
	fxApp := fx.New(fx.NopLogger, fx.Invoke(func(lc fx.Lifecycle) { reg.RegisterLifecycle(lc) }))
	if err := fxApp.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fxApp.Stop(context.Background()) }()
	routed, err := transport.NewHandler(reg, policyhttp.NewRoutes(store, policyAuth{}, authorization), policyAuth{}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	unavailableServer := httptest.NewServer(routed)
	defer unavailableServer.Close()
	uClient, err := policysdk.NewClientWithResponses(unavailableServer.URL, policysdk.WithRequestEditorFn(func(_ context.Context, req *http.Request) error {
		req.Header.Set("X-Test-Actor", "owner")
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	uRes, err := uClient.ListPolicySchemaWithResponse(t.Context(), nil)
	if err != nil || uRes.StatusCode() != 503 || uRes.ApplicationproblemJSON503 == nil || uRes.ApplicationproblemJSON503.Code != "module_unavailable" {
		t.Fatalf("expected RFC 9457 503 problem, got res=%+v err=%v", uRes, err)
	}
}

type trackedPolicyListener struct {
	postgres.PolicyRepository
	ready   chan struct{}
	updates chan string
}

func (l trackedPolicyListener) Listen(ctx context.Context, notify func(string)) error {
	return l.PolicyRepository.Listen(ctx, func(key string) {
		notify(key)
		if key == "" {
			select {
			case <-l.ready:
			default:
				close(l.ready)
			}
			return
		}
		l.updates <- key
	})
}

func TestPolicyTransactionsConcurrencyAndNotify(t *testing.T) {
	repo, owner := setup(t)
	repository := policyRepo(t, repo)
	registry := withSchoolPolicy(t)
	a := policy.NewStore(registry, repository, time.Minute)
	watch := trackedPolicyListener{PolicyRepository: repository, ready: make(chan struct{}), updates: make(chan string, 10)}
	b := policy.NewStore(registry, watch, time.Minute)
	watchCtx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); _ = b.RunInvalidation(watchCtx) }()
	defer func() { cancel(); <-done }()
	select {
	case <-watch.ready:
	case <-time.After(3 * time.Second):
		t.Fatal("LISTEN did not become ready")
	}

	key := "reviews.feature_enabled"
	read := func(store *policy.Store, school, source, value string, revision int64) {
		t.Helper()
		v, err := store.Read(t.Context(), key, school)
		if err != nil || v.Source != source || string(v.Value) != value || v.Revision != revision {
			t.Fatalf("%s: %+v %s %v", school, v, v.Value, err)
		}
	}
	read(b, "school-a", "default", "true", 0)
	waitChange := func() {
		t.Helper()
		select {
		case k := <-watch.updates:
			if k != key {
				t.Fatal(k)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("no policy invalidation after commit")
		}
	}

	in := policy.Change{Target: policy.Target{Key: key}, Actor: boss.Key(), IdempotencyKey: "global", Reason: "synthetic change"}
	if _, err := a.Update(t.Context(), in, json.RawMessage("false")); err != nil {
		t.Fatal(err)
	}
	waitChange()
	read(b, "school-a", "global", "false", 0)
	read(a, "", "global", "false", 1)

	in.SchoolID, in.IdempotencyKey = "school-a", "school"
	result := make(chan error, 2)
	var workers sync.WaitGroup
	for i := range 2 {
		change := in
		change.IdempotencyKey += fmt.Sprint(i)
		workers.Go(func() {
			_, err := a.Update(t.Context(), change, json.RawMessage("true"))
			result <- err
		})
	}
	workers.Wait()
	first, second := <-result, <-result
	if !(first == nil && errors.Is(second, policy.ErrConflict) || second == nil && errors.Is(first, policy.ErrConflict)) {
		t.Fatal(first, second)
	}
	waitChange()
	read(b, "school-a", "school", "true", 1)
	read(b, "school-b", "global", "false", 0)

	if _, err := owner.Exec(`ALTER TABLE platform.audit ADD CONSTRAINT reject_policy_test CHECK (reason <> 'reject synthetic')`); err != nil {
		t.Fatal(err)
	}
	in.ExpectedRevision, in.IdempotencyKey, in.Reason = 1, "audit-failure", "reject synthetic"
	if _, err := a.Update(t.Context(), in, json.RawMessage("false")); !errors.Is(err, policy.ErrUnavailable) {
		t.Fatal("audit failure did not fail the transaction", err)
	}
	read(a, "school-a", "school", "true", 1)
	history, err := a.History(t.Context(), in.Target, 0, 10)
	if err != nil || len(history) != 1 || string(history[0].PreviousValue) != "false" {
		t.Fatal(history, err)
	}
	var outboxCommitted int
	if err := repo.DB.QueryRow(`SELECT count(*) FROM platform.outbox_events WHERE topic='platform.policy.changed'`).Scan(&outboxCommitted); err != nil || outboxCommitted != 2 {
		t.Fatalf("expected 2 committed policy outbox events, got %d err=%v", outboxCommitted, err)
	}
	var receipts int
	if err := repo.DB.QueryRow(`SELECT count(*) FROM platform.policy_requests WHERE request_key='audit-failure'`).Scan(&receipts); err != nil || receipts != 0 {
		t.Fatal(receipts, err)
	}
	var outboxAfterRollback int
	if err := repo.DB.QueryRow(`SELECT count(*) FROM platform.outbox_events WHERE topic='platform.policy.changed'`).Scan(&outboxAfterRollback); err != nil || outboxAfterRollback != 2 {
		t.Fatalf("rolled-back policy change persisted outbox event: %d err=%v", outboxAfterRollback, err)
	}
	select {
	case k := <-watch.updates:
		t.Fatalf("rolled-back change notified %s", k)
	case <-time.After(80 * time.Millisecond):
	}
}

func TestPolicyMigrationAndRuntimePrivileges(t *testing.T) {
	repo, owner := setup(t)
	var role string
	if err := repo.DB.QueryRow(`SELECT current_user`).Scan(&role); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		"REVOKE INSERT ON platform.policy_requests FROM " + role,
		"REVOKE DELETE ON platform.policy_requests FROM " + role,
		"GRANT UPDATE ON platform.system_policy_revisions TO " + role,
		"GRANT UPDATE (value_json) ON platform.system_policy_revisions TO " + role,
		"GRANT UPDATE (digest) ON platform.policy_requests TO " + role,
	} {
		if _, err := owner.Exec(query); err != nil {
			t.Fatal(err)
		}
		if err := repo.CheckRuntime(t.Context()); !errors.Is(err, eligibility.ErrUnavailable) {
			t.Fatalf("runtime accepted %s: %v", query, err)
		}
		switch {
		case strings.HasPrefix(query, "REVOKE INSERT"):
			_, _ = owner.Exec("GRANT INSERT ON platform.policy_requests TO " + role)
		case strings.HasPrefix(query, "REVOKE DELETE"):
			_, _ = owner.Exec("GRANT DELETE ON platform.policy_requests TO " + role)
		case strings.Contains(query, "system_policy_revisions"):
			_, _ = owner.Exec("REVOKE UPDATE ON platform.system_policy_revisions FROM " + role)
		default:
			_, _ = owner.Exec("REVOKE UPDATE ON platform.policy_requests FROM " + role)
		}
	}
	if _, err := owner.Exec(`INSERT INTO platform.policy_requests(actor,request_key,digest,result,created_at) VALUES('a','old','d','{}',now()-interval '25 hours')`); err != nil {
		t.Fatal(err)
	}
	if removed, err := repo.Cleanup(t.Context(), time.Now()); err != nil || removed != 1 {
		t.Fatalf("cleanup policy_requests: removed=%d err=%v", removed, err)
	}
	if _, err := owner.Exec(`DELETE FROM platform.schema_migrations WHERE version=10;
		DROP TABLE platform.system_policies,platform.system_policy_revisions,platform.policy_requests,platform.outbox_events,platform.inbox_receipts,platform.inbox_revisions;
		INSERT INTO platform.ops_alert_policy_revisions(revision,cooldown_seconds) VALUES (42,100)`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := postgres.Migrate(t.Context(), owner); err != nil {
			t.Fatal(err)
		}
	}
	var existing, version int
	if err := owner.QueryRow(`SELECT cooldown_seconds,(SELECT max(version) FROM platform.schema_migrations)
		FROM platform.ops_alert_policy_revisions WHERE revision=42`).Scan(&existing, &version); err != nil || version != 10 || existing != 100 {
		t.Fatal(existing, version, err)
	}
}

type countedRules struct {
	eligibility.Repository
	calls int
}

func (r *countedRules) Effective(ctx context.Context, action, school string) (eligibility.Rule, error) {
	r.calls++
	return r.Repository.Effective(ctx, action, school)
}

func TestEligibilityUsesLivePolicyCacheSettings(t *testing.T) {
	repo, _ := setup(t)
	policies := policy.NewStore(policy.NewPlatformRegistry(), policyRepo(t, repo), time.Minute)
	clock := time.Now()
	source := &countedRules{Repository: repo}
	rules := &eligibility.CachedRules{Repo: source, Now: func() time.Time { return clock }, Policies: policies}
	read := func(school string) {
		t.Helper()
		if _, err := rules.Effective(t.Context(), "resources.upload", school); err != nil {
			t.Fatal(err)
		}
	}
	read("buaa")
	clock = clock.Add(2 * time.Second)
	read("buaa")
	if source.calls != 1 {
		t.Fatal("default TTL not used", source.calls)
	}
	for key, v := range map[string]string{policy.EligibilityCacheTTLKey: "1", policy.EligibilityCacheMaxEntriesKey: "256"} {
		if _, err := policies.Update(t.Context(), policy.Change{Target: policy.Target{Key: key}, Actor: boss.Key(),
			IdempotencyKey: key, Reason: "synthetic change"}, json.RawMessage(v)); err != nil {
			t.Fatal(err)
		}
	}
	read("buaa")
	clock = clock.Add(time.Second)
	read("buaa")
	if source.calls != 3 {
		t.Fatal("new TTL not used", source.calls)
	}
	for i := range 256 {
		read(fmt.Sprintf("synthetic-%d", i))
	}
	read("buaa")
	if source.calls != 260 {
		t.Fatal("new capacity did not evict the oldest rule", source.calls)
	}
}

func TestPolicyLargeIntArraySurvivesJSONBExpansion(t *testing.T) {
	repo, _ := setup(t)
	reg := policy.NewRegistry()
	minVal, maxVal := int64(0), int64(9)
	if err := reg.Register(policy.Descriptor{
		Key: "reviews.weights", Module: "reviews", Scope: policy.Global, ValueType: policy.IntArray,
		Default: json.RawMessage("[1]"), Min: &minVal, Max: &maxVal,
		TitleKey: "weights.title", DescriptionKey: "weights.desc",
	}); err != nil {
		t.Fatal(err)
	}
	store := policy.NewStore(reg, policyRepo(t, repo), time.Minute)
	// 12,000 single-digit elements = 24,001 bytes compact (< 32 KiB), ~36,000 bytes in PG jsonb text output (> 32 KiB).
	nums := make([]int, 12000)
	for i := range nums {
		nums[i] = 1
	}
	payload, err := json.Marshal(nums)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(t.Context(), policy.Change{
		Target: policy.Target{Key: "reviews.weights"}, Actor: boss.Key(), IdempotencyKey: "big-array-1", Reason: "边界往返验证",
	}, payload); err != nil {
		t.Fatal(err)
	}
	store.Invalidate("reviews.weights")
	cur, err := store.Read(t.Context(), "reviews.weights", "")
	if err != nil || cur.Revision != 1 || len(cur.Value) != len(payload) {
		t.Fatalf("read back after jsonb expansion failed: rev=%d len=%d err=%v", cur.Revision, len(cur.Value), err)
	}
	if _, err := store.Update(t.Context(), policy.Change{
		Target: policy.Target{Key: "reviews.weights"}, Actor: boss.Key(), IdempotencyKey: "big-array-2", Reason: "二次更新验证", ExpectedRevision: 1,
	}, json.RawMessage("[1,2]")); err != nil {
		t.Fatal(err)
	}
}
