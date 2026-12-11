package postgres

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/StuHelper/stuhelper-platform/outbox"
	"github.com/StuHelper/stuhelper-platform/policy"
	"github.com/StuHelper/stuhelper-platform/postgres/internal/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

var platformOutbox = func() *outbox.Queue {
	q, err := outbox.New("platform")
	if err != nil {
		panic(err)
	}
	return q
}()

// PolicyRepository uses the platform runtime pool. The LISTEN connection is
// dedicated so notifications work even with a single pooled connection.
type PolicyRepository struct {
	Pool *pgxpool.Pool
}

func (r PolicyRepository) Effective(ctx context.Context, target policy.Target) (policy.Persisted, error) {
	return (policyReader{db.New(r.Pool)}).Effective(ctx, target)
}

func (r PolicyRepository) EffectiveBatch(ctx context.Context, school string, keys []string) (map[string]policy.Persisted, error) {
	if len(keys) == 0 {
		return map[string]policy.Persisted{}, nil
	}
	rows, err := db.New(r.Pool).PolicyEffectiveBatch(ctx, db.PolicyEffectiveBatchParams{
		PolicyKeys: keys,
		SchoolID:   school,
	})
	if err != nil {
		return nil, err
	}
	out := make(map[string]policy.Persisted, len(rows))
	for _, row := range rows {
		out[row.PolicyKey] = policy.Persisted{
			Target:   policy.Target{Key: row.PolicyKey, SchoolID: row.SchoolID},
			Revision: policy.Revision{Revision: row.Revision, Value: row.ValueJson},
		}
	}
	return out, nil
}

func (r PolicyRepository) History(ctx context.Context, t policy.Target, before int64, limit int) ([]policy.Revision, error) {
	rows, err := db.New(r.Pool).PolicyHistory(ctx, db.PolicyHistoryParams{
		PolicyKey: t.Key, SchoolID: t.SchoolID, BeforeRevision: before, PageSize: int32(limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]policy.Revision, 0, len(rows))
	for _, v := range rows {
		out = append(out, policy.Revision{Revision: v.Revision, Value: v.ValueJson, PreviousValue: v.PreviousValue,
			UpdatedBy: v.UpdatedBy, Reason: v.Reason, UpdatedAt: v.UpdatedAt.Time})
	}
	return out, nil
}

func (r PolicyRepository) Transact(ctx context.Context, apply func(policy.Transaction) error) error {
	return pgx.BeginTxFunc(ctx, r.Pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		q := db.New(tx)
		return apply(policyTx{policyReader: policyReader{q}, tx: tx})
	})
}

func (r PolicyRepository) Listen(ctx context.Context, change func(string)) error {
	conn, err := pgx.ConnectConfig(ctx, r.Pool.Config().ConnConfig.Copy())
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, "LISTEN stuhelper_policy_changed"); err != nil {
		return err
	}
	change("")
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		change(n.Payload)
	}
}

type policyReader struct{ q *db.Queries }

func (r policyReader) Effective(ctx context.Context, t policy.Target) (policy.Persisted, error) {
	row, err := r.q.PolicyEffective(ctx, db.PolicyEffectiveParams{PolicyKey: t.Key, SchoolID: t.SchoolID})
	if err != nil {
		return policy.Persisted{}, missingPolicyRow(err)
	}
	return policy.Persisted{Target: policy.Target{Key: t.Key, SchoolID: row.SchoolID},
		Revision: policy.Revision{Revision: row.Revision, Value: row.ValueJson}}, nil
}

type policyTx struct {
	policyReader
	tx pgx.Tx
}

func (tx policyTx) Lock(ctx context.Context, actor, idem, key string) error {
	if err := tx.q.PolicyLockRequest(ctx, db.PolicyLockRequestParams{Actor: actor, RequestKey: idem}); err != nil {
		return err
	}
	return tx.q.PolicyLockKey(ctx, key)
}

func (tx policyTx) Request(ctx context.Context, actor, key string) (string, policy.Current, error) {
	var result policy.Current
	row, err := tx.q.PolicyRequest(ctx, db.PolicyRequestParams{Actor: actor, RequestKey: key})
	if err != nil {
		return "", result, missingPolicyRow(err)
	}
	err = json.Unmarshal(row.Result, &result)
	return row.Digest, result, err
}

func (tx policyTx) Revision(ctx context.Context, t policy.Target, revision int64) (policy.Revision, error) {
	v, err := tx.q.PolicyRevision(ctx, db.PolicyRevisionParams{PolicyKey: t.Key, SchoolID: t.SchoolID, Revision: revision})
	if err != nil {
		return policy.Revision{}, missingPolicyRow(err)
	}
	return policy.Revision{Revision: v.Revision, Value: v.ValueJson, PreviousValue: v.PreviousValue,
		UpdatedBy: v.UpdatedBy, Reason: v.Reason, UpdatedAt: v.UpdatedAt.Time}, nil
}

func (tx policyTx) Save(ctx context.Context, t policy.Target, v policy.Revision, record policy.MutationRecord) error {
	at := pgtype.Timestamptz{Time: v.UpdatedAt, Valid: true}
	if err := tx.q.PolicySaveCurrent(ctx, db.PolicySaveCurrentParams{PolicyKey: t.Key, SchoolID: t.SchoolID, ValueJson: v.Value,
		Revision: v.Revision, UpdatedBy: v.UpdatedBy, Reason: v.Reason, UpdatedAt: at}); err != nil {
		return err
	}
	if err := tx.q.PolicyInsertRevision(ctx, db.PolicyInsertRevisionParams{PolicyKey: t.Key, SchoolID: t.SchoolID, Revision: v.Revision,
		ValueJson: v.Value, PreviousValue: v.PreviousValue, UpdatedBy: v.UpdatedBy, Reason: v.Reason, UpdatedAt: at}); err != nil {
		return err
	}
	response, err := json.Marshal(record.Result)
	if err != nil {
		return err
	}
	if err := tx.q.PolicyInsertRequest(ctx, db.PolicyInsertRequestParams{Actor: record.Actor, RequestKey: record.IdempotencyKey,
		Digest: record.Digest, Result: response, CreatedAt: at}); err != nil {
		return err
	}
	school := t.SchoolID
	if school == "" {
		school = "*"
	}
	audit, err := json.Marshal(struct {
		Revision int64           `json:"revision"`
		Previous json.RawMessage `json:"previous_value"`
		Current  json.RawMessage `json:"value"`
	}{v.Revision, v.PreviousValue, v.Value})
	if err != nil {
		return err
	}
	if err := tx.q.PolicyInsertAudit(ctx, db.PolicyInsertAuditParams{Actor: record.Actor, Action: record.Action,
		Target: t.Key, Data: audit, CreatedAt: at, School: school, Module: record.Module, Reason: v.Reason}); err != nil {
		return err
	}
	aggregateID := "policy:" + t.Key
	if t.SchoolID != "" {
		aggregateID += ":" + t.SchoolID
	}
	eventPayload, err := json.Marshal(struct {
		Key      string `json:"key"`
		SchoolID string `json:"school_id,omitempty"`
		Revision int64  `json:"revision"`
		Source   string `json:"source"`
		Action   string `json:"action"`
	}{t.Key, t.SchoolID, v.Revision, record.Result.Source, record.Action})
	if err != nil {
		return err
	}
	if _, err := platformOutbox.Enqueue(ctx, tx.tx, outbox.Event{
		Topic:       "platform.policy.changed",
		AggregateID: aggregateID,
		Revision:    v.Revision,
		Payload:     eventPayload,
	}); err != nil {
		return err
	}
	return tx.q.PolicyNotify(ctx, t.Key)
}

func missingPolicyRow(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return policy.ErrNotFound
	}
	return err
}
