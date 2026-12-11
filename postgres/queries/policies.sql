-- name: PolicyEffective :one
SELECT school_id, revision, value_json
FROM platform.system_policies
WHERE policy_key = sqlc.arg(policy_key) AND (school_id = sqlc.arg(school_id) OR school_id = '')
ORDER BY (school_id = sqlc.arg(school_id)) DESC
LIMIT 1;

-- name: PolicyEffectiveBatch :many
SELECT DISTINCT ON (policy_key) policy_key, school_id, revision, value_json
FROM platform.system_policies
WHERE policy_key = ANY(sqlc.arg(policy_keys)::text[])
  AND (school_id = sqlc.arg(school_id) OR school_id = '')
ORDER BY policy_key, (school_id = sqlc.arg(school_id)) DESC;

-- name: PolicyHistory :many
SELECT revision, value_json, previous_value, updated_by, reason, updated_at
FROM platform.system_policy_revisions
WHERE policy_key = $1 AND school_id = $2
  AND (sqlc.arg(before_revision)::bigint = 0 OR revision < sqlc.arg(before_revision))
ORDER BY revision DESC
LIMIT sqlc.arg(page_size);

-- name: PolicyRevision :one
SELECT revision, value_json, previous_value, updated_by, reason, updated_at
FROM platform.system_policy_revisions
WHERE policy_key = $1 AND school_id = $2 AND revision = $3;

-- name: PolicyLockRequest :exec
SELECT pg_advisory_xact_lock(hashtextextended(jsonb_build_array(sqlc.arg(actor)::text, sqlc.arg(request_key)::text)::text, 612092));

-- name: PolicyLockKey :exec
SELECT pg_advisory_xact_lock(hashtextextended(sqlc.arg(policy_key)::text, 612093));

-- name: PolicyRequest :one
SELECT digest, result
FROM platform.policy_requests
WHERE actor = $1 AND request_key = $2;

-- name: PolicySaveCurrent :exec
INSERT INTO platform.system_policies (policy_key, school_id, value_json, revision, updated_by, reason, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (policy_key, school_id) DO UPDATE SET
  value_json = EXCLUDED.value_json,
  revision = EXCLUDED.revision,
  updated_by = EXCLUDED.updated_by,
  reason = EXCLUDED.reason,
  updated_at = EXCLUDED.updated_at;

-- name: PolicyInsertRevision :exec
INSERT INTO platform.system_policy_revisions (policy_key, school_id, revision, value_json, previous_value, updated_by, reason, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8);

-- name: PolicyInsertRequest :exec
INSERT INTO platform.policy_requests (actor, request_key, digest, result, created_at)
VALUES ($1, $2, $3, $4, $5);

-- name: PolicyInsertAudit :exec
INSERT INTO platform.audit (actor, action, target, data, created_at, school, module, reason)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8);

-- name: PolicyNotify :exec
SELECT pg_notify('stuhelper_policy_changed', sqlc.arg(policy_key)::text);
