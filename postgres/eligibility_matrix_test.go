package postgres_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	e "github.com/StuHelper/stuhelper-platform/eligibility"
	"github.com/StuHelper/stuhelper-platform/eligibility/httpapi"
	sdk "github.com/StuHelper/stuhelper-platform/sdk"
)

func TestInheritedEligibilityVersionTracksOnlyItsGlobalAction(t *testing.T) {
	repo, owner := setup(t)
	svc := e.Service{Repo: repo}
	const school, action = "buaa", "resources.upload"
	read := func(scope, action string) e.Rule {
		t.Helper()
		rule, err := svc.Get(t.Context(), scope, action)
		if err != nil {
			t.Fatal(err)
		}
		return rule
	}
	setGlobal := func(key, action string, conditions []e.Condition) {
		t.Helper()
		change := e.Change{ExpectedVersion: read("*", action).Version, Conditions: conditions}
		if _, err := svc.Set(t.Context(), "admin", key, "*", action, change); err != nil {
			t.Fatal(err)
		}
	}
	matrix, err := svc.GetSchool(t.Context(), school)
	if err != nil {
		t.Fatal(err)
	}
	inherited := matrix.Rules[action]
	otherSchool := read("other-u", action)
	setGlobal("global-unrelated", "content.enter", []e.Condition{e.Phone})
	if got := read(school, action).Version; got != inherited.Version {
		t.Fatalf("unrelated baseline action changed this rule version from %s to %s", inherited.Version, got)
	}

	setGlobal("global-upload", action, []e.Condition{e.Campus, e.Phone, e.Identity})
	change := e.Change{ExpectedVersion: inherited.Version, Conditions: []e.Condition{e.Phone}}
	if _, err := svc.Set(t.Context(), "admin", "stale-school", school, action, change); !errors.Is(err, e.ErrConflict) {
		t.Fatalf("accepted stale school override after global action changed: %v", err)
	}
	current := read(school, action)
	if current.Source != e.SourceGlobal || current.Version == inherited.Version {
		t.Fatalf("failed write changed the rule or preserved stale version: %+v", current)
	}
	if other := read("other-u", action); other.Version == otherSchool.Version || other.Source != e.SourceGlobal {
		t.Fatalf("other school did not pick up new global baseline: %+v", other)
	}
	change.ExpectedVersion = current.Version
	override, err := svc.Set(t.Context(), "admin", "fresh-school", school, action, change)
	if err != nil || override.Source != e.SourceSchoolOverride {
		t.Fatalf("current school override failed: %+v, %v", override, err)
	}
	setGlobal("global-upload-second", action, []e.Condition{e.Campus})
	otherCurrent := read("other-u", action)
	reset := e.Reset{ExpectedVersion: override.Version, Reason: "restore current baseline"}
	if _, err := svc.Reset(t.Context(), "admin", "stale-reset", school, action, reset); !errors.Is(err, e.ErrConflict) {
		t.Fatalf("accepted reset after the global action changed: %v", err)
	}
	if retained := read(school, action); retained.Source != e.SourceSchoolOverride || !slices.Equal(retained.Conditions, []e.Condition{e.Phone}) {
		t.Fatalf("stale reset changed the school override: %+v", retained)
	}
	reset.ExpectedVersion = read(school, action).Version
	restored, err := svc.Reset(t.Context(), "admin", "fresh-reset", school, action, reset)
	if err != nil || restored.Source != e.SourceGlobal || !slices.Equal(restored.Conditions, []e.Condition{e.Campus}) {
		t.Fatalf("current reset did not restore the baseline: %+v, %v", restored, err)
	}
	// The school's reset is independent of the other school's current effective version.
	if got := read("other-u", action); got.Version != otherCurrent.Version {
		t.Fatalf("reset changed another school's revision: %+v", got)
	}
	var changed int
	if err := owner.QueryRow(`SELECT count(*) FROM platform.audit WHERE school='buaa'`).Scan(&changed); err != nil || changed != 2 {
		t.Fatalf("expected only the successful school set and reset in the audit, got %d, %v", changed, err)
	}
}

func TestEligibilitySchoolMatrixOverrideResetAndPerSchoolRevisions(t *testing.T) {
	repo, owner := setup(t)
	cached := &e.CachedRules{Repo: repo}
	svc := e.Service{Repo: cached}

	mux := http.NewServeMux()
	httpapi.Handler{
		Service:      svc,
		Authenticate: func(*http.Request) (string, error) { return "admin:buaa", nil },
		Authorize:    func(context.Context, string, string) error { return nil },
	}.Register(mux)
	server := httptest.NewServer(mux)
	defer server.Close()

	client, err := sdk.NewClientWithResponses(server.URL)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Initial whole-school matrix returns all 15 actions with initial_default source.
	matrix, err := client.GetSchoolEligibilityWithResponse(ctx, "buaa")
	if err != nil || matrix.JSON200 == nil || matrix.JSON200.School != "buaa" || matrix.JSON200.Version != "1" || len(matrix.JSON200.Rules) != 15 {
		t.Fatalf("unexpected initial school matrix: %+v, err=%v", matrix, err)
	}
	uploadInitial := matrix.JSON200.Rules["resources.upload"]
	if uploadInitial.Source == nil || *uploadInitial.Source != sdk.InitialDefault {
		t.Fatalf("expected initial_default source, got %+v", uploadInitial)
	}
	if uploadInitial.SupportedConditions == nil || len(*uploadInitial.SupportedConditions) != 4 {
		t.Fatalf("unexpected supported_conditions for resources.upload: %+v", uploadInitial.SupportedConditions)
	}
	courseInitial := matrix.JSON200.Rules["publish_course"]
	if courseInitial.SupportedConditions == nil || len(*courseInitial.SupportedConditions) != 4 {
		t.Fatalf("unexpected supported_conditions for publish_course: %+v", courseInitial.SupportedConditions)
	}

	// Unsupported condition course_enrollment on non-course action is rejected with 400.
	badReason := "invalid enrollment condition"
	badPut, err := client.SetEligibilityRuleWithResponse(ctx, "buaa", sdk.ResourcesUpload, &sdk.SetEligibilityRuleParams{IdempotencyKey: "bad-cond"}, sdk.Change{
		ExpectedVersion: uploadInitial.Version,
		Conditions:      []sdk.ChangeConditions{sdk.ChangeConditions("course_enrollment")},
		Reason:          &badReason,
	})
	if err != nil || badPut.StatusCode() != 400 {
		t.Fatalf("expected 400 for unsupported condition, got %+v, err=%v", badPut, err)
	}

	// 2. Global "*" update changes inherited schools to source="global" without bumping school-specific revision.
	globalReason := "tighten global upload with real-name verification"
	globalPut, err := client.SetEligibilityRuleWithResponse(ctx, "*", sdk.ResourcesUpload, &sdk.SetEligibilityRuleParams{IdempotencyKey: "global-upload-1"}, sdk.Change{
		ExpectedVersion: "1",
		Conditions:      []sdk.ChangeConditions{sdk.ChangeConditionsCampusEligibility, sdk.ChangeConditionsPhoneBound, sdk.ChangeConditionsIdentityVerified},
		Reason:          &globalReason,
	})
	if err != nil || globalPut.JSON200 == nil || globalPut.JSON200.Version != "2" {
		t.Fatalf("global PUT failed: %+v, err=%v", globalPut, err)
	}

	inherited, err := client.GetEligibilityRuleWithResponse(ctx, "buaa", sdk.ResourcesUpload)
	if err != nil || inherited.JSON200 == nil || *inherited.JSON200.Source != sdk.Global || len(inherited.JSON200.Conditions) != 3 {
		t.Fatalf("buaa did not inherit global update: %+v, err=%v", inherited, err)
	}
	stalePut, err := client.SetEligibilityRuleWithResponse(ctx, "buaa", sdk.ResourcesUpload, &sdk.SetEligibilityRuleParams{IdempotencyKey: "buaa-stale"}, sdk.Change{
		ExpectedVersion: uploadInitial.Version,
		Conditions:      []sdk.ChangeConditions{sdk.ChangeConditionsCampusEligibility},
	})
	if err != nil || stalePut.StatusCode() != http.StatusConflict {
		t.Fatalf("stale matrix revision should return 409: %+v, err=%v", stalePut, err)
	}

	// 3. Per-school revision isolation: editing buaa does not cause 409 conflict for tsinghua.
	tsinghuaBefore, err := client.GetSchoolEligibilityWithResponse(ctx, "tsinghua")
	if err != nil || tsinghuaBefore.JSON200 == nil || tsinghuaBefore.JSON200.Version != "1" {
		t.Fatalf("unexpected tsinghua initial matrix: %+v, err=%v", tsinghuaBefore, err)
	}

	buaaReason := "buaa override relaxes identity_verified temporarily"
	buaaPut, err := client.SetEligibilityRuleWithResponse(ctx, "buaa", sdk.ResourcesUpload, &sdk.SetEligibilityRuleParams{IdempotencyKey: "buaa-upload-1"}, sdk.Change{
		ExpectedVersion: inherited.JSON200.Version,
		Conditions:      []sdk.ChangeConditions{sdk.ChangeConditionsCampusEligibility},
		Reason:          &buaaReason,
	})
	if err != nil || buaaPut.JSON200 == nil || buaaPut.JSON200.Version == inherited.JSON200.Version || *buaaPut.JSON200.Source != sdk.SchoolOverride {
		t.Fatalf("buaa override failed: %+v, err=%v", buaaPut, err)
	}
	// global_conditions remains 3 items so buaa administrator can compare differences.
	if buaaPut.JSON200.GlobalConditions == nil || len(*buaaPut.JSON200.GlobalConditions) != 3 {
		t.Fatalf("expected 3 global_conditions on override response, got %+v", buaaPut.JSON200.GlobalConditions)
	}

	// The earlier action version remains current in Tsinghua.
	tsinghuaReason := "tsinghua independent purchase rule"
	tsinghuaPurchase := tsinghuaBefore.JSON200.Rules["resources.purchase"]
	tsinghuaPut, err := client.SetEligibilityRuleWithResponse(ctx, "tsinghua", sdk.ResourcesPurchase, &sdk.SetEligibilityRuleParams{IdempotencyKey: "tsinghua-purchase-1"}, sdk.Change{
		ExpectedVersion: tsinghuaPurchase.Version,
		Conditions:      []sdk.ChangeConditions{sdk.ChangeConditionsCampusEligibility, sdk.ChangeConditionsPhoneBound},
		Reason:          &tsinghuaReason,
	})
	if err != nil || tsinghuaPut.JSON200 == nil || tsinghuaPut.JSON200.Version == tsinghuaPurchase.Version {
		t.Fatalf("cross-school edit caused conflict: %+v, err=%v", tsinghuaPut, err)
	}

	// 4. DELETE school override restores inheritance from global "*" and records audit reason.
	forbidGlobalDel, err := client.ResetEligibilityRuleWithResponse(ctx, "*", sdk.ResourcesUpload, &sdk.ResetEligibilityRuleParams{IdempotencyKey: "del-star"}, sdk.Reset{
		ExpectedVersion: "2",
		Reason:          "cannot delete global",
	})
	if err != nil || forbidGlobalDel.StatusCode() != 400 {
		t.Fatalf("expected 400 deleting global *, got %+v, err=%v", forbidGlobalDel, err)
	}

	// Deleting an action with no school override returns 409.
	noOverride, err := client.GetEligibilityRuleWithResponse(ctx, "buaa", sdk.ReplyTeacher)
	if err != nil || noOverride.JSON200 == nil {
		t.Fatalf("expected initial default teacher reply rule: %+v, err=%v", noOverride, err)
	}
	noOverrideDel, err := client.ResetEligibilityRuleWithResponse(ctx, "buaa", sdk.ReplyTeacher, &sdk.ResetEligibilityRuleParams{IdempotencyKey: "del-absent"}, sdk.Reset{
		ExpectedVersion: noOverride.JSON200.Version,
		Reason:          "no override present",
	})
	if err != nil || noOverrideDel.StatusCode() != 409 {
		t.Fatalf("expected 409 deleting non-overridden action, got %+v, err=%v", noOverrideDel, err)
	}

	resetReason := "restore buaa upload rule to global baseline"
	resetResp, err := client.ResetEligibilityRuleWithResponse(ctx, "buaa", sdk.ResourcesUpload, &sdk.ResetEligibilityRuleParams{IdempotencyKey: "buaa-reset-1"}, sdk.Reset{
		ExpectedVersion: buaaPut.JSON200.Version,
		Reason:          resetReason,
	})
	if err != nil || resetResp.JSON200 == nil || resetResp.JSON200.Version == buaaPut.JSON200.Version || *resetResp.JSON200.Source != sdk.Global || len(resetResp.JSON200.Conditions) != 3 {
		t.Fatalf("reset school override failed: %+v, err=%v", resetResp, err)
	}

	// Replay with identical Idempotency-Key returns same restored Rule without extra audit rows.
	replayReset, err := client.ResetEligibilityRuleWithResponse(ctx, "buaa", sdk.ResourcesUpload, &sdk.ResetEligibilityRuleParams{IdempotencyKey: "buaa-reset-1"}, sdk.Reset{
		ExpectedVersion: buaaPut.JSON200.Version,
		Reason:          resetReason,
	})
	if err != nil || replayReset.JSON200 == nil || replayReset.JSON200.Version != resetResp.JSON200.Version {
		t.Fatalf("reset replay failed: %+v, err=%v", replayReset, err)
	}

	// CachedRules immediately reflects the reset on subsequent reads.
	effectiveAfterReset, err := cached.Effective(ctx, "resources.upload", "buaa")
	if err != nil || effectiveAfterReset.Source != e.SourceGlobal || !slices.Equal(effectiveAfterReset.Conditions, []e.Condition{e.Campus, e.Phone, e.Identity}) {
		t.Fatalf("cache did not invalidate on reset: %+v, err=%v", effectiveAfterReset, err)
	}

	// Verify platform.audit stored reasons for both set and reset.
	var storedSetReason, storedResetReason string
	if err = owner.QueryRow(`SELECT reason FROM platform.audit WHERE action='eligibility.set' AND target='buaa:resources.upload'`).Scan(&storedSetReason); err != nil || storedSetReason != buaaReason {
		t.Fatalf("unexpected set audit reason: %q, err=%v", storedSetReason, err)
	}
	if err = owner.QueryRow(`SELECT reason FROM platform.audit WHERE action='eligibility.reset' AND target='buaa:resources.upload'`).Scan(&storedResetReason); err != nil || storedResetReason != resetReason {
		t.Fatalf("unexpected reset audit reason: %q, err=%v", storedResetReason, err)
	}
}
