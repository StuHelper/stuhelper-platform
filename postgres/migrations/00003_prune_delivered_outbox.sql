-- +goose Up
CREATE INDEX IF NOT EXISTS platform_outbox_delivered_sent_at
 ON platform.outbox_events (sent_at, seq)
 WHERE status = 'delivered' AND sent_at IS NOT NULL;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION platform.prune_delivered_outbox(p_before timestamptz, p_limit integer)
RETURNS bigint
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
 WITH due AS (
  SELECT id
  FROM platform.outbox_events
  WHERE status = 'delivered'
    AND sent_at IS NOT NULL
    AND sent_at <= p_before
  ORDER BY sent_at, seq
  LIMIT least(greatest(p_limit, 0), 1000)
  FOR UPDATE SKIP LOCKED
 ),
 deleted AS (
  DELETE FROM platform.outbox_events e
  USING due
  WHERE e.id = due.id
  RETURNING 1
 )
 SELECT count(*)::bigint FROM deleted;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION platform.prune_delivered_outbox(timestamptz, integer) FROM PUBLIC;

-- +goose Down
DROP FUNCTION IF EXISTS platform.prune_delivered_outbox(timestamptz, integer);
DROP INDEX IF EXISTS platform.platform_outbox_delivered_sent_at;
