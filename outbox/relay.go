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
	maxBatch        = 100
	deliveryTimeout = 10 * time.Second
	roundTimeout    = 2 * time.Minute
	idlePoll        = time.Minute
	commitReserve   = time.Second
)

const eventColumns = "e.id::text,e.topic,e.aggregate_id,e.revision,e.payload,e.created_at"

func (q *Queue) aggregateHead() string {
	return "NOT EXISTS (SELECT 1 FROM " + q.events + ` AS prior
		WHERE prior.aggregate_id=e.aggregate_id AND prior.seq<e.seq
		AND prior.status IN ('pending','dead_letter'))`
}

type Deliver func(context.Context, Event) error

// RelayBatch holds row locks until delivery results are committed. A delivery
// can repeat after an ambiguous commit, so consumers must use the event ID.
func (q *Queue) RelayBatch(ctx context.Context, pool *pgxpool.Pool, limit int, deliver Deliver) (count int, err error) {
	if limit < 1 || limit > maxBatch || deliver == nil {
		return 0, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, roundTimeout)
	defer cancel()
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "SELECT "+eventColumns+`, (e.first_failed_at + interval '24 hours' <= now()) IS TRUE, e.attempts
			FROM `+q.events+` AS e WHERE e.status='pending' AND e.next_attempt_at<=now() AND `+q.aggregateHead()+`
			ORDER BY e.seq LIMIT $1 FOR UPDATE OF e SKIP LOCKED`, limit)
		if err != nil {
			return err
		}
		batch, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (v claimedEvent, err error) {
			err = row.Scan(&v.ID, &v.Topic, &v.AggregateID, &v.Revision, &v.Payload, &v.CreatedAt, &v.expired, &v.attempts)
			return
		})
		if err != nil {
			return err
		}
		for _, event := range batch {
			if count > 0 && !timeForAnotherDelivery(ctx) {
				break
			}
			if err := q.deliver(ctx, tx, event, deliver); err != nil {
				return err
			}
			count++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

type claimedEvent struct {
	Event
	expired  bool
	attempts int
}

func (q *Queue) deliver(ctx context.Context, tx pgx.Tx, e claimedEvent, send Deliver) error {
	if e.expired {
		_, err := tx.Exec(ctx, "UPDATE "+q.events+" SET status='dead_letter' WHERE id=$1", e.ID)
		return err
	}
	budget := deliveryTimeout
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, max(0, time.Until(deadline)-commitReserve))
	}
	attempt, cancel := context.WithTimeout(ctx, budget)
	err := send(attempt, e.Event)
	if err == nil {
		err = attempt.Err()
	}
	cancel()
	if err == nil {
		_, err := tx.Exec(ctx, "UPDATE "+q.events+" SET status='delivered' WHERE id=$1", e.ID)
		return err
	}
	delay := min(5<<min(e.attempts, 10), 3600)
	_, err = tx.Exec(ctx, "UPDATE "+q.events+` SET attempts=attempts+1,
		first_failed_at=coalesce(first_failed_at,statement_timestamp()),
		status=CASE WHEN first_failed_at+interval '24 hours'<=statement_timestamp() THEN 'dead_letter' ELSE 'pending' END,
		next_attempt_at=least(statement_timestamp()+make_interval(secs => $2::double precision),
			coalesce(first_failed_at,statement_timestamp())+interval '24 hours') WHERE id=$1`, e.ID, float64(delay))
	return err
}

func (q *Queue) CountDeadLetters(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	var count int64
	err := pool.QueryRow(ctx, "SELECT count(*) FROM "+q.events+" WHERE status='dead_letter'").Scan(&count)
	return count, err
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
		tag, err := tx.Exec(ctx, "UPDATE "+q.events+` SET status='pending',attempts=0,first_failed_at=NULL,next_attempt_at=now()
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
	err := pool.QueryRow(ctx, "SELECT coalesce(extract(epoch FROM min(e.next_attempt_at)-now()),60)::double precision FROM "+
		q.events+" AS e WHERE e.status='pending' AND "+q.aggregateHead()).Scan(&seconds)
	return time.Duration(max(1, min(seconds, idlePoll.Seconds())) * float64(time.Second)), err
}
