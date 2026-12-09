package postgres_test

import (
	"errors"
	"testing"

	a "github.com/StuHelper/stuhelper-platform/admin"
)

func TestOpsAlertPolicyRevisionAndExecutorReceipt(t *testing.T) {
	s, repo := service(t)
	s.OpsAlertExecutors = []string{"host-a", "host-b"}
	initial, err := s.OpsAlertPolicy(ctx, boss)
	if err != nil || initial.Policy.Revision != 0 || initial.Policy.CooldownSeconds != nil || len(initial.Executors) != 2 {
		t.Fatalf("unexpected unpublished policy: %+v, %v", initial, err)
	}
	_, err = s.OpsAlertPolicy(ctx, member)
	deny(t, err)
	first := a.OpsAlertPolicyWrite{Revision: 0, CooldownSeconds: 120}
	published, err := s.ReplaceOpsAlertPolicy(ctx, boss, "alert-first", first)
	if err != nil || published.Revision != 1 || published.CooldownSeconds == nil || *published.CooldownSeconds != 120 {
		t.Fatalf("publish: %+v, %v", published, err)
	}
	replayed, err := s.ReplaceOpsAlertPolicy(ctx, boss, "alert-first", first)
	if err != nil || replayed.Revision != published.Revision {
		t.Fatalf("replay: %+v, %v", replayed, err)
	}
	if _, err := s.ReplaceOpsAlertPolicy(ctx, boss, "alert-stale", first); !errors.Is(err, a.ErrConflict) {
		t.Fatalf("stale write: %v", err)
	}
	if _, err := s.ReplaceOpsAlertPolicy(ctx, boss, "alert-first", a.OpsAlertPolicyWrite{CooldownSeconds: 121}); !errors.Is(err, a.ErrConflict) {
		t.Fatalf("same key with changed input: %v", err)
	}
	if _, err := s.WorkerOpsAlertPolicy(ctx, "unregistered"); !errors.Is(err, a.ErrForbidden) {
		t.Fatalf("unregistered worker: %v", err)
	}
	got, err := s.WorkerOpsAlertPolicy(ctx, "host-a")
	if err != nil || got.Revision != published.Revision {
		t.Fatalf("pull: %+v, %v", got, err)
	}
	if _, err := s.AcknowledgeOpsAlertPolicy(ctx, "host-a", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AcknowledgeOpsAlertPolicy(ctx, "host-b", 2); !errors.Is(err, a.ErrConflict) {
		t.Fatalf("acknowledged an unpublished revision: %v", err)
	}
	if _, err := s.ReplaceOpsAlertPolicy(ctx, boss, "alert-second", a.OpsAlertPolicyWrite{Revision: 1, CooldownSeconds: 180}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AcknowledgeOpsAlertPolicy(ctx, "host-a", 2); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AcknowledgeOpsAlertPolicy(ctx, "host-a", 1); !errors.Is(err, a.ErrConflict) {
		t.Fatalf("stale receipt replaced newer state: %v", err)
	}
	state, err := s.OpsAlertPolicy(ctx, boss)
	if err != nil || state.Executors[0].AppliedRevision != 2 || state.Executors[1].AppliedRevision != 0 {
		t.Fatalf("receipts crossed executor scope: %+v, %v", state, err)
	}
	var revisions, events, audits int
	err = repo.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM platform.ops_alert_policy_revisions),
		(SELECT count(*) FROM platform.outbox_events WHERE topic='platform.ops_alert_policy.changed'),
		(SELECT count(*) FROM platform.audit WHERE action=$1)`, a.OpsAlertPolicyCapability).Scan(&revisions, &events, &audits)
	if err != nil || revisions != 2 || events != 2 || audits != 2 {
		t.Fatalf("published=%d outbox=%d audit=%d: %v", revisions, events, audits, err)
	}
}
