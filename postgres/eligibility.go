package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"time"

	e "github.com/StuHelper/stuhelper-platform/eligibility"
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
	call, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var schoolRev int64
	var baseline storedEligibilityRule
	var schoolRaw []byte
	err := r.DB.QueryRowContext(call, `
SELECT COALESCE(scope.revision, 1), COALESCE(baseline.revision, 0), baseline.conditions, override.conditions
FROM platform.configuration AS config
LEFT JOIN platform.eligibility_revisions AS scope ON scope.school=$2
LEFT JOIN platform.eligibility_rules AS baseline ON baseline.school='*' AND baseline.action=$1
LEFT JOIN platform.eligibility_rules AS override ON $2<>'*' AND override.school=$2 AND override.action=$1
WHERE config.singleton`, action, school).Scan(&schoolRev, &baseline.revision, &baseline.conditions, &schoolRaw)
	if err != nil {
		return e.Rule{}, unavailable(err)
	}
	return buildEffectiveRule(action, school, schoolRev, baseline, schoolRaw)
}

func (r *Repository) SchoolRules(ctx context.Context, school string) (e.Configuration, error) {
	if !e.ValidSchool(school) {
		return e.Configuration{}, e.ErrRule
	}
	call, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out := e.Configuration{School: school, Rules: map[string]e.Rule{}}
	tx, err := r.DB.BeginTx(call, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return out, unavailable(err)
	}
	defer tx.Rollback()
	var schoolRev int64
	if err = tx.QueryRowContext(call, `
SELECT COALESCE(scope.revision, 1)
FROM platform.configuration AS config
LEFT JOIN platform.eligibility_revisions AS scope ON scope.school=$1
WHERE config.singleton`, school).Scan(&schoolRev); err != nil {
		return out, unavailable(err)
	}
	rows, err := tx.QueryContext(call, `SELECT school,action,revision,conditions FROM platform.eligibility_rules WHERE school IN($1,'*')`, school)
	if err != nil {
		return out, unavailable(err)
	}
	defer rows.Close()
	globalByAction := map[string]storedEligibilityRule{}
	schoolByAction := map[string][]byte{}
	for rows.Next() {
		var rowSchool, rowAction string
		var stored storedEligibilityRule
		if err = rows.Scan(&rowSchool, &rowAction, &stored.revision, &stored.conditions); err != nil {
			return out, unavailable(err)
		}
		if rowSchool == "*" {
			globalByAction[rowAction] = stored
		} else if rowSchool == school {
			schoolByAction[rowAction] = stored.conditions
		}
	}
	if err = rows.Err(); err != nil {
		return out, unavailable(err)
	}
	out.Version = strconv.FormatInt(schoolRev, 10)
	for _, action := range e.Actions() {
		rule, buildErr := buildEffectiveRule(action, school, schoolRev, globalByAction[action], schoolByAction[action])
		if buildErr != nil {
			return out, buildErr
		}
		out.Rules[action] = rule
	}
	if err = tx.Commit(); err != nil {
		return out, unavailable(err)
	}
	return out, nil
}

func checkReplay(ctx context.Context, tx *sql.Tx, actor, key, digest string, now time.Time) (e.Rule, bool, error) {
	var previous string
	var result []byte
	var at time.Time
	err := tx.QueryRowContext(ctx, `SELECT digest,result,created_at FROM platform.eligibility_requests WHERE actor=$1 AND key=$2`, actor, key).Scan(&previous, &result, &at)
	if err == nil && now.Before(at.Add(24*time.Hour)) {
		if previous != digest {
			return e.Rule{}, false, e.ErrConflict
		}
		var out e.Rule
		if json.Unmarshal(result, &out) != nil {
			return e.Rule{}, false, e.ErrUnavailable
		}
		return out, true, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return e.Rule{}, false, unavailable(err)
	}
	return e.Rule{}, false, nil
}

func lockSchoolRevision(ctx context.Context, tx *sql.Tx, school string) (int64, error) {
	var configRev int64
	if err := tx.QueryRowContext(ctx, `SELECT revision FROM platform.configuration WHERE singleton`).Scan(&configRev); err != nil || configRev < 1 {
		if err != nil {
			return 0, unavailable(err)
		}
		return 0, e.ErrUnavailable
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO platform.eligibility_revisions(school,revision) VALUES($1,1) ON CONFLICT(school) DO NOTHING`, school); err != nil {
		return 0, unavailable(err)
	}
	var revision int64
	if err := tx.QueryRowContext(ctx, `SELECT revision FROM platform.eligibility_revisions WHERE school=$1 FOR UPDATE`, school).Scan(&revision); err != nil {
		return 0, unavailable(err)
	}
	return revision, nil
}

func lockGlobalEligibilityRule(ctx context.Context, tx *sql.Tx, action string) (storedEligibilityRule, error) {
	// Global writes take an exclusive lock on this row. Holding a shared lock
	// through the school commit also covers actions with no stored global rule.
	var revision int64
	if err := tx.QueryRowContext(ctx, `SELECT revision FROM platform.eligibility_revisions WHERE school='*' FOR SHARE`).Scan(&revision); err != nil {
		return storedEligibilityRule{}, unavailable(err)
	}
	var rule storedEligibilityRule
	err := tx.QueryRowContext(ctx, `SELECT revision,conditions FROM platform.eligibility_rules WHERE school='*' AND action=$1`, action).
		Scan(&rule.revision, &rule.conditions)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return storedEligibilityRule{}, unavailable(err)
	}
	return rule, nil
}

func (r *Repository) Apply(ctx context.Context, in e.Update) (e.Rule, error) {
	call, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out := e.Rule{}
	tx, err := r.DB.BeginTx(call, nil)
	if err != nil {
		return out, unavailable(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(call, `SELECT pg_advisory_xact_lock(hashtextextended($1,726391840114))`, in.Actor+":"+in.Key); err != nil {
		return out, unavailable(err)
	}
	b, _ := json.Marshal([]any{in.School, in.Action, in.Change})
	hash := sha256.Sum256(b)
	digest := hex.EncodeToString(hash[:])
	if cached, hit, replayErr := checkReplay(call, tx, in.Actor, in.Key, digest, in.At); replayErr != nil || hit {
		return cached, replayErr
	}
	revision, err := lockSchoolRevision(call, tx, in.School)
	if err != nil {
		return out, err
	}
	conditions, _ := json.Marshal(in.Change.Conditions)
	var baseline storedEligibilityRule
	var schoolRaw []byte
	if in.School == "*" {
		baseline = storedEligibilityRule{revision: revision + 1, conditions: conditions}
	} else {
		baseline, err = lockGlobalEligibilityRule(call, tx, in.Action)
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
	statements := []struct {
		query string
		args  []any
	}{
		{`DELETE FROM platform.eligibility_requests WHERE actor=$1 AND key=$2`, []any{in.Actor, in.Key}},
		{`UPDATE platform.eligibility_revisions SET revision=revision+1 WHERE school=$1`, []any{in.School}},
		{`INSERT INTO platform.eligibility_rules(school,action,conditions,revision) VALUES($1,$2,$3,$4)
ON CONFLICT(school,action) DO UPDATE SET conditions=EXCLUDED.conditions,revision=EXCLUDED.revision`, []any{in.School, in.Action, conditions, revision + 1}},
		{`INSERT INTO platform.eligibility_requests VALUES($1,$2,$3,$4,$5)`, []any{in.Actor, in.Key, digest, result, in.At}},
		{`INSERT INTO platform.audit(actor,action,target,data,created_at,school,module,reason) VALUES($1,'eligibility.set',$2,$3,$4,$5,'platform',$6)`, []any{in.Actor, in.School + ":" + in.Action, result, in.At, in.School, in.Change.Reason}},
	}
	if in.School == "*" {
		statements = append(statements, struct {
			query string
			args  []any
		}{`UPDATE platform.configuration SET revision=revision+1 WHERE singleton`, nil})
	}
	for _, statement := range statements {
		if _, err = tx.ExecContext(call, statement.query, statement.args...); err != nil {
			return e.Rule{}, unavailable(err)
		}
	}
	if err = tx.Commit(); err != nil {
		return e.Rule{}, unavailable(err)
	}
	return out, nil
}

func (r *Repository) Reset(ctx context.Context, in e.ResetUpdate) (e.Rule, error) {
	call, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out := e.Rule{}
	tx, err := r.DB.BeginTx(call, nil)
	if err != nil {
		return out, unavailable(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(call, `SELECT pg_advisory_xact_lock(hashtextextended($1,726391840114))`, in.Actor+":"+in.Key); err != nil {
		return out, unavailable(err)
	}
	b, _ := json.Marshal([]any{"reset", in.School, in.Action, in.Reset})
	hash := sha256.Sum256(b)
	digest := hex.EncodeToString(hash[:])
	if cached, hit, replayErr := checkReplay(call, tx, in.Actor, in.Key, digest, in.At); replayErr != nil || hit {
		return cached, replayErr
	}
	revision, err := lockSchoolRevision(call, tx, in.School)
	if err != nil {
		return out, err
	}
	baseline, err := lockGlobalEligibilityRule(call, tx, in.Action)
	if err != nil {
		return out, err
	}
	if eligibilityVersion(in.School, revision, baseline.revision) != in.Reset.ExpectedVersion {
		return out, e.ErrConflict
	}
	deleted, err := tx.ExecContext(call, `DELETE FROM platform.eligibility_rules WHERE school=$1 AND action=$2`, in.School, in.Action)
	if err != nil {
		return out, unavailable(err)
	}
	rows, err := deleted.RowsAffected()
	if err != nil {
		return out, unavailable(err)
	}
	if rows == 0 {
		return out, e.ErrConflict
	}
	out, err = buildEffectiveRule(in.Action, in.School, revision+1, baseline, nil)
	if err != nil {
		return e.Rule{}, err
	}
	result, _ := json.Marshal(out)
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`DELETE FROM platform.eligibility_requests WHERE actor=$1 AND key=$2`, []any{in.Actor, in.Key}},
		{`UPDATE platform.eligibility_revisions SET revision=revision+1 WHERE school=$1`, []any{in.School}},
		{`INSERT INTO platform.eligibility_requests VALUES($1,$2,$3,$4,$5)`, []any{in.Actor, in.Key, digest, result, in.At}},
		{`INSERT INTO platform.audit(actor,action,target,data,created_at,school,module,reason) VALUES($1,'eligibility.reset',$2,$3,$4,$5,'platform',$6)`, []any{in.Actor, in.School + ":" + in.Action, result, in.At, in.School, in.Reset.Reason}},
	} {
		if _, err = tx.ExecContext(call, statement.query, statement.args...); err != nil {
			return e.Rule{}, unavailable(err)
		}
	}
	if err = tx.Commit(); err != nil {
		return e.Rule{}, unavailable(err)
	}
	return out, nil
}
