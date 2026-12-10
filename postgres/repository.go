// Package postgres persists platform configuration and installation facts.
package postgres

import (
	"context"
	"embed"
	"errors"
	"log/slog"
	"sync"
	"time"

	e "github.com/StuHelper/stuhelper-platform/eligibility"
	"github.com/StuHelper/stuhelper-platform/migrate"
	"github.com/StuHelper/stuhelper-platform/postgres/internal/db"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

type Repository struct {
	Pool     *pgxpool.Pool
	Logger   *slog.Logger
	Now      func() time.Time
	ReadyTTL time.Duration

	readyMu    sync.Mutex
	readyUntil time.Time
	readyWait  chan struct{}
	readyErr   error
}

func (r *Repository) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Repository) logFailure(operation string, err error) {
	if r == nil || r.Logger == nil || err == nil || errors.Is(err, context.Canceled) {
		return
	}
	reason := "database_error"
	if errors.Is(err, context.DeadlineExceeded) {
		reason = "timeout"
	}
	attrs := []any{"operation", operation, "reason", reason}
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code != "" {
		attrs = append(attrs, "sqlstate", pg.Code)
	}
	r.Logger.Error("platform database failure", attrs...)
}

// Migrate applies all pending platform schema migrations using pressly/goose/v3
// with schema-scoped advisory locking and SHA-256 tamper verification.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	return migrate.Up(ctx, pool, migrate.Options{
		Schema: "platform",
		FS:     migrationsFS,
		Dir:    "migrations",
	})
}

func (r *Repository) queryReady(ctx context.Context) error {
	if r == nil || r.Pool == nil {
		return e.ErrUnavailable
	}
	revision, err := db.New(r.Pool).ConfigRevision(ctx)
	if err != nil || revision < 1 {
		if err != nil {
			r.logFailure("ready", err)
		}
		return e.ErrUnavailable
	}
	return nil
}

// Ready coalesces concurrent probes and caches positive database readiness for a
// short bounded window (default 1s; set ReadyTTL < 0 to disable caching).
func (r *Repository) Ready(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r == nil || r.Pool == nil {
		return e.ErrUnavailable
	}
	ttl := r.ReadyTTL
	if ttl == 0 {
		ttl = time.Second
	}
	r.readyMu.Lock()
	if ttl > 0 && r.now().Before(r.readyUntil) {
		r.readyMu.Unlock()
		return nil
	}
	if r.readyWait != nil {
		wait := r.readyWait
		r.readyMu.Unlock()
		select {
		case <-wait:
			r.readyMu.Lock()
			err := r.readyErr
			r.readyMu.Unlock()
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	wait := make(chan struct{})
	r.readyWait = wait
	r.readyMu.Unlock()

	probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	err := r.queryReady(probeCtx)
	cancel()

	r.readyMu.Lock()
	r.readyErr = err
	if err == nil && ttl > 0 {
		r.readyUntil = r.now().Add(ttl)
	} else {
		r.readyUntil = time.Time{}
	}
	r.readyWait = nil
	close(wait)
	r.readyMu.Unlock()

	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (r *Repository) CheckRuntime(ctx context.Context) error {
	if r == nil || r.Pool == nil {
		return e.ErrUnavailable
	}
	row, err := db.New(r.Pool).CheckRuntimePrivileges(ctx)
	if err != nil {
		r.logFailure("check_runtime", err)
		return e.ErrUnavailable
	}
	if row.Unsafe || !row.Permitted {
		if r.Logger != nil {
			r.Logger.Error("platform database privilege check failed", "operation", "check_runtime", "reason", "db_privilege")
		}
		return e.ErrUnavailable
	}
	if err := r.queryReady(ctx); err != nil {
		r.readyMu.Lock()
		r.readyUntil = time.Time{}
		r.readyMu.Unlock()
		return err
	}
	return nil
}

// Cleanup removes at most 500 expired records per call. Current configuration
// and installation facts have no count cap and are never removed by retention.
func (r *Repository) Cleanup(ctx context.Context, now time.Time) (int64, error) {
	if r == nil || r.Pool == nil {
		return 0, e.ErrUnavailable
	}
	call, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, err := r.Pool.Begin(call)
	if err != nil {
		r.logFailure("cleanup_begin", err)
		return 0, e.ErrUnavailable
	}
	defer tx.Rollback(context.Background())

	q := db.New(tx)
	receiptCutoff := pgTimestamptz(now.Add(-24 * time.Hour))
	auditCutoff := pgTimestamptz(now.AddDate(-1, 0, 0))

	var count int64
	for _, step := range []struct {
		run   func(context.Context, pgtype.Timestamptz) (int64, error)
		arg   pgtype.Timestamptz
		audit bool
	}{
		{q.CleanupEligibilityRequests, receiptCutoff, false},
		{q.CleanupAuditSnapshots, receiptCutoff, false},
		{q.CleanupAdminRequests, receiptCutoff, false},
		{q.CleanupPolicyRequests, receiptCutoff, false},
		{q.CleanupAudit, auditCutoff, true},
	} {
		n, err := step.run(call, step.arg)
		if err != nil {
			r.logFailure("cleanup_delete", err)
			return 0, e.ErrUnavailable
		}
		count += n
		if n > 0 && step.audit {
			if err := q.BumpAuditRetentionRevision(call); err != nil {
				r.logFailure("cleanup_retention_revision", err)
				return 0, e.ErrUnavailable
			}
		}
	}
	prunedOutbox, err := q.CallPruneDeliveredOutbox(call, db.CallPruneDeliveredOutboxParams{
		Column1: pgTimestamptz(now.Add(-30 * 24 * time.Hour)),
		Column2: 500,
	})
	if err != nil {
		r.logFailure("cleanup_outbox", err)
		return 0, e.ErrUnavailable
	}
	count += prunedOutbox
	if err := tx.Commit(call); err != nil {
		r.logFailure("cleanup_commit", err)
		return 0, e.ErrUnavailable
	}
	return count, nil
}

func pgTimestamptz(t time.Time) pgtype.Timestamptz {
	if t.IsZero() {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: t.UTC(), Valid: true}
}

func unavailable(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return e.ErrUnavailable
}
