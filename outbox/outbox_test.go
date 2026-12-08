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
