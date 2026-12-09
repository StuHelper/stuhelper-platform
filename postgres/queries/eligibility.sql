-- name: EffectiveEligibilityRow :one
SELECT
  COALESCE(scope.revision, 1)::bigint AS school_revision,
  COALESCE(baseline.revision, 0)::bigint AS baseline_revision,
  baseline.conditions AS baseline_conditions,
  override.conditions AS override_conditions
FROM platform.configuration AS config
LEFT JOIN platform.eligibility_revisions AS scope ON scope.school = sqlc.arg(school)::text
LEFT JOIN platform.eligibility_rules AS baseline ON baseline.school = '*' AND baseline.action = sqlc.arg(action)::text
LEFT JOIN platform.eligibility_rules AS override ON sqlc.arg(school)::text <> '*' AND override.school = sqlc.arg(school)::text AND override.action = sqlc.arg(action)::text
WHERE config.singleton;

-- name: SchoolEligibilityRevision :one
SELECT COALESCE(scope.revision, 1)::bigint AS school_revision
FROM platform.configuration AS config
LEFT JOIN platform.eligibility_revisions AS scope ON scope.school = sqlc.arg(school)::text
WHERE config.singleton;

-- name: ListEligibilityRulesForSchool :many
SELECT school, action, revision, conditions
FROM platform.eligibility_rules
WHERE school IN (sqlc.arg(school)::text, '*');

-- name: LockEligibilityRequest :exec
SELECT pg_advisory_xact_lock(hashtextextended(sqlc.arg(lock_key)::text, 726391840114));

-- name: GetEligibilityReplay :one
SELECT digest, result, created_at
FROM platform.eligibility_requests
WHERE actor = $1 AND key = $2;

-- name: EnsureEligibilityRevision :exec
INSERT INTO platform.eligibility_revisions (school, revision)
VALUES ($1, 1)
ON CONFLICT (school) DO NOTHING;

-- name: LockEligibilityRevision :one
SELECT revision FROM platform.eligibility_revisions WHERE school = $1 FOR UPDATE;

-- name: LockGlobalEligibilityRevisionShare :one
SELECT revision FROM platform.eligibility_revisions WHERE school = '*' FOR SHARE;

-- name: GetGlobalEligibilityRule :one
SELECT revision, conditions
FROM platform.eligibility_rules
WHERE school = '*' AND action = $1;

-- name: DeleteEligibilityRequest :exec
DELETE FROM platform.eligibility_requests WHERE actor = $1 AND key = $2;

-- name: BumpEligibilityRevision :exec
UPDATE platform.eligibility_revisions SET revision = revision + 1 WHERE school = $1;

-- name: UpsertEligibilityRule :exec
INSERT INTO platform.eligibility_rules (school, action, conditions, revision)
VALUES ($1, $2, $3, $4)
ON CONFLICT (school, action) DO UPDATE SET
  conditions = EXCLUDED.conditions,
  revision = EXCLUDED.revision;

-- name: DeleteEligibilityRule :execrows
DELETE FROM platform.eligibility_rules WHERE school = $1 AND action = $2;

-- name: InsertEligibilityRequest :exec
INSERT INTO platform.eligibility_requests (actor, key, digest, result, created_at)
VALUES ($1, $2, $3, $4, $5);

-- name: InsertEligibilityAudit :exec
INSERT INTO platform.audit (actor, action, target, data, created_at, school, module)
VALUES ($1, $2, $3, $4, $5, $6, 'platform');
