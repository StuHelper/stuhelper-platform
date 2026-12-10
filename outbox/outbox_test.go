package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func isolatedQueue(t *testing.T) (*Queue, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("STUHELPER_PLATFORM_TEST_DSN")
	if dsn == "" {
		t.Fatal("isolated PostgreSQL required")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	q, err := New(fmt.Sprintf("queue_%d", time.Now().UnixNano()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), q.SchemaSQL()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DROP SCHEMA "+q.qualified+" CASCADE") })
	return q, pool
}

func enqueueTopic(t *testing.T, q *Queue, pool *pgxpool.Pool, topic, aggregate string, revision int64) string {
	t.Helper()
	var id string
	err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		var err error
		id, err = q.Enqueue(t.Context(), tx, Event{Topic: topic, AggregateID: aggregate, Revision: revision, Payload: json.RawMessage(`{"synthetic":true}`)})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func enqueue(t *testing.T, q *Queue, pool *pgxpool.Pool, aggregate string, revision int64) string {
	t.Helper()
	return enqueueTopic(t, q, pool, "example.changed", aggregate, revision)
}

func TestTransactionalNotificationAndInbox(t *testing.T) {
	q, pool := isolatedQueue(t)
	conn, err := pgx.ConnectConfig(t.Context(), pool.Config().ConnConfig.Copy())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(t.Context(), "LISTEN stuhelper_outbox"); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := q.Enqueue(t.Context(), tx, Event{Topic: "topic", AggregateID: "a", Revision: 1, Payload: json.RawMessage("null")}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	timeout, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	if n, err := conn.WaitForNotification(timeout); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(n, err)
	}
	id := enqueue(t, q, pool, "a", 2)
	timeout, cancel = context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if n, err := conn.WaitForNotification(timeout); err != nil || n.Payload != q.schema {
		t.Fatal(n, err)
	}
	if len(id) != 36 || id[14] != '7' {
		t.Fatal("database did not generate a UUIDv7", id)
	}
	sameRevDifferentEvent := enqueueTopic(t, q, pool, "example.tagged", "a", 2)
	older := enqueue(t, q, pool, "a", 1)
	if err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		duplicate, err := q.RecordInbox(t.Context(), tx, id, "a", 2)
		if duplicate || err != nil {
			return fmt.Errorf("initial inbox: %t %w", duplicate, err)
		}
		duplicate, err = q.RecordInbox(t.Context(), tx, id, "a", 2)
		if !duplicate || err != nil {
			return fmt.Errorf("replayed inbox: %t %w", duplicate, err)
		}
		duplicate, err = q.RecordInbox(t.Context(), tx, sameRevDifferentEvent, "a", 2)
		if duplicate || err != nil {
			return fmt.Errorf("same revision distinct event: %t %w", duplicate, err)
		}
		duplicate, err = q.RecordInbox(t.Context(), tx, older, "a", 1)
		if duplicate || !errors.Is(err, ErrStaleRevision) {
			return fmt.Errorf("stale inbox: %t %w", duplicate, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentRelayOrderRetryAndDeadLetter(t *testing.T) {
	q, pool := isolatedQueue(t)
	first := enqueueTopic(t, q, pool, "example.created", "a", 1)
	second := enqueueTopic(t, q, pool, "example.updated", "a", 2)
	other := enqueueTopic(t, q, pool, "example.created", "b", 1)
	blocked, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	var released sync.Once
	defer released.Do(func() { close(release) })
	go func() {
		_, err := q.RelayBatch(t.Context(), pool, 1, func(ctx context.Context, event Event) error {
			close(blocked)
			if event.ID != first {
				return fmt.Errorf("first claim = %s", event.ID)
			}
			select {
			case <-release:
				return errors.New("synthetic delivery failure")
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		done <- err
	}()
	select {
	case <-blocked:
	case err := <-done:
		t.Fatal(err)
	case <-time.After(5 * time.Second):
		t.Fatal("relay did not claim first row")
	}
	var delivered []string
	deliver := func(_ context.Context, event Event) error {
		delivered = append(delivered, event.ID)
		return nil
	}
	if pending, err := q.RelayBatch(t.Context(), pool, 10, deliver); err != nil || pending != 1 || len(delivered) != 1 || delivered[0] != other {
		t.Fatal(pending, delivered, err)
	}
	released.Do(func() { close(release) })
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n, err := q.RelayBatch(t.Context(), pool, 10, deliver); n != 0 || err != nil {
		t.Fatal(n, err)
	}
	var delay time.Duration
	var seconds float64
	if err := pool.QueryRow(t.Context(), "SELECT extract(epoch FROM next_attempt_at-first_failed_at) FROM "+q.events+" WHERE id=$1", first).Scan(&seconds); err != nil {
		t.Fatal(err)
	}
	delay = time.Duration(seconds * float64(time.Second))
	if delay != 5*time.Second {
		t.Fatal("first retry delay", delay)
	}
	if _, err := pool.Exec(t.Context(), "UPDATE "+q.events+" SET first_failed_at=now()-interval '24 hours', next_attempt_at=now() WHERE id=$1", first); err != nil {
		t.Fatal(err)
	}
	if n, err := q.RelayBatch(t.Context(), pool, 10, deliver); n != 1 || err != nil || len(delivered) != 1 {
		t.Fatal(n, delivered, err)
	}
	if dead, err := q.ListDeadLetters(t.Context(), pool, 10); err != nil || len(dead) != 1 || dead[0].ID != first {
		t.Fatal(dead, err)
	}
	if n, err := q.CountDeadLetters(t.Context(), pool); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if err := q.RequeueDeadLetter(t.Context(), pool, first); err != nil {
		t.Fatal(err)
	}
	if n, err := q.CountDeadLetters(t.Context(), pool); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	for range 2 {
		if n, err := q.RelayBatch(t.Context(), pool, 10, deliver); n != 1 || err != nil {
			t.Fatal(n, err)
		}
	}
	if len(delivered) != 3 || delivered[1] != first || delivered[2] != second {
		t.Fatal(delivered)
	}
}

func TestSchemaIdentifierValidation(t *testing.T) {
	for _, invalid := range []string{"public", "pg_catalog", "information_schema", "other.events", "schema;DROP TABLE demo", ""} {
		if _, err := New(invalid); err == nil {
			t.Fatalf("accepted %q", invalid)
		}
	}
}

func TestRestrictedRuntimeCannotReadAnotherQueue(t *testing.T) {
	q, owner := isolatedQueue(t)
	other, _ := isolatedQueue(t)
	role := q.schema + "_runtime"
	quoted := pgx.Identifier{role}.Sanitize()
	if _, err := owner.Exec(t.Context(), "CREATE ROLE "+quoted+" LOGIN"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = owner.Exec(context.Background(), "DROP OWNED BY "+quoted+"; DROP ROLE "+quoted) })
	if _, err := owner.Exec(t.Context(), "GRANT USAGE ON SCHEMA "+q.qualified+" TO "+quoted+
		"; GRANT SELECT,INSERT,UPDATE ON "+q.events+","+q.receipts+","+q.inboxHeads+" TO "+quoted); err != nil {
		t.Fatal(err)
	}
	cfg := owner.Config()
	cfg.ConnConfig.User = role
	runtimePool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runtimePool.Close)
	id := enqueue(t, q, runtimePool, "a", 1)
	if n, err := q.RelayBatch(t.Context(), runtimePool, 10, func(ctx context.Context, event Event) error {
		if event.ID != id {
			return fmt.Errorf("wrong event: %s", event.ID)
		}
		return pgx.BeginFunc(ctx, runtimePool, func(tx pgx.Tx) error {
			duplicate, err := q.RecordInbox(ctx, tx, id, "a", 1)
			if duplicate {
				return errors.New("first receipt was already recorded")
			}
			return err
		})
	}); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	var status string
	if err := owner.QueryRow(t.Context(), "SELECT status FROM "+q.events+" WHERE id=$1", id).Scan(&status); err != nil || status != "delivered" {
		t.Fatal(status, err)
	}
	if _, err := runtimePool.Exec(t.Context(), "SELECT * FROM "+other.events); err == nil {
		t.Fatal("runtime role accessed a different module's queue")
	}
}

func TestRelayRunWakesAndRecoversListener(t *testing.T) {
	q, owner := isolatedQueue(t)
	cfg := owner.Config()
	cfg.ConnConfig.RuntimeParams["application_name"] = q.schema
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	first := enqueue(t, q, owner, "a", 1)
	run, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	delivered := make(chan string, 3)
	go func() {
		done <- q.Run(run, pool, func(_ context.Context, event Event) error {
			delivered <- event.ID
			return nil
		})
	}()
	defer func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Error("relay shutdown:", err)
		}
	}()
	expect := func(id string) {
		t.Helper()
		select {
		case got := <-delivered:
			if got != id {
				t.Fatal(got, id)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("relay did not deliver", id)
		}
	}
	expect(first)
	expect(enqueue(t, q, owner, "b", 1))

	var terminated bool
	if err := owner.QueryRow(t.Context(), `SELECT pg_terminate_backend(pid)
		FROM pg_stat_activity WHERE application_name=$1 AND query='LISTEN stuhelper_outbox'`, q.schema).Scan(&terminated); err != nil || !terminated {
		t.Fatal(terminated, err)
	}
	expect(enqueue(t, q, owner, "c", 1))
}

// OUTBOX-LEASE-01: verifies zero DB connection/tx held during slow deliver,
// lease expiry takeover after worker crash, stale worker ack rejection, and inbox idempotency.
func TestOutboxLeaseShortTxAndCrashTakeover(t *testing.T) {
	q1, pool := isolatedQueue(t)
	q1.LeaseDuration = 200 * time.Millisecond
	q1.WorkerID = "worker-crash"

	q2 := &Queue{
		schema:        q1.schema,
		qualified:     q1.qualified,
		events:        q1.events,
		receipts:      q1.receipts,
		inboxHeads:    q1.inboxHeads,
		LeaseDuration: 200 * time.Millisecond,
		WorkerID:      "worker-takeover",
	}

	id := enqueue(t, q1, pool, "agg-lease", 1)

	inDeliver := make(chan struct{})
	releaseStale := make(chan struct{})
	staleDone := make(chan error, 1)
	go func() {
		_, err := q1.RelayBatch(t.Context(), pool, 1, func(_ context.Context, event Event) error {
			if event.ID != id {
				return fmt.Errorf("unexpected id %s", event.ID)
			}
			// While deliver runs, Phase 1 has committed so zero pool connections are acquired.
			if acquired := pool.Stat().AcquiredConns(); acquired != 0 {
				return fmt.Errorf("db connection held during deliver: acquired=%d", acquired)
			}
			close(inDeliver)
			<-releaseStale
			// Simulate stale worker returning an error AFTER worker-takeover has already delivered.
			return errors.New("stale worker late failure")
		})
		staleDone <- err
	}()

	select {
	case <-inDeliver:
	case <-time.After(3 * time.Second):
		t.Fatal("worker-crash did not enter deliver")
	}

	// Immediately before lease expiry, worker-takeover must NOT claim the leased row.
	if n, err := q2.RelayBatch(t.Context(), pool, 10, func(context.Context, Event) error {
		return errors.New("should not deliver before lease expiry")
	}); err != nil || n != 0 {
		t.Fatalf("claimed before lease expiry: n=%d err=%v", n, err)
	}

	// Wait for lease to expire, then worker-takeover reclaims and delivers cleanly with inbox idempotency.
	time.Sleep(260 * time.Millisecond)
	var deliveredByTakeover int
	if n, err := q2.RelayBatch(t.Context(), pool, 10, func(ctx context.Context, event Event) error {
		deliveredByTakeover++
		return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			dup, err := q2.RecordInbox(ctx, tx, event.ID, event.AggregateID, event.Revision)
			if err != nil || dup {
				return fmt.Errorf("first inbox record failed: dup=%t err=%v", dup, err)
			}
			// Replaying same event ID in consumer must report duplicate=true.
			dup2, err := q2.RecordInbox(ctx, tx, event.ID, event.AggregateID, event.Revision)
			if err != nil || !dup2 {
				return fmt.Errorf("duplicate inbox check failed: dup=%t err=%v", dup2, err)
			}
			return nil
		})
	}); err != nil || n != 1 || deliveredByTakeover != 1 {
		t.Fatalf("takeover failed: n=%d delivered=%d err=%v", n, deliveredByTakeover, err)
	}

	// Now let stale worker finish and attempt Ack(failure); WHERE lease_owner=$2 must reject it.
	close(releaseStale)
	if err := <-staleDone; err != nil {
		t.Fatalf("stale worker error: %v", err)
	}

	var status string
	var sentAt *time.Time
	if err := pool.QueryRow(t.Context(), "SELECT status, sent_at FROM "+q1.events+" WHERE id=$1", id).Scan(&status, &sentAt); err != nil {
		t.Fatal(err)
	}
	if status != "delivered" || sentAt == nil {
		t.Fatalf("expected delivered with sent_at after stale ack, got status=%q sent_at=%v", status, sentAt)
	}
}

func TestOutboxMultiEventMultiWorkerNoDuplicateUnderHealthyRun(t *testing.T) {
	q1, pool := isolatedQueue(t)
	q1.LeaseDuration = 200 * time.Millisecond
	q1.WorkerID = "worker-a"

	q2 := &Queue{
		schema:        q1.schema,
		qualified:     q1.qualified,
		events:        q1.events,
		receipts:      q1.receipts,
		inboxHeads:    q1.inboxHeads,
		LeaseDuration: 200 * time.Millisecond,
		WorkerID:      "worker-b",
	}

	const total = 4
	ids := make([]string, 0, total)
	for i := range total {
		ids = append(ids, enqueue(t, q1, pool, fmt.Sprintf("agg-%d", i), 1))
	}

	var mu sync.Mutex
	counts := map[string]int{}
	deliver := func(ctx context.Context, ev Event) error {
		// Each delivery takes 85ms (< 200ms lease, but 4*85ms = 340ms > 200ms if batch-claimed upfront).
		select {
		case <-time.After(85 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
		mu.Lock()
		counts[ev.ID]++
		mu.Unlock()
		return nil
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, w := range []*Queue{q1, q2} {
		wg.Add(1)
		go func(idx int, worker *Queue) {
			defer wg.Done()
			_, errs[idx] = worker.RelayBatch(t.Context(), pool, 10, deliver)
		}(i, w)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d failed: %v", i, err)
		}
	}

	for _, id := range ids {
		if counts[id] != 1 {
			t.Fatalf("event %s delivered %d times (want exactly 1): counts=%v", id, counts[id], counts)
		}
	}
}

func TestOutboxSkipsDeliverWhenClaimExhaustsLease(t *testing.T) {
	q, pool := isolatedQueue(t)
	q.LeaseDuration = 150 * time.Millisecond
	q.WorkerID = "worker-slow-claim"

	// Simulate a slow claim UPDATE (> 150ms lease) using a temporary BEFORE UPDATE trigger.
	if _, err := pool.Exec(t.Context(), `
CREATE OR REPLACE FUNCTION `+q.schema+`.slow_claim() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.status = 'delivering' AND NEW.lease_owner LIKE 'worker-slow-claim:%' THEN
  PERFORM pg_sleep(0.22);
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER slow_claim_trig BEFORE UPDATE ON `+q.events+` FOR EACH ROW EXECUTE FUNCTION `+q.schema+`.slow_claim();`); err != nil {
		t.Fatal(err)
	}
	id := enqueue(t, q, pool, "agg-slow-claim-1", 1)
	enqueue(t, q, pool, "agg-slow-claim-2", 1)
	enqueue(t, q, pool, "agg-slow-claim-3", 1)

	var staleCalls int
	n, err := q.RelayBatch(t.Context(), pool, 1, func(context.Context, Event) error {
		staleCalls++
		return nil
	})
	if err != nil {
		t.Fatalf("slow claim RelayBatch failed: %v", err)
	}
	if staleCalls != 0 || n != 0 {
		t.Fatalf("worker delivered after claim exhausted lease: n=%d calls=%d", n, staleCalls)
	}
	var deliveringCount int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM "+q.events+" WHERE status='delivering'").Scan(&deliveringCount); err != nil || deliveringCount != 1 {
		t.Fatalf("RelayBatch(limit=1) over-claimed %d rows (want 1): err=%v", deliveringCount, err)
	}

	// A healthy worker reclaims the expired lease and delivers all 3 events cleanly once each.
	q2 := &Queue{
		schema:        q.schema,
		qualified:     q.qualified,
		events:        q.events,
		receipts:      q.receipts,
		inboxHeads:    q.inboxHeads,
		LeaseDuration: time.Second,
		WorkerID:      "worker-healthy",
	}
	seen := map[string]int{}
	n2, err := q2.RelayBatch(t.Context(), pool, 10, func(_ context.Context, ev Event) error {
		seen[ev.ID]++
		return nil
	})
	if err != nil || n2 != 3 || seen[id] != 1 || len(seen) != 3 {
		t.Fatalf("healthy takeover failed: n=%d seen=%v err=%v", n2, seen, err)
	}
}

func TestOutboxNonStarvationAndBacklogStats(t *testing.T) {
	q, pool := isolatedQueue(t)
	ctx := t.Context()

	// Seed 1,000 aggregates in future backoff, 200 dead-letter aggregates (one with a queued successor),
	// and 50 ready healthy aggregates.
	if _, err := pool.Exec(ctx, `INSERT INTO `+q.events+` (topic,aggregate_id,revision,payload,status,attempts,first_failed_at,next_attempt_at)
		SELECT 'example.changed','backoff-'||n::text,1,'{"k":"backoff"}'::jsonb,'pending',1,clock_timestamp(),clock_timestamp()+interval '1 hour'
		FROM generate_series(1,1000) n`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO `+q.events+` (topic,aggregate_id,revision,payload,status,attempts,first_failed_at,next_attempt_at)
		SELECT 'example.changed','dead-'||n::text,1,'{"k":"dead"}'::jsonb,'dead_letter',10,clock_timestamp()-interval '25 hours',clock_timestamp()
		FROM generate_series(1,200) n`); err != nil {
		t.Fatal(err)
	}
	// Successor behind dead-1 must remain blocked until dead-1 is requeued and delivered.
	enqueue(t, q, pool, "dead-1", 2)
	for i := 1; i <= 50; i++ {
		enqueue(t, q, pool, fmt.Sprintf("healthy-%d", i), 1)
	}

	before, err := q.BacklogStats(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if before.PendingCount != 1051 || before.DeliveringCount != 0 || before.DeadLetterCount != 200 || before.OldestPendingAt == nil {
		t.Fatalf("unexpected initial backlog stats: %+v", before)
	}

	delivered := map[string]bool{}
	n, err := q.RelayBatch(ctx, pool, 100, func(_ context.Context, ev Event) error {
		delivered[ev.AggregateID] = true
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n != 50 || len(delivered) != 50 {
		t.Fatalf("expected 50 healthy aggregates delivered without starvation, got n=%d len=%d", n, len(delivered))
	}
	if delivered["dead-1"] {
		t.Fatal("successor behind dead-letter head must not overtake dead-letter event")
	}

	after, err := q.BacklogStats(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if after.PendingCount != 1001 || after.DeliveringCount != 0 || after.DeadLetterCount != 200 {
		t.Fatalf("unexpected post-relay backlog stats: %+v", after)
	}
}
