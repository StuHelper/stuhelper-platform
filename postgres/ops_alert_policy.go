package postgres

import (
	"context"
	"database/sql"
	"errors"
	"time"

	a "github.com/StuHelper/stuhelper-platform/admin"
)

func (s *adminStore) OpsAlertPolicy(ctx context.Context) (a.OpsAlertPolicy, error) {
	var out a.OpsAlertPolicy
	var seconds int
	err := s.tx.QueryRowContext(ctx, `SELECT p.revision,p.cooldown_seconds FROM platform.ops_alert_policy_revisions p
		JOIN platform.ops_alert_policy_outbox e USING(revision) ORDER BY p.revision DESC LIMIT 1`).Scan(&out.Revision, &seconds)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return a.OpsAlertPolicy{}, adminError(err)
	}
	out.CooldownSeconds = &seconds
	return out, nil
}

func (s *adminStore) SaveOpsAlertPolicy(ctx context.Context, p a.OpsAlertPolicy, at time.Time) error {
	if _, err := s.tx.ExecContext(ctx, `INSERT INTO platform.ops_alert_policy_revisions(revision,cooldown_seconds) VALUES($1,$2)`,
		p.Revision, *p.CooldownSeconds); err != nil {
		return adminError(err)
	}
	_, err := s.tx.ExecContext(ctx, `INSERT INTO platform.ops_alert_policy_outbox(revision,created_at) VALUES($1,$2)`, p.Revision, at)
	return adminError(err)
}

func (s *adminStore) OpsAlertReceipt(ctx context.Context, executor string) (a.OpsAlertPolicyReceipt, error) {
	out := a.OpsAlertPolicyReceipt{Executor: executor}
	err := s.tx.QueryRowContext(ctx, `SELECT applied_revision,reported_at FROM platform.ops_alert_policy_receipts WHERE executor=$1`,
		executor).Scan(&out.AppliedRevision, &out.ReportedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	return out, adminError(err)
}

func (s *adminStore) SaveOpsAlertReceipt(ctx context.Context, executor string, revision int64, at time.Time) (a.OpsAlertPolicyReceipt, error) {
	out := a.OpsAlertPolicyReceipt{Executor: executor, AppliedRevision: revision}
	err := s.tx.QueryRowContext(ctx, `INSERT INTO platform.ops_alert_policy_receipts(executor,applied_revision,reported_at)
		VALUES($1,$2,$3) ON CONFLICT(executor) DO UPDATE
		SET applied_revision=EXCLUDED.applied_revision,reported_at=GREATEST(platform.ops_alert_policy_receipts.reported_at,EXCLUDED.reported_at)
		WHERE platform.ops_alert_policy_receipts.applied_revision<=EXCLUDED.applied_revision
		RETURNING reported_at`, executor, revision, at).Scan(&out.ReportedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return a.OpsAlertPolicyReceipt{}, a.ErrConflict
	}
	return out, adminError(err)
}
