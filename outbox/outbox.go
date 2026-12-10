// Package outbox implements a module-local PostgreSQL 18 transactional queue
// using a two-phase short-transaction lease model.
package outbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const ListenChannel = "stuhelper_outbox"

var (
	ErrInvalid       = errors.New("invalid outbox input")
	ErrNotDeadLetter = errors.New("event is not a dead letter")
	ErrStaleRevision = errors.New("inbox revision is stale")
)

// BacklogStats reports current outbox queue depth and oldest pending event timestamp.
type BacklogStats struct {
	PendingCount    int64
	DeliveringCount int64
	DeadLetterCount int64
	OldestPendingAt *time.Time
}

var schemaName = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

type Event struct {
	ID          string
	Topic       string
	AggregateID string
	Revision    int64
	Payload     json.RawMessage
	CreatedAt   time.Time
}

type DeadLetter struct {
	Event
	Attempts      int
	FirstFailedAt time.Time
}

type Queue struct {
	schema, qualified string
	events, receipts  string
	inboxHeads        string

	// LeaseDuration controls how long a claimed event remains leased before another
	// worker may reclaim it after a crash. Zero defaults to 15 seconds.
	LeaseDuration time.Duration
	// WorkerID identifies this worker in lease_owner. Empty generates a random ID per Queue.
	WorkerID string
}

func New(schema string) (*Queue, error) {
	if !schemaName.MatchString(schema) || strings.HasPrefix(schema, "pg_") || schema == "public" || schema == "information_schema" {
		return nil, ErrInvalid
	}
	quoted := pgx.Identifier{schema}.Sanitize()
	return &Queue{
		schema:     schema,
		qualified:  quoted,
		events:     quoted + ".outbox_events",
		receipts:   quoted + ".inbox_receipts",
		inboxHeads: quoted + ".inbox_revisions",
		WorkerID:   randomWorkerID(),
	}, nil
}

// Schema returns the PostgreSQL schema owned by this outbox queue.
func (q *Queue) Schema() string {
	return q.schema
}

func randomWorkerID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (q *Queue) workerID() string {
	if q.WorkerID != "" {
		return q.WorkerID
	}
	return randomWorkerID()
}

func (q *Queue) leaseDuration() time.Duration {
	if q.LeaseDuration > 0 {
		return q.LeaseDuration
	}
	return defaultLeaseDuration
}

// SchemaSQL supplies DDL for use by the owning module's migration identity.
func (q *Queue) SchemaSQL() string {
	return fmt.Sprintf(`
CREATE SCHEMA IF NOT EXISTS %[1]s;
CREATE TABLE IF NOT EXISTS %[2]s (
 seq bigint GENERATED ALWAYS AS IDENTITY UNIQUE NOT NULL,
 id uuid PRIMARY KEY DEFAULT pg_catalog.uuidv7(),
 topic text NOT NULL,
 aggregate_id text NOT NULL,
 revision bigint NOT NULL CHECK (revision > 0),
 payload jsonb NOT NULL,
 status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','delivering','delivered','dead_letter')),
 attempts integer NOT NULL DEFAULT 0,
 first_failed_at timestamptz,
 next_attempt_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 lease_owner text,
 lease_until timestamptz,
 sent_at timestamptz,
 created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX IF NOT EXISTS outbox_ready ON %[2]s (next_attempt_at,seq) WHERE status IN ('pending','delivering');
CREATE INDEX IF NOT EXISTS outbox_aggregate_order ON %[2]s (aggregate_id,seq) WHERE status IN ('pending','delivering','dead_letter');
CREATE TABLE IF NOT EXISTS %[3]s (
 event_id uuid PRIMARY KEY,
 aggregate_key text NOT NULL,
 revision bigint NOT NULL CHECK (revision > 0),
 recorded_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE TABLE IF NOT EXISTS %[4]s (
 aggregate_key text PRIMARY KEY,
 revision bigint NOT NULL CHECK (revision > 0)
);
REVOKE ALL ON SCHEMA %[1]s FROM PUBLIC;
REVOKE ALL ON TABLE %[2]s, %[3]s, %[4]s FROM PUBLIC;`, q.qualified, q.events, q.receipts, q.inboxHeads)
}

// Enqueue uses the caller's business transaction. The notification is visible
// only after commit. Producers for a given aggregate serialize event insertion
// across topics so a visible later event cannot overtake an earlier uncommitted
// insertion or receive a lower sequence number across sessions.
func (q *Queue) Enqueue(ctx context.Context, tx pgx.Tx, e Event) (id string, err error) {
	if !validLabel(e.Topic) || !validLabel(e.AggregateID) || e.Revision < 1 || !json.Valid(e.Payload) {
		return "", ErrInvalid
	}
	lock, _ := json.Marshal([2]string{q.schema, e.AggregateID})
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 612091))`, string(lock)); err != nil {
		return "", err
	}
	if err := tx.QueryRow(ctx, "INSERT INTO "+q.events+`
		(topic,aggregate_id,revision,payload) VALUES ($1,$2,$3,$4) RETURNING id::text`,
		e.Topic, e.AggregateID, e.Revision, e.Payload).Scan(&id); err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, "SELECT pg_notify('stuhelper_outbox',$1)", q.schema)
	return id, err
}

// RecordInbox reports whether this event was already handled. A stale event
// leaves no receipt and cannot advance the aggregate. The caller commits its
// business effect in the same transaction as a newly recorded receipt.
func (q *Queue) RecordInbox(ctx context.Context, tx pgx.Tx, id, aggregateKey string, revision int64) (duplicate bool, err error) {
	if !validLabel(aggregateKey) || revision < 1 {
		return false, ErrInvalid
	}
	child, err := tx.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer child.Rollback(ctx)
	tag, err := child.Exec(ctx, "INSERT INTO "+q.receipts+`
		(event_id,aggregate_key,revision) VALUES ($1,$2,$3) ON CONFLICT (event_id) DO NOTHING`, id, aggregateKey, revision)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return true, child.Commit(ctx)
	}
	tag, err = child.Exec(ctx, "INSERT INTO "+q.inboxHeads+` AS state
		(aggregate_key,revision) VALUES ($1,$2) ON CONFLICT (aggregate_key) DO UPDATE
		SET revision=EXCLUDED.revision WHERE state.revision <= EXCLUDED.revision`, aggregateKey, revision)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return false, ErrStaleRevision
	}
	return false, child.Commit(ctx)
}

func validLabel(s string) bool {
	return s != "" && len(s) <= 512 && !strings.ContainsRune(s, 0)
}
