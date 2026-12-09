-- name: InstallationState :one
SELECT state FROM platform.installations WHERE module = $1;

-- name: LockInstallations :exec
SELECT pg_advisory_xact_lock(726391840112);

-- name: UpsertInstallation :exec
INSERT INTO platform.installations (module, state)
VALUES ($1, $2)
ON CONFLICT (module) DO UPDATE SET state = EXCLUDED.state;

-- name: InsertInstallationAudit :exec
INSERT INTO platform.audit (actor, action, target, data, created_at, module)
VALUES ('deployment', 'installation.record', $1, jsonb_build_object('state', sqlc.arg(state)::text), now(), 'platform');

-- name: LatestOpsAlertPolicy :one
SELECT revision, cooldown_seconds
FROM platform.ops_alert_policy_revisions
ORDER BY revision DESC
LIMIT 1;

-- name: InsertOpsAlertPolicyRevision :exec
INSERT INTO platform.ops_alert_policy_revisions (revision, cooldown_seconds)
VALUES ($1, $2);

-- name: OpsAlertReceipt :one
SELECT applied_revision, reported_at
FROM platform.ops_alert_policy_receipts
WHERE executor = $1;

-- name: SaveOpsAlertReceipt :one
INSERT INTO platform.ops_alert_policy_receipts (executor, applied_revision, reported_at)
VALUES ($1, $2, $3)
ON CONFLICT (executor) DO UPDATE
SET applied_revision = EXCLUDED.applied_revision,
    reported_at = GREATEST(platform.ops_alert_policy_receipts.reported_at, EXCLUDED.reported_at)
WHERE platform.ops_alert_policy_receipts.applied_revision <= EXCLUDED.applied_revision
RETURNING reported_at;
