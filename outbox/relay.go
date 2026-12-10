package outbox

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	maxBatch             = 100
	deliveryTimeout      = 10 * time.Second
	defaultLeaseDuration = 15 * time.Second
	roundTimeout         = 2 * time.Minute
	idlePoll             = time.Minute
	commitReserve        = time.Second
)

const eventColumns = "e.id::text,e.topic,e.aggregate_id,e.revision,e.payload,e.created_at"

func (q *Queue) aggregateHead() string {
	return "NOT EXISTS (SELECT 1 FROM " + q.events + ` AS prior
		WHERE prior.aggregate_id=e.aggregate_id AND prior.seq<e.seq
		AND prior.status IN ('pending','delivering','dead_letter'))`
}

type Deliver func(context.Context, Event) error

type claimedEvent struct {
	Event
	expired  bool
	attempts int
}

// RelayBatch executes the two-phase short-transaction lease protocol for up to
// limit distinct aggregate heads. Each event is claimed in its own short Phase-1
// transaction right before delivery so queued rows never sit leased in memory
// while earlier deliveries run, and each delivery context is bounded strictly
// inside the event's lease duration with a reserve for Phase-3 acknowledgement.
func (q *Queue) RelayBatch(ctx context.Context, pool *pgxpool.Pool, limit int, deliver Deliver) (count int, err error) {
	if limit < 1 || limit > maxBatch || deliver == nil {
		return 0, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, roundTimeout)
	defer cancel()

	owner := q.workerID() + ":" + randomWorkerID()[:16]
	leaseDur := q.leaseDuration()
	leaseSecs := leaseDur.Seconds()
	seenAggregates := make([]string, 0, min(limit, 16))

	for claimed := 0; claimed < limit; {
		if claimed > 0 && !timeForAnotherDelivery(ctx) {
			break
		}

		// Phase 1: Claim one eligible aggregate head in a short transaction and commit immediately.
		var event claimedEvent
		var found bool
		var leaseStart time.Time
		err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			err := tx.QueryRow(ctx, "SELECT "+eventColumns+`, (e.first_failed_at + interval '24 hours' <= statement_timestamp()) IS TRUE, e.attempts
				FROM `+q.events+` AS e
				WHERE ((e.status='pending' AND e.next_attempt_at<=statement_timestamp())
				    OR (e.status='delivering' AND e.lease_until<=statement_timestamp()))
				  AND NOT (e.aggregate_id = ANY($1::text[]))
				  AND `+q.aggregateHead()+`
				ORDER BY e.seq LIMIT 1 FOR UPDATE OF e SKIP LOCKED`, seenAggregates).Scan(
				&event.ID, &event.Topic, &event.AggregateID, &event.Revision, &event.Payload, &event.CreatedAt, &event.expired, &event.attempts,
			)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			found = true
			if event.expired {
				_, err = tx.Exec(ctx, "UPDATE "+q.events+" SET status='dead_letter', lease_owner=NULL, lease_until=NULL WHERE id=$1", event.ID)
				return err
			}
			// Record monotonic start time right before setting lease_until in PostgreSQL so
			// post-commit remaining budget conservatively accounts for UPDATE + COMMIT latency.
			leaseStart = time.Now()
			_, err = tx.Exec(ctx, "UPDATE "+q.events+` SET status='delivering', lease_owner=$2,
				lease_until=statement_timestamp()+make_interval(secs => $3::double precision) WHERE id=$1`,
				event.ID, owner, leaseSecs)
			return err
		})
		if err != nil {
			return count, err
		}
		if !found {
			break
		}
		claimed++
		seenAggregates = append(seenAggregates, event.AggregateID)
		if event.expired {
			count++
			continue
		}

		// Phase 2 & 3: Deliver only if sufficient remaining lease budget exists after commit.
		ackReserve := min(commitReserve, leaseDur/4)
		remaining := leaseDur - time.Since(leaseStart)
		deliverBudget := min(deliveryTimeout, remaining-ackReserve)
		if deliverBudget <= 0 {
			// Claim/commit exhausted the lease; skip delivery so another worker can reclaim cleanly.
			continue
		}
		deliverErr := q.invokeDeliver(ctx, event.Event, deliverBudget, deliver)
		if err := q.ack(ctx, pool, event, owner, deliverErr); err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}

func (q *Queue) invokeDeliver(ctx context.Context, e Event, budget time.Duration, send Deliver) error {
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, max(0, time.Until(deadline)-commitReserve))
	}
	attempt, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	err := send(attempt, e)
	if err == nil {
		err = attempt.Err()
	}
	return err
}

func (q *Queue) ack(ctx context.Context, pool *pgxpool.Pool, e claimedEvent, owner string, deliverErr error) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if deliverErr == nil {
			_, err := tx.Exec(ctx, "UPDATE "+q.events+` SET status='delivered', sent_at=statement_timestamp(),
				lease_owner=NULL, lease_until=NULL WHERE id=$1 AND status='delivering' AND lease_owner=$2`, e.ID, owner)
			return err
		}
		delay := min(5<<min(e.attempts, 10), 3600)
		_, err := tx.Exec(ctx, "UPDATE "+q.events+` SET attempts=attempts+1,
			first_failed_at=coalesce(first_failed_at,statement_timestamp()),
			status=CASE WHEN coalesce(first_failed_at,statement_timestamp())+interval '24 hours'<=statement_timestamp() THEN 'dead_letter' ELSE 'pending' END,
			next_attempt_at=least(statement_timestamp()+make_interval(secs => $3::double precision),
				coalesce(first_failed_at,statement_timestamp())+interval '24 hours'),
			lease_owner=NULL, lease_until=NULL
			WHERE id=$1 AND status='delivering' AND lease_owner=$2`, e.ID, owner, float64(delay))
		return err
	})
}

func (q *Queue) CountDeadLetters(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	var count int64
	err := pool.QueryRow(ctx, "SELECT count(*) FROM "+q.events+" WHERE status='dead_letter'").Scan(&count)
	return count, err
}

// BacklogStats returns pending, delivering, and dead-letter counts plus the oldest unconfirmed event time.
func (q *Queue) BacklogStats(ctx context.Context, pool *pgxpool.Pool) (BacklogStats, error) {
	var stats BacklogStats
	err := pool.QueryRow(ctx, `SELECT
		count(*) FILTER (WHERE status='pending')::bigint,
		count(*) FILTER (WHERE status='delivering')::bigint,
		count(*) FILTER (WHERE status='dead_letter')::bigint,
		min(created_at) FILTER (WHERE status IN ('pending','delivering'))
		FROM `+q.events).Scan(&stats.PendingCount, &stats.DeliveringCount, &stats.DeadLetterCount, &stats.OldestPendingAt)
	return stats, err
}

// WaitForSchemaNotification waits on an already-listening connection for a notification matching schema.
func WaitForSchemaNotification(ctx context.Context, conn *pgx.Conn, schema string) error {
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		if schema == "" || n.Payload == schema {
			return nil
		}
	}
}

func (q *Queue) ListDeadLetters(ctx context.Context, pool *pgxpool.Pool, limit int, afterID ...string) ([]DeadLetter, error) {
	if limit < 1 || limit > maxBatch || len(afterID) > 1 {
		return nil, ErrInvalid
	}
	var cursor *string
	if len(afterID) > 0 {
		cursor = &afterID[0]
	}
	rows, err := pool.Query(ctx, "SELECT "+eventColumns+`,e.attempts,e.first_failed_at FROM `+q.events+
		" AS e WHERE e.status='dead_letter' AND ($2::uuid IS NULL OR e.id>$2::uuid) ORDER BY e.id LIMIT $1", limit, cursor)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (v DeadLetter, err error) {
		err = row.Scan(&v.ID, &v.Topic, &v.AggregateID, &v.Revision, &v.Payload, &v.CreatedAt, &v.Attempts, &v.FirstFailedAt)
		return
	})
}

func (q *Queue) RequeueDeadLetter(ctx context.Context, pool *pgxpool.Pool, id string) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "UPDATE "+q.events+` SET status='pending',attempts=0,first_failed_at=NULL,
			next_attempt_at=statement_timestamp(),lease_owner=NULL,lease_until=NULL
			WHERE id=$1 AND status='dead_letter'`, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotDeadLetter
		}
		_, err = tx.Exec(ctx, "SELECT pg_notify('stuhelper_outbox',$1)", q.schema)
		return err
	})
}

// Run listens for committed wakeups, drains at startup and after reconnects,
// and polls even if notifications are lost. A failed round is reported to the
// caller so its supervisor can report the database failure and restart Run.
func (q *Queue) Run(ctx context.Context, pool *pgxpool.Pool, send Deliver) error {
	if send == nil {
		return ErrInvalid
	}
	var conn *pgx.Conn
	defer func() { closeListener(conn) }()
	for ctx.Err() == nil {
		if conn == nil || conn.IsClosed() {
			conn = connectListener(ctx, pool)
		}
		if err := q.drain(ctx, pool, send); err != nil {
			return err
		}
		delay, err := q.nextPoll(ctx, pool)
		if err != nil {
			return err
		}
		if conn == nil {
			wait, cancel := context.WithTimeout(ctx, min(delay, 5*time.Second))
			<-wait.Done()
			cancel()
			continue
		}
		wait, cancel := context.WithTimeout(ctx, delay)
		err = q.wait(wait, conn)
		cancel()
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			closeListener(conn)
			conn = nil
		}
	}
	return ctx.Err()
}

func connectListener(ctx context.Context, pool *pgxpool.Pool) *pgx.Conn {
	connect, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := pgx.ConnectConfig(connect, pool.Config().ConnConfig.Copy())
	if err != nil {
		return nil
	}
	if _, err := conn.Exec(connect, "LISTEN stuhelper_outbox"); err != nil {
		closeListener(conn)
		return nil
	}
	return conn
}

func closeListener(conn *pgx.Conn) {
	if conn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = conn.Close(ctx)
	}
}

func (q *Queue) wait(ctx context.Context, conn *pgx.Conn) error {
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil || n.Payload == q.schema {
			return err
		}
	}
}

func timeForAnotherDelivery(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return !ok || time.Until(deadline) > deliveryTimeout+commitReserve
}

func (q *Queue) drain(ctx context.Context, pool *pgxpool.Pool, send Deliver) error {
	round, cancel := context.WithTimeout(ctx, roundTimeout)
	defer cancel()
	for range 10 {
		n, err := q.RelayBatch(round, pool, maxBatch, send)
		if err != nil {
			return fmt.Errorf("outbox relay: %w", err)
		}
		if n == 0 || !timeForAnotherDelivery(round) {
			break
		}
	}
	return nil
}

func (q *Queue) nextPoll(ctx context.Context, pool *pgxpool.Pool) (time.Duration, error) {
	var seconds float64
	err := pool.QueryRow(ctx, `SELECT coalesce(extract(epoch FROM min(
		CASE WHEN e.status='delivering' THEN e.lease_until ELSE e.next_attempt_at END
	)-statement_timestamp()),60)::double precision FROM `+
		q.events+` AS e WHERE e.status IN ('pending','delivering') AND `+q.aggregateHead()).Scan(&seconds)
	return time.Duration(max(1, min(seconds, idlePoll.Seconds())) * float64(time.Second)), err
}
