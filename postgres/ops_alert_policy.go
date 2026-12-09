package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	a "github.com/StuHelper/stuhelper-platform/admin"
	"github.com/StuHelper/stuhelper-platform/outbox"
	"github.com/StuHelper/stuhelper-platform/postgres/internal/db"
	"github.com/jackc/pgx/v5"
)

const OpsAlertPolicyChangedTopic = "platform.ops_alert_policy.changed"

func (s *adminStore) OpsAlertPolicy(ctx context.Context) (a.OpsAlertPolicy, error) {
	row, err := s.q.LatestOpsAlertPolicy(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return a.OpsAlertPolicy{}, nil
	}
	if err != nil {
		return a.OpsAlertPolicy{}, adminError(err)
	}
	seconds := int(row.CooldownSeconds)
	return a.OpsAlertPolicy{
		Revision:        row.Revision,
		CooldownSeconds: &seconds,
	}, nil
}

func (s *adminStore) SaveOpsAlertPolicy(ctx context.Context, p a.OpsAlertPolicy, _ time.Time) error {
	if err := s.q.InsertOpsAlertPolicyRevision(ctx, db.InsertOpsAlertPolicyRevisionParams{
		Revision:        p.Revision,
		CooldownSeconds: int32(*p.CooldownSeconds),
	}); err != nil {
		return adminError(err)
	}
	payload, err := json.Marshal(struct {
		Revision        int64 `json:"revision"`
		CooldownSeconds int   `json:"cooldown_seconds"`
	}{
		Revision:        p.Revision,
		CooldownSeconds: *p.CooldownSeconds,
	})
	if err != nil {
		return adminError(err)
	}
	_, err = platformOutbox.Enqueue(ctx, s.tx, outbox.Event{
		Topic:       OpsAlertPolicyChangedTopic,
		AggregateID: "ops_alert_policy",
		Revision:    p.Revision,
		Payload:     payload,
	})
	return adminError(err)
}

func (s *adminStore) OpsAlertReceipt(ctx context.Context, executor string) (a.OpsAlertPolicyReceipt, error) {
	out := a.OpsAlertPolicyReceipt{Executor: executor}
	row, err := s.q.OpsAlertReceipt(ctx, executor)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, adminError(err)
	}
	out.AppliedRevision = row.AppliedRevision
	if row.ReportedAt.Valid {
		t := row.ReportedAt.Time.UTC()
		out.ReportedAt = &t
	}
	return out, nil
}

func (s *adminStore) SaveOpsAlertReceipt(ctx context.Context, executor string, revision int64, at time.Time) (a.OpsAlertPolicyReceipt, error) {
	out := a.OpsAlertPolicyReceipt{Executor: executor, AppliedRevision: revision}
	reportedAt, err := s.q.SaveOpsAlertReceipt(ctx, db.SaveOpsAlertReceiptParams{
		Executor:        executor,
		AppliedRevision: revision,
		ReportedAt:      pgTimestamptz(at),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return a.OpsAlertPolicyReceipt{}, a.ErrConflict
	}
	if err != nil {
		return out, adminError(err)
	}
	if reportedAt.Valid {
		t := reportedAt.Time.UTC()
		out.ReportedAt = &t
	}
	return out, nil
}
