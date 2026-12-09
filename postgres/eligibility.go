package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"time"

	e "github.com/StuHelper/stuhelper-platform/eligibility"
	"github.com/StuHelper/stuhelper-platform/postgres/internal/db"
	"github.com/jackc/pgx/v5"
)

type storedEligibilityRule struct {
	revision   int64
	conditions []byte
}

func eligibilityVersion(school string, schoolRev, baselineRev int64) string {
	version := strconv.FormatInt(schoolRev, 10)
	if school == "*" {
		return version
	}
	return version + ":" + strconv.FormatInt(baselineRev, 10)
}

func buildEffectiveRule(action, school string, schoolRev int64, baseline storedEligibilityRule, schoolRaw []byte) (e.Rule, error) {
	base, err := (e.Defaults{}).Effective(context.Background(), action, school)
	if err != nil {
		return e.Rule{}, err
	}
	globalConditions := slices.Clone(base.Conditions)
	if baseline.conditions != nil {
		if json.Unmarshal(baseline.conditions, &globalConditions) != nil {
			return e.Rule{}, e.ErrUnavailable
		}
		if globalConditions == nil {
			globalConditions = []e.Condition{}
		}
	}
	rule := e.Rule{
		Version:             eligibilityVersion(school, schoolRev, baseline.revision),
		Conditions:          slices.Clone(base.Conditions),
		Source:              e.SourceInitialDefault,
		GlobalConditions:    globalConditions,
		SupportedConditions: base.SupportedConditions,
	}
	if school != "*" && schoolRaw != nil {
		if json.Unmarshal(schoolRaw, &rule.Conditions) != nil {
			return e.Rule{}, e.ErrUnavailable
		}
		if rule.Conditions == nil {
			rule.Conditions = []e.Condition{}
		}
		rule.Source = e.SourceSchoolOverride
	} else if baseline.conditions != nil {
		rule.Conditions = slices.Clone(globalConditions)
		rule.Source = e.SourceGlobal
	}
	if e.ValidateAction(action, rule) != nil {
		return e.Rule{}, e.ErrUnavailable
	}
	return rule, nil
}

func (r *Repository) Effective(ctx context.Context, action, school string) (e.Rule, error) {
	if !e.ValidSchool(school) || !e.ValidAction(action) {
		return e.Rule{}, e.ErrRule
	}
	if r == nil || r.Pool == nil {
		return e.Rule{}, e.ErrUnavailable
	}
	call, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	row, err := db.New(r.Pool).EffectiveEligibilityRow(call, db.EffectiveEligibilityRowParams{
		School: school,
		Action: action,
	})
	if err != nil {
		return e.Rule{}, unavailable(err)
	}
	baseline := storedEligibilityRule{revision: row.BaselineRevision, conditions: row.BaselineConditions}
	return buildEffectiveRule(action, school, row.SchoolRevision, baseline, row.OverrideConditions)
}

func (r *Repository) SchoolRules(ctx context.Context, school string) (e.Configuration, error) {
	if !e.ValidSchool(school) {
		return e.Configuration{}, e.ErrRule
	}
	if r == nil || r.Pool == nil {
		return e.Configuration{}, e.ErrUnavailable
	}
	call, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out := e.Configuration{School: school, Rules: map[string]e.Rule{}}
	tx, err := r.Pool.BeginTx(call, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return out, unavailable(err)
	}
	defer tx.Rollback(context.Background())

	q := db.New(tx)
	schoolRev, err := q.SchoolEligibilityRevision(call, school)
	if err != nil {
		return out, unavailable(err)
	}
	rows, err := q.ListEligibilityRulesForSchool(call, school)
	if err != nil {
		return out, unavailable(err)
	}
	globalByAction := map[string]storedEligibilityRule{}
	schoolByAction := map[string][]byte{}
	for _, row := range rows {
		if row.School == "*" {
			globalByAction[row.Action] = storedEligibilityRule{revision: row.Revision, conditions: row.Conditions}
		} else if row.School == school {
			schoolByAction[row.Action] = row.Conditions
		}
	}
	out.Version = strconv.FormatInt(schoolRev, 10)
	for _, action := range e.Actions() {
		rule, buildErr := buildEffectiveRule(action, school, schoolRev, globalByAction[action], schoolByAction[action])
		if buildErr != nil {
			return out, buildErr
		}
		out.Rules[action] = rule
	}
	if err = tx.Commit(call); err != nil {
		return out, unavailable(err)
	}
	return out, nil
}

func checkReplay(ctx context.Context, q *db.Queries, actor, key, digest string, now time.Time) (e.Rule, bool, error) {
	row, err := q.GetEligibilityReplay(ctx, db.GetEligibilityReplayParams{Actor: actor, Key: key})
	if err == nil && now.Before(row.CreatedAt.Time.Add(24*time.Hour)) {
		if row.Digest != digest {
			return e.Rule{}, false, e.ErrConflict
		}
		var out e.Rule
		if json.Unmarshal(row.Result, &out) != nil {
			return e.Rule{}, false, e.ErrUnavailable
		}
		return out, true, nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return e.Rule{}, false, unavailable(err)
	}
	return e.Rule{}, false, nil
}

func lockSchoolRevision(ctx context.Context, q *db.Queries, school string) (int64, error) {
	configRev, err := q.ConfigRevision(ctx)
	if err != nil || configRev < 1 {
		if err != nil {
			return 0, unavailable(err)
		}
		return 0, e.ErrUnavailable
	}
	if err := q.EnsureEligibilityRevision(ctx, school); err != nil {
		return 0, unavailable(err)
	}
	revision, err := q.LockEligibilityRevision(ctx, school)
	if err != nil {
		return 0, unavailable(err)
	}
	return revision, nil
}

func lockGlobalEligibilityRule(ctx context.Context, q *db.Queries, action string) (storedEligibilityRule, error) {
	// Global writes take an exclusive lock on this row. Holding a shared lock
	// through the school commit also covers actions with no stored global rule.
	if _, err := q.LockGlobalEligibilityRevisionShare(ctx); err != nil {
		return storedEligibilityRule{}, unavailable(err)
	}
	row, err := q.GetGlobalEligibilityRule(ctx, action)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return storedEligibilityRule{}, unavailable(err)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return storedEligibilityRule{}, nil
	}
	return storedEligibilityRule{revision: row.Revision, conditions: row.Conditions}, nil
}

func (r *Repository) Apply(ctx context.Context, in e.Update) (e.Rule, error) {
	if r == nil || r.Pool == nil {
		return e.Rule{}, e.ErrUnavailable
	}
	call, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out := e.Rule{}
	tx, err := r.Pool.Begin(call)
	if err != nil {
		return out, unavailable(err)
	}
	defer tx.Rollback(context.Background())

	q := db.New(tx)
	if err := q.LockEligibilityRequest(call, in.Actor+":"+in.Key); err != nil {
		return out, unavailable(err)
	}
	b, _ := json.Marshal([]any{in.School, in.Action, in.Change})
	hash := sha256.Sum256(b)
	digest := hex.EncodeToString(hash[:])
	if cached, hit, replayErr := checkReplay(call, q, in.Actor, in.Key, digest, in.At); replayErr != nil || hit {
		return cached, replayErr
	}
	revision, err := lockSchoolRevision(call, q, in.School)
	if err != nil {
		return out, err
	}
	conditions, _ := json.Marshal(in.Change.Conditions)
	var baseline storedEligibilityRule
	var schoolRaw []byte
	if in.School == "*" {
		baseline = storedEligibilityRule{revision: revision + 1, conditions: conditions}
	} else {
		baseline, err = lockGlobalEligibilityRule(call, q, in.Action)
		if err != nil {
			return out, err
		}
		schoolRaw = conditions
	}
	if eligibilityVersion(in.School, revision, baseline.revision) != in.Change.ExpectedVersion {
		return out, e.ErrConflict
	}
	out, err = buildEffectiveRule(in.Action, in.School, revision+1, baseline, schoolRaw)
	if err != nil {
		return e.Rule{}, err
	}
	result, _ := json.Marshal(out)
	at := pgTimestamptz(in.At)
	if err := q.DeleteEligibilityRequest(call, db.DeleteEligibilityRequestParams{Actor: in.Actor, Key: in.Key}); err != nil {
		return e.Rule{}, unavailable(err)
	}
	if err := q.BumpEligibilityRevision(call, in.School); err != nil {
		return e.Rule{}, unavailable(err)
	}
	if err := q.UpsertEligibilityRule(call, db.UpsertEligibilityRuleParams{
		School:     in.School,
		Action:     in.Action,
		Conditions: conditions,
		Revision:   revision + 1,
	}); err != nil {
		return e.Rule{}, unavailable(err)
	}
	if err := q.InsertEligibilityRequest(call, db.InsertEligibilityRequestParams{
		Actor:     in.Actor,
		Key:       in.Key,
		Digest:    digest,
		Result:    result,
		CreatedAt: at,
	}); err != nil {
		return e.Rule{}, unavailable(err)
	}
	if err := q.InsertEligibilityAudit(call, db.InsertEligibilityAuditParams{
		Actor:     in.Actor,
		Action:    "eligibility.set",
		Target:    in.School + ":" + in.Action,
		Data:      result,
		CreatedAt: at,
		School:    in.School,
	}); err != nil {
		return e.Rule{}, unavailable(err)
	}
	if in.School == "*" {
		if err := q.BumpConfigRevision(call); err != nil {
			return e.Rule{}, unavailable(err)
		}
	}
	if err = tx.Commit(call); err != nil {
		return e.Rule{}, unavailable(err)
	}
	return out, nil
}

func (r *Repository) Reset(ctx context.Context, in e.ResetUpdate) (e.Rule, error) {
	if r == nil || r.Pool == nil {
		return e.Rule{}, e.ErrUnavailable
	}
	call, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out := e.Rule{}
	tx, err := r.Pool.Begin(call)
	if err != nil {
		return out, unavailable(err)
	}
	defer tx.Rollback(context.Background())

	q := db.New(tx)
	if err := q.LockEligibilityRequest(call, in.Actor+":"+in.Key); err != nil {
		return out, unavailable(err)
	}
	b, _ := json.Marshal([]any{"reset", in.School, in.Action, in.Reset})
	hash := sha256.Sum256(b)
	digest := hex.EncodeToString(hash[:])
	if cached, hit, replayErr := checkReplay(call, q, in.Actor, in.Key, digest, in.At); replayErr != nil || hit {
		return cached, replayErr
	}
	revision, err := lockSchoolRevision(call, q, in.School)
	if err != nil {
		return out, err
	}
	baseline, err := lockGlobalEligibilityRule(call, q, in.Action)
	if err != nil {
		return out, err
	}
	if eligibilityVersion(in.School, revision, baseline.revision) != in.Reset.ExpectedVersion {
		return out, e.ErrConflict
	}
	deleted, err := q.DeleteEligibilityRule(call, db.DeleteEligibilityRuleParams{School: in.School, Action: in.Action})
	if err != nil {
		return out, unavailable(err)
	}
	if deleted == 0 {
		return out, e.ErrConflict
	}
	out, err = buildEffectiveRule(in.Action, in.School, revision+1, baseline, nil)
	if err != nil {
		return e.Rule{}, err
	}
	result, _ := json.Marshal(out)
	at := pgTimestamptz(in.At)
	if err := q.DeleteEligibilityRequest(call, db.DeleteEligibilityRequestParams{Actor: in.Actor, Key: in.Key}); err != nil {
		return e.Rule{}, unavailable(err)
	}
	if err := q.BumpEligibilityRevision(call, in.School); err != nil {
		return e.Rule{}, unavailable(err)
	}
	if err := q.InsertEligibilityRequest(call, db.InsertEligibilityRequestParams{
		Actor:     in.Actor,
		Key:       in.Key,
		Digest:    digest,
		Result:    result,
		CreatedAt: at,
	}); err != nil {
		return e.Rule{}, unavailable(err)
	}
	if err := q.InsertEligibilityAudit(call, db.InsertEligibilityAuditParams{
		Actor:     in.Actor,
		Action:    "eligibility.reset",
		Target:    in.School + ":" + in.Action,
		Data:      result,
		CreatedAt: at,
		School:    in.School,
	}); err != nil {
		return e.Rule{}, unavailable(err)
	}
	if err = tx.Commit(call); err != nil {
		return e.Rule{}, unavailable(err)
	}
	return out, nil
}
