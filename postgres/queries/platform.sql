-- name: ConfigRevision :one
SELECT revision FROM platform.configuration WHERE singleton;

-- name: BumpConfigRevision :exec
UPDATE platform.configuration SET revision = revision + 1 WHERE singleton;

-- name: CheckRuntimePrivileges :one
SELECT
 (rolsuper OR rolcreaterole OR rolcreatedb
  OR has_schema_privilege(current_user, 'platform', 'CREATE')
  OR has_any_column_privilege(current_user, 'platform.audit', 'UPDATE')
  OR has_any_column_privilege(current_user, 'platform.eligibility_requests', 'UPDATE')
  OR has_any_column_privilege(current_user, 'platform.admin_roles', 'UPDATE')
  OR has_table_privilege(current_user, 'platform.admin_roles', 'DELETE')
  OR has_any_column_privilege(current_user, 'platform.admin_requests', 'UPDATE')
  OR has_any_column_privilege(current_user, 'platform.policy_requests', 'UPDATE')
  OR has_any_column_privilege(current_user, 'platform.system_policy_revisions', 'UPDATE')
  OR has_any_column_privilege(current_user, 'platform.inbox_receipts', 'UPDATE')
  OR has_any_column_privilege(current_user, 'platform.ops_alert_policy_revisions', 'UPDATE')
  OR has_any_column_privilege(current_user, 'platform.goose_db_version', 'INSERT,UPDATE')
  OR has_table_privilege(current_user, 'platform.goose_db_version', 'INSERT,UPDATE,DELETE,TRUNCATE')
  OR has_any_column_privilege(current_user, 'platform.schema_migration_checksums', 'INSERT,UPDATE')
  OR has_table_privilege(current_user, 'platform.schema_migration_checksums', 'INSERT,UPDATE,DELETE,TRUNCATE'))::boolean AS unsafe,
 (has_schema_privilege(current_user, 'platform', 'USAGE')
  AND has_table_privilege(current_user, 'platform.configuration', 'SELECT')
  AND has_table_privilege(current_user, 'platform.configuration', 'UPDATE')
  AND has_table_privilege(current_user, 'platform.eligibility_rules', 'SELECT')
  AND has_table_privilege(current_user, 'platform.eligibility_rules', 'INSERT')
  AND has_table_privilege(current_user, 'platform.eligibility_rules', 'UPDATE')
  AND has_table_privilege(current_user, 'platform.eligibility_rules', 'DELETE')
  AND has_table_privilege(current_user, 'platform.eligibility_revisions', 'SELECT')
  AND has_table_privilege(current_user, 'platform.eligibility_revisions', 'INSERT')
  AND has_table_privilege(current_user, 'platform.eligibility_revisions', 'UPDATE')
  AND has_table_privilege(current_user, 'platform.eligibility_requests', 'SELECT')
  AND has_table_privilege(current_user, 'platform.eligibility_requests', 'INSERT')
  AND has_table_privilege(current_user, 'platform.eligibility_requests', 'DELETE')
  AND has_table_privilege(current_user, 'platform.installations', 'SELECT')
  AND has_table_privilege(current_user, 'platform.installations', 'INSERT')
  AND has_table_privilege(current_user, 'platform.installations', 'UPDATE')
  AND has_table_privilege(current_user, 'platform.audit', 'SELECT')
  AND has_table_privilege(current_user, 'platform.audit', 'INSERT')
  AND has_table_privilege(current_user, 'platform.audit', 'DELETE')
  AND has_table_privilege(current_user, 'platform.admin_roles', 'SELECT')
  AND has_table_privilege(current_user, 'platform.admin_roles', 'INSERT')
  AND has_table_privilege(current_user, 'platform.admin_subjects', 'SELECT')
  AND has_table_privilege(current_user, 'platform.admin_subjects', 'INSERT')
  AND has_table_privilege(current_user, 'platform.admin_subjects', 'UPDATE')
  AND has_table_privilege(current_user, 'platform.admin_grants', 'SELECT')
  AND has_table_privilege(current_user, 'platform.admin_grants', 'INSERT')
  AND has_table_privilege(current_user, 'platform.admin_grants', 'DELETE')
  AND has_table_privilege(current_user, 'platform.admin_requests', 'SELECT')
  AND has_table_privilege(current_user, 'platform.admin_requests', 'INSERT')
  AND has_table_privilege(current_user, 'platform.admin_requests', 'DELETE')
  AND has_table_privilege(current_user, 'platform.audit_retention', 'SELECT')
  AND has_table_privilege(current_user, 'platform.audit_retention', 'UPDATE')
  AND has_table_privilege(current_user, 'platform.audit_snapshots', 'SELECT')
  AND has_table_privilege(current_user, 'platform.audit_snapshots', 'INSERT')
  AND has_table_privilege(current_user, 'platform.audit_snapshots', 'UPDATE')
  AND has_table_privilege(current_user, 'platform.audit_snapshots', 'DELETE')
  AND has_table_privilege(current_user, 'platform.system_policies', 'SELECT')
  AND has_table_privilege(current_user, 'platform.system_policies', 'INSERT')
  AND has_table_privilege(current_user, 'platform.system_policies', 'UPDATE')
  AND NOT has_table_privilege(current_user, 'platform.system_policies', 'DELETE,TRUNCATE')
  AND has_table_privilege(current_user, 'platform.system_policy_revisions', 'SELECT')
  AND has_table_privilege(current_user, 'platform.system_policy_revisions', 'INSERT')
  AND NOT has_table_privilege(current_user, 'platform.system_policy_revisions', 'DELETE,TRUNCATE')
  AND has_table_privilege(current_user, 'platform.policy_requests', 'SELECT')
  AND has_table_privilege(current_user, 'platform.policy_requests', 'INSERT')
  AND has_table_privilege(current_user, 'platform.policy_requests', 'DELETE')
  AND NOT has_table_privilege(current_user, 'platform.policy_requests', 'TRUNCATE')
  AND has_table_privilege(current_user, 'platform.outbox_events', 'SELECT')
  AND has_table_privilege(current_user, 'platform.outbox_events', 'INSERT')
  AND has_table_privilege(current_user, 'platform.outbox_events', 'UPDATE')
  AND NOT has_table_privilege(current_user, 'platform.outbox_events', 'DELETE,TRUNCATE')
  AND has_function_privilege(current_user, 'platform.prune_delivered_outbox(timestamptz, integer)', 'EXECUTE')
  AND has_table_privilege(current_user, 'platform.inbox_receipts', 'SELECT')
  AND has_table_privilege(current_user, 'platform.inbox_receipts', 'INSERT')
  AND NOT has_table_privilege(current_user, 'platform.inbox_receipts', 'DELETE,TRUNCATE')
  AND has_table_privilege(current_user, 'platform.inbox_revisions', 'SELECT')
  AND has_table_privilege(current_user, 'platform.inbox_revisions', 'INSERT')
  AND has_table_privilege(current_user, 'platform.inbox_revisions', 'UPDATE')
  AND NOT has_table_privilege(current_user, 'platform.inbox_revisions', 'DELETE,TRUNCATE')
  AND has_table_privilege(current_user, 'platform.ops_alert_policy_revisions', 'SELECT')
  AND has_table_privilege(current_user, 'platform.ops_alert_policy_revisions', 'INSERT')
  AND NOT has_table_privilege(current_user, 'platform.ops_alert_policy_revisions', 'UPDATE,DELETE,TRUNCATE')
  AND has_table_privilege(current_user, 'platform.ops_alert_policy_receipts', 'SELECT')
  AND has_table_privilege(current_user, 'platform.ops_alert_policy_receipts', 'INSERT')
  AND has_table_privilege(current_user, 'platform.ops_alert_policy_receipts', 'UPDATE')
  AND NOT has_table_privilege(current_user, 'platform.ops_alert_policy_receipts', 'DELETE,TRUNCATE')
  AND has_sequence_privilege(current_user, 'platform.audit_snapshot_slot', 'USAGE'))::boolean AS permitted
FROM pg_catalog.pg_roles
WHERE rolname = current_user;

-- name: CleanupEligibilityRequests :execrows
DELETE FROM platform.eligibility_requests
WHERE (actor, key) IN (
  SELECT sub.actor, sub.key FROM platform.eligibility_requests AS sub
  WHERE sub.created_at <= $1
  ORDER BY sub.created_at
  LIMIT 100
);

-- name: CleanupAuditSnapshots :execrows
DELETE FROM platform.audit_snapshots
WHERE slot IN (
  SELECT sub.slot FROM platform.audit_snapshots AS sub
  WHERE sub.created_at <= $1
  ORDER BY sub.created_at
  LIMIT 100
);

-- name: CleanupAdminRequests :execrows
DELETE FROM platform.admin_requests
WHERE (actor, key) IN (
  SELECT sub.actor, sub.key FROM platform.admin_requests AS sub
  WHERE sub.created_at <= $1
  ORDER BY sub.created_at
  LIMIT 100
);

-- name: CleanupPolicyRequests :execrows
DELETE FROM platform.policy_requests
WHERE (actor, request_key) IN (
  SELECT sub.actor, sub.request_key FROM platform.policy_requests AS sub
  WHERE sub.created_at <= $1
  ORDER BY sub.created_at
  LIMIT 100
);

-- name: CleanupAudit :execrows
DELETE FROM platform.audit
WHERE id IN (
  SELECT sub.id FROM platform.audit AS sub
  WHERE sub.created_at <= $1
  ORDER BY sub.created_at
  LIMIT 100
);

-- name: CallPruneDeliveredOutbox :one
SELECT platform.prune_delivered_outbox($1::timestamptz, $2::integer);

-- name: BumpAuditRetentionRevision :exec
UPDATE platform.audit_retention SET revision = revision + 1 WHERE singleton;

-- name: ExpiredEligibilityRequests :one
SELECT count(*)::bigint AS expired_count, min(created_at)::timestamptz AS oldest_expired_at
FROM platform.eligibility_requests
WHERE created_at <= $1;

-- name: ExpiredAuditSnapshots :one
SELECT count(*)::bigint AS expired_count, min(created_at)::timestamptz AS oldest_expired_at
FROM platform.audit_snapshots
WHERE created_at <= $1;

-- name: ExpiredAdminRequests :one
SELECT count(*)::bigint AS expired_count, min(created_at)::timestamptz AS oldest_expired_at
FROM platform.admin_requests
WHERE created_at <= $1;

-- name: ExpiredAudit :one
SELECT count(*)::bigint AS expired_count, min(created_at)::timestamptz AS oldest_expired_at
FROM platform.audit
WHERE created_at <= $1;
