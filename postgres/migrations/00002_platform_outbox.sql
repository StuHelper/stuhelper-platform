-- +goose Up
-- Ensure post-lock snapshot visibility even if the migration session defaults to REPEATABLE READ,
-- and block concurrent legacy writers before reading or migrating ops_alert_policy_outbox.
SET LOCAL TRANSACTION ISOLATION LEVEL READ COMMITTED;
LOCK TABLE platform.ops_alert_policy_outbox IN ACCESS EXCLUSIVE MODE;

-- Upgrade platform.outbox_events to the two-phase short-transaction lease schema,
-- migrate legacy ops_alert_policy_outbox rows losslessly, and remove the legacy table.
CREATE TABLE IF NOT EXISTS platform.outbox_events (
 seq bigint GENERATED ALWAYS AS IDENTITY UNIQUE NOT NULL,
 id uuid PRIMARY KEY DEFAULT pg_catalog.uuidv7(),
 topic text NOT NULL,
 aggregate_id text NOT NULL,
 revision bigint NOT NULL CHECK (revision > 0),
 payload jsonb NOT NULL,
 status text NOT NULL DEFAULT 'pending',
 attempts integer NOT NULL DEFAULT 0,
 first_failed_at timestamptz,
 next_attempt_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 lease_owner text,
 lease_until timestamptz,
 sent_at timestamptz,
 created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

ALTER TABLE platform.outbox_events ADD COLUMN IF NOT EXISTS lease_owner text;
ALTER TABLE platform.outbox_events ADD COLUMN IF NOT EXISTS lease_until timestamptz;
ALTER TABLE platform.outbox_events ADD COLUMN IF NOT EXISTS sent_at timestamptz;
ALTER TABLE platform.outbox_events DROP CONSTRAINT IF EXISTS outbox_events_status_check;
ALTER TABLE platform.outbox_events ADD CONSTRAINT outbox_events_status_check
 CHECK (status IN ('pending', 'delivering', 'delivered', 'dead_letter'));

DROP INDEX IF EXISTS platform.outbox_ready;
CREATE INDEX IF NOT EXISTS outbox_ready ON platform.outbox_events (next_attempt_at, seq)
 WHERE status IN ('pending', 'delivering');

DROP INDEX IF EXISTS platform.outbox_aggregate_order;
CREATE INDEX IF NOT EXISTS outbox_aggregate_order ON platform.outbox_events (aggregate_id, seq)
 WHERE status IN ('pending', 'delivering', 'dead_letter');

-- Abort migration instead of silently dropping a legacy event if an existing
-- outbox_events row reuses the same UUID for a different event payload.
-- +goose StatementBegin
DO $$
BEGIN
 IF EXISTS (
  SELECT 1
  FROM platform.ops_alert_policy_outbox o
  JOIN platform.ops_alert_policy_revisions r ON r.revision = o.revision
  JOIN platform.outbox_events e ON e.id = o.event_id
  WHERE e.topic <> 'platform.ops_alert_policy.changed'
     OR e.aggregate_id <> 'ops_alert_policy'
     OR e.revision <> r.revision
     OR e.payload <> jsonb_build_object('revision', r.revision, 'cooldown_seconds', r.cooldown_seconds)
 ) THEN
  RAISE EXCEPTION 'platform.ops_alert_policy_outbox event_id collides with a differing platform.outbox_events row';
 END IF;
END
$$;
-- +goose StatementEnd

INSERT INTO platform.outbox_events (id, topic, aggregate_id, revision, payload, status, created_at)
SELECT
 o.event_id,
 'platform.ops_alert_policy.changed',
 'ops_alert_policy',
 r.revision,
 jsonb_build_object('revision', r.revision, 'cooldown_seconds', r.cooldown_seconds),
 'pending',
 o.created_at
FROM platform.ops_alert_policy_outbox o
JOIN platform.ops_alert_policy_revisions r ON r.revision = o.revision
ORDER BY r.revision ASC
ON CONFLICT (id) DO NOTHING;

-- Verify every legacy row is durably present in platform.outbox_events before dropping.
-- +goose StatementBegin
DO $$
BEGIN
 IF EXISTS (
  SELECT 1
  FROM platform.ops_alert_policy_outbox o
  LEFT JOIN platform.outbox_events e ON e.id = o.event_id
  WHERE e.id IS NULL
 ) THEN
  RAISE EXCEPTION 'unmigrated rows remain in platform.ops_alert_policy_outbox';
 END IF;
END
$$;
-- +goose StatementEnd

DROP TABLE IF EXISTS platform.ops_alert_policy_outbox;

REVOKE ALL ON TABLE platform.outbox_events, platform.inbox_receipts, platform.inbox_revisions FROM PUBLIC;
