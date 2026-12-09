-- name: LockAdminWrite :exec
SELECT pg_advisory_xact_lock(726391840113);

-- name: NextAuditSnapshotSlot :one
SELECT (nextval('platform.audit_snapshot_slot') % 4096)::int AS slot;

-- name: LockAuditSnapshotBucket :exec
SELECT pg_advisory_xact_lock(726391840, sqlc.arg(bucket)::int);

-- name: PickAuditSnapshotSlotInBucket :one
SELECT candidate.slot::int AS slot
FROM generate_series(sqlc.arg(bucket_start)::int, sqlc.arg(bucket_start)::int + 63) AS candidate(slot)
LEFT JOIN platform.audit_snapshots AS saved USING (slot)
ORDER BY saved.created_at NULLS FIRST, candidate.slot
LIMIT 1;

-- name: UpsertAuditSnapshot :exec
INSERT INTO platform.audit_snapshots (slot, token, visibility, epoch, created_at)
VALUES ($1, $2, sqlc.arg(visibility)::text::pg_snapshot, $3, clock_timestamp())
ON CONFLICT (slot) DO UPDATE SET
  token = EXCLUDED.token,
  visibility = EXCLUDED.visibility,
  epoch = EXCLUDED.epoch,
  created_at = EXCLUDED.created_at;

-- name: GetAuditRetentionEpoch :one
SELECT revision FROM platform.audit_retention WHERE singleton;

-- name: CurrentSnapshotText :one
SELECT pg_current_snapshot()::text AS snapshot;

-- name: LookupAuditSnapshot :one
SELECT visibility::text AS visibility
FROM platform.audit_snapshots
WHERE token = $1 AND epoch = $2 AND created_at > statement_timestamp() - interval '24 hours';

-- name: GetAdminRole :one
SELECT definition, created_at
FROM platform.admin_roles
WHERE id = $1;

-- name: ListAdminRoles :many
SELECT definition, created_at
FROM platform.admin_roles
WHERE (sqlc.arg(keyword)::text = '' OR strpos(lower(id), lower(sqlc.arg(keyword)::text)) > 0 OR strpos(lower(definition->>'name'), lower(sqlc.arg(keyword)::text)) > 0)
  AND (sqlc.arg(capability)::text = '' OR (definition->'capabilities') @> to_jsonb(sqlc.arg(capability)::text))
  AND (sqlc.narg(before_time)::timestamptz IS NULL OR (created_at, id COLLATE "C") < (sqlc.narg(before_time)::timestamptz, sqlc.arg(before_id)::text COLLATE "C"))
ORDER BY created_at DESC, id COLLATE "C" DESC
LIMIT sqlc.arg(page_limit);

-- name: CountAdminRoles :one
SELECT count(*)::int FROM platform.admin_roles;

-- name: InsertAdminRole :exec
INSERT INTO platform.admin_roles (id, definition, created_at)
VALUES ($1, $2, $3);

-- name: GetAdminSubjectRevision :one
SELECT revision FROM platform.admin_subjects WHERE subject = $1;

-- name: EnsureAdminSubject :exec
INSERT INTO platform.admin_subjects (subject) VALUES ($1) ON CONFLICT DO NOTHING;

-- name: LockAdminSubjectRevision :one
SELECT revision FROM platform.admin_subjects WHERE subject = $1 FOR UPDATE;

-- name: BumpAdminSubjectRevision :one
UPDATE platform.admin_subjects SET revision = revision + 1 WHERE subject = $1 RETURNING revision;

-- name: ListSubjectAdminGrants :many
SELECT r.definition, g.school, g.group_id, g.module
FROM platform.admin_grants g
JOIN platform.admin_roles r ON r.id = g.role_id
WHERE g.subject = $1
ORDER BY g.role_id, g.school, g.group_id, g.module
LIMIT 1001;

-- name: CountSubjectAdminGrants :one
SELECT count(*)::int FROM platform.admin_grants WHERE subject = $1;

-- name: InsertAdminGrant :execrows
INSERT INTO platform.admin_grants (subject, role_id, school, group_id, module)
VALUES ($1, $2, $3, $4, $5);

-- name: DeleteAdminGrant :execrows
DELETE FROM platform.admin_grants
WHERE subject = $1 AND role_id = $2 AND school = $3 AND group_id = $4 AND module = $5;

-- name: ListAdministrators :many
SELECT g.subject, sub.revision
FROM platform.admin_grants g
JOIN platform.admin_subjects sub ON sub.subject = g.subject
JOIN platform.admin_roles r ON r.id = g.role_id
WHERE (sqlc.arg(role_id)::text = '' OR g.role_id = sqlc.arg(role_id)::text)
  AND (sqlc.arg(capability)::text = '' OR (r.definition->'capabilities') @> to_jsonb(sqlc.arg(capability)::text))
  AND (sqlc.arg(after_subject)::text = '' OR g.subject COLLATE "C" > sqlc.arg(after_subject)::text COLLATE "C")
  AND EXISTS (
    SELECT 1 FROM jsonb_to_recordset(sqlc.arg(scopes)::jsonb) AS p(school text, "group" text, module text)
    WHERE (p.school = '*' OR g.school = '*' OR g.school = p.school)
      AND (p."group" = '*' OR g.group_id = '*' OR g.group_id = p."group")
      AND (p.module = '*' OR g.module = '*' OR g.module = p.module)
  )
GROUP BY g.subject, sub.revision
ORDER BY g.subject COLLATE "C" ASC
LIMIT sqlc.arg(page_limit);

-- name: ListAdministratorsGrants :many
SELECT g.subject, r.definition, g.school, g.group_id, g.module
FROM platform.admin_grants g
JOIN platform.admin_roles r ON r.id = g.role_id
WHERE g.subject = ANY(sqlc.arg(subjects)::text[])
  AND (sqlc.arg(role_id)::text = '' OR g.role_id = sqlc.arg(role_id)::text)
  AND (sqlc.arg(capability)::text = '' OR (r.definition->'capabilities') @> to_jsonb(sqlc.arg(capability)::text))
  AND EXISTS (
    SELECT 1 FROM jsonb_to_recordset(sqlc.arg(scopes)::jsonb) AS p(school text, "group" text, module text)
    WHERE (p.school = '*' OR g.school = '*' OR g.school = p.school)
      AND (p."group" = '*' OR g.group_id = '*' OR g.group_id = p."group")
      AND (p.module = '*' OR g.module = '*' OR g.module = p.module)
  )
ORDER BY g.subject COLLATE "C" ASC, g.role_id, g.school, g.group_id, g.module;

-- name: InsertAdminAudit :exec
INSERT INTO platform.audit (actor, action, target, data, created_at, school, group_id, module, reason, result)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10);

-- name: GetAdminReplay :one
SELECT digest, result, created_at
FROM platform.admin_requests
WHERE actor = $1 AND key = $2;

-- name: DeleteExpiredAdminReplay :exec
DELETE FROM platform.admin_requests
WHERE actor = $1 AND key = $2 AND created_at <= $3;

-- name: InsertAdminReplay :exec
INSERT INTO platform.admin_requests (actor, key, digest, result, created_at)
VALUES ($1, $2, $3, $4, $5);
