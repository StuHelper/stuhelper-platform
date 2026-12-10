package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	e "github.com/StuHelper/stuhelper-platform/eligibility"
	p "github.com/StuHelper/stuhelper-platform/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestIncrementalMigrationSkipsAppliedVersionsWithoutAuditTableLock(t *testing.T) {
	repo, owner := setup(t)

	var appliedCount int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM platform.goose_db_version WHERE is_applied AND version_id > 0`).Scan(&appliedCount); err != nil || appliedCount != 3 {
		t.Fatalf("expected 3 applied goose migrations, got %d (err=%v)", appliedCount, err)
	}

	// Hold an active ACCESS SHARE lock on platform.audit via a runtime read transaction.
	// Re-running ALTER TABLE platform.audit would block waiting for ACCESS EXCLUSIVE;
	// Goose Migrate skips already-applied versions and finishes immediately.
	readTx, err := repo.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = readTx.Rollback(context.Background()) }()

	var auditCount int
	if err = readTx.QueryRow(ctx, `SELECT count(*) FROM platform.audit`).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}

	migCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if err = p.Migrate(migCtx, owner); err != nil {
		t.Fatalf("incremental Migrate blocked or failed while platform.audit was read-locked: %v", err)
	}
}

func TestIncrementalMigrationPreservesExistingSchoolRevisions(t *testing.T) {
	_, owner := setup(t)
	if _, err := owner.Exec(ctx, `DELETE FROM platform.goose_db_version WHERE version_id > 0;
DELETE FROM platform.schema_migration_checksums;
DROP TABLE platform.eligibility_revisions;
ALTER TABLE platform.admin_roles DROP COLUMN created_at;
UPDATE platform.configuration SET revision=7 WHERE singleton;
INSERT INTO platform.eligibility_rules(school,action,conditions) VALUES ('existing-school','content.enter','["content_access"]');
INSERT INTO platform.admin_roles(id,definition) VALUES ('existing-role','{}')`); err != nil {
		t.Fatal(err)
	}
	if err := p.Migrate(ctx, owner); err != nil {
		t.Fatal(err)
	}
	var revision int
	var present bool
	if err := owner.QueryRow(ctx, `SELECT revision, EXISTS(SELECT 1 FROM platform.admin_roles WHERE id='existing-role' AND created_at IS NOT NULL)
FROM platform.eligibility_revisions WHERE school='existing-school'`).Scan(&revision, &present); err != nil || revision != 7 || !present {
		t.Fatalf("upgraded data: revision=%d role=%t error=%v", revision, present, err)
	}
}

func TestMigrationAddsBaselineRevisionToExistingRules(t *testing.T) {
	repo, owner := setup(t)
	if _, err := owner.Exec(ctx, `DELETE FROM platform.goose_db_version WHERE version_id > 0;
DELETE FROM platform.schema_migration_checksums;
ALTER TABLE platform.eligibility_rules DROP COLUMN revision;
INSERT INTO platform.eligibility_rules(school,action,conditions) VALUES
('*','resources.upload','["campus_eligibility"]'),
('buaa','resources.upload','["phone_bound"]');
INSERT INTO platform.eligibility_revisions(school,revision) VALUES('buaa',7);
UPDATE platform.eligibility_revisions SET revision=3 WHERE school='*';`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := p.Migrate(t.Context(), owner); err != nil {
			t.Fatal(err)
		}
	}
	service := e.Service{Repo: repo}
	matrix, err := service.GetSchool(t.Context(), "buaa")
	rule := matrix.Rules["resources.upload"]
	if err != nil || matrix.Version != "7" || rule.Source != e.SourceSchoolOverride ||
		!slices.Equal(rule.Conditions, []e.Condition{e.Phone}) || !slices.Equal(rule.GlobalConditions, []e.Condition{e.Campus}) {
		t.Fatalf("existing global and school rules were lost: %+v, %v", rule, err)
	}
	global, err := service.Get(t.Context(), "*", "resources.upload")
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.Set(t.Context(), "admin", "global-after-migration", "*", "resources.upload", e.Change{
		ExpectedVersion: global.Version, Conditions: []e.Condition{e.Campus, e.Identity},
	})
	if err != nil {
		t.Fatal(err)
	}
	updated, err := service.Get(t.Context(), "buaa", "resources.upload")
	if err != nil || updated.Version == rule.Version {
		t.Fatalf("global baseline change did not change school action version: %+v, %v", updated, err)
	}
}

func TestResetInvalidRoleCapabilities(t *testing.T) {
	_, owner := setup(t)
	if _, err := owner.Exec(ctx, `DELETE FROM platform.goose_db_version WHERE version_id > 0;
DELETE FROM platform.schema_migration_checksums;
 INSERT INTO platform.admin_roles(id,definition) VALUES
 ('mixed','{"capabilities":["a..b","resources.manage"]}'),
 ('obsolete','{"capabilities":["legacy"]}'),('valid','{"capabilities":["catalog.maintain"]}');
 INSERT INTO platform.admin_subjects(subject,revision) VALUES ('affected',7),('unaffected',2);
 INSERT INTO platform.admin_grants VALUES ('affected','mixed','*','*','*'),('affected','obsolete','*','*','*'),('unaffected','valid','*','*','*');
 INSERT INTO platform.admin_requests VALUES ('actor','key','previous','{"capabilities":["a..b"]}',now());`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := p.Migrate(ctx, owner); err != nil {
			t.Fatal(err)
		}
	}
	var ok bool
	if err := owner.QueryRow(ctx, `SELECT
 (SELECT definition->'capabilities' FROM platform.admin_roles WHERE id='mixed')='["resources.manage"]'
 AND NOT EXISTS (SELECT 1 FROM platform.admin_roles WHERE id='obsolete')
 AND (SELECT count(*) FROM platform.admin_grants)=2
 AND (SELECT revision FROM platform.admin_subjects WHERE subject='affected')=8
 AND (SELECT revision FROM platform.admin_subjects WHERE subject='unaffected')=2
 AND (SELECT result='{}' AND digest <> 'previous' FROM platform.admin_requests WHERE key='key')`).Scan(&ok); err != nil || !ok {
		t.Fatalf("invalid role reset: ok=%v err=%v", ok, err)
	}
}

func createDisposableDB(t *testing.T, prefix string) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("STUHELPER_PLATFORM_TEST_DSN")
	if dsn == "" {
		t.Fatal("isolated PostgreSQL required")
	}
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	owner, err := pgxpool.New(ctx, dsn+" dbname="+name)
	if err != nil {
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		owner.Close()
		_, _ = admin.Exec(context.Background(), `DROP DATABASE `+name+` WITH(FORCE)`)
		admin.Close()
	})
	return owner
}

func seedLegacyDatabaseFromFixture(t *testing.T, owner *pgxpool.Pool, fixture string, maxVersion int) {
	t.Helper()
	ddl, err := os.ReadFile(filepath.Join("testdata", fixture))
	if err != nil {
		t.Fatalf("read legacy DDL fixture %s: %v", fixture, err)
	}
	if _, err := owner.Exec(ctx, string(ddl)); err != nil {
		t.Fatalf("apply legacy DDL fixture %s: %v", fixture, err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO platform.schema_migrations(version) SELECT generate_series(1, $1) ON CONFLICT DO NOTHING`, maxVersion); err != nil {
		t.Fatalf("seed legacy schema_migrations: %v", err)
	}
}

// MIGRATE-GOOSE-01: verifies lossless upgrade from BOTH the exact joint release v0.1.40
// pinned DDL (commit b5c3c110e410, migrations 1..9 where outbox_events/system_policies did not yet exist)
// AND the pre-Goose develop DDL (migrations 1..10 where outbox_events existed with 3 statuses).
func TestMigrateGooseUpgradesLegacyV0140DatabaseLosslessly(t *testing.T) {
	cases := []struct {
		name              string
		fixture           string
		maxLegacyVersion  int
		hasPreExistOutbox bool
	}{
		{name: "v0.1.40_release_1_to_9", fixture: "legacy_v0140_release_schema.ddl", maxLegacyVersion: 9, hasPreExistOutbox: false},
		{name: "pre_goose_develop_1_to_10", fixture: "legacy_v0140_schema.ddl", maxLegacyVersion: 10, hasPreExistOutbox: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			owner := createDisposableDB(t, "platform_legacy")
			seedLegacyDatabaseFromFixture(t, owner, tc.fixture, tc.maxLegacyVersion)

			t1 := time.Date(2026, 11, 1, 8, 30, 0, 0, time.UTC)
			t2 := time.Date(2026, 11, 2, 9, 45, 0, 0, time.UTC)
			if _, err := owner.Exec(ctx, `
UPDATE platform.configuration SET revision = 7 WHERE singleton;
INSERT INTO platform.eligibility_rules(school, action, conditions, revision) VALUES ('buaa', 'content.enter', '["phone_bound"]', 4);
INSERT INTO platform.eligibility_revisions(school, revision) VALUES ('buaa', 7) ON CONFLICT (school) DO UPDATE SET revision = 7;
INSERT INTO platform.admin_roles(id, definition) VALUES
 ('mixed', '{"capabilities":["a..b","resources.manage"]}'),
 ('obsolete', '{"capabilities":["legacy"]}'),
 ('valid', '{"capabilities":["catalog.maintain"]}');
INSERT INTO platform.admin_subjects(subject, revision) VALUES ('affected', 7), ('unaffected', 2);
INSERT INTO platform.admin_grants VALUES
 ('affected', 'mixed', '*', '*', '*'),
 ('affected', 'obsolete', '*', '*', '*'),
 ('unaffected', 'valid', '*', '*', '*');
INSERT INTO platform.admin_requests VALUES ('actor', 'key', 'previous', '{"capabilities":["a..b"]}', now());
INSERT INTO platform.ops_alert_policy_revisions(revision, cooldown_seconds) VALUES (1, 120), (2, 300);`); err != nil {
				t.Fatalf("seed legacy business rows: %v", err)
			}
			if _, err := owner.Exec(ctx, `INSERT INTO platform.ops_alert_policy_outbox(revision, event_id, created_at) VALUES
 (1, '11111111-1111-7111-8111-111111111111', $1),
 (2, '22222222-2222-7222-8222-222222222222', $2)`, t1, t2); err != nil {
				t.Fatalf("seed legacy ops alert outbox: %v", err)
			}
			if _, err := owner.Exec(ctx, `INSERT INTO platform.ops_alert_policy_receipts(executor, applied_revision, reported_at) VALUES ('alert-exec', 1, $1)`, t1); err != nil {
				t.Fatalf("seed legacy ops alert receipt: %v", err)
			}
			if tc.hasPreExistOutbox {
				if _, err := owner.Exec(ctx, `INSERT INTO platform.outbox_events(id, topic, aggregate_id, revision, payload, status, created_at) VALUES
 ('33333333-3333-7333-8333-333333333333', 'platform.policy.changed', 'policy:k1', 1, '{"key":"k1"}', 'delivered', $1)`, t1); err != nil {
					t.Fatalf("seed legacy shared outbox: %v", err)
				}
			}

			for range 2 {
				if err := p.Migrate(ctx, owner); err != nil {
					t.Fatalf("upgrade migrate failed: %v", err)
				}
			}

			// 1. Legacy ops_alert_policy_outbox must be dropped and all 2 rows copied into platform.outbox_events
			// with exact payload, created_at, ordering (seq ascending by revision), and existing outbox_events intact.
			var legacyExists bool
			if err := owner.QueryRow(ctx, `SELECT to_regclass('platform.ops_alert_policy_outbox') IS NOT NULL`).Scan(&legacyExists); err != nil || legacyExists {
				t.Fatalf("legacy ops_alert_policy_outbox still exists: exists=%v err=%v", legacyExists, err)
			}
			rows, err := owner.Query(ctx, `SELECT seq, id::text, topic, aggregate_id, revision, payload, status, created_at
FROM platform.outbox_events WHERE topic = $1 ORDER BY seq ASC`, p.OpsAlertPolicyChangedTopic)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			type migratedRow struct {
				seq                    int64
				id, topic, agg, status string
				rev                    int64
				payload                json.RawMessage
				createdAt              time.Time
			}
			var got []migratedRow
			for rows.Next() {
				var r migratedRow
				if err := rows.Scan(&r.seq, &r.id, &r.topic, &r.agg, &r.rev, &r.payload, &r.status, &r.createdAt); err != nil {
					t.Fatal(err)
				}
				got = append(got, r)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if len(got) != 2 {
				t.Fatalf("expected 2 migrated ops alert outbox rows, got %d (%+v)", len(got), got)
			}
			wantPayloads := []struct {
				id       string
				rev      int64
				cooldown int
				ts       time.Time
			}{
				{"11111111-1111-7111-8111-111111111111", 1, 120, t1},
				{"22222222-2222-7222-8222-222222222222", 2, 300, t2},
			}
			for i, want := range wantPayloads {
				var decoded struct {
					Revision        int64 `json:"revision"`
					CooldownSeconds int   `json:"cooldown_seconds"`
				}
				if err := json.Unmarshal(got[i].payload, &decoded); err != nil {
					t.Fatalf("row %d invalid json payload %s: %v", i, got[i].payload, err)
				}
				if got[i].id != want.id || got[i].topic != p.OpsAlertPolicyChangedTopic || got[i].agg != "ops_alert_policy" ||
					got[i].rev != want.rev || got[i].status != "pending" || !got[i].createdAt.Equal(want.ts) ||
					decoded.Revision != want.rev || decoded.CooldownSeconds != want.cooldown {
					t.Fatalf("row %d mismatch: got=%+v decoded=%+v want=%+v", i, got[i], decoded, want)
				}
			}
			if !(got[0].seq < got[1].seq) {
				t.Fatalf("migrated rows out of delivery order: seq %d >= %d", got[0].seq, got[1].seq)
			}

			var preservedReceipts int
			if err := owner.QueryRow(ctx, `SELECT count(*) FROM platform.ops_alert_policy_receipts WHERE applied_revision=1 AND executor='alert-exec'`).Scan(&preservedReceipts); err != nil || preservedReceipts != 1 {
				t.Fatalf("ops_alert_policy_receipts lost: count=%d err=%v", preservedReceipts, err)
			}
			if tc.hasPreExistOutbox {
				var preservedOutbox int
				if err := owner.QueryRow(ctx, `SELECT count(*) FROM platform.outbox_events WHERE id='33333333-3333-7333-8333-333333333333' AND status='delivered'`).Scan(&preservedOutbox); err != nil || preservedOutbox != 1 {
					t.Fatalf("pre-existing shared outbox row lost: count=%d err=%v", preservedOutbox, err)
				}
			}

			// 2. Existing eligibility rules, revisions, and role cleanups preserved accurately.
			var eligRev int64
			var roleOK bool
			if err := owner.QueryRow(ctx, `SELECT
 (SELECT revision FROM platform.eligibility_revisions WHERE school='buaa'),
 (SELECT definition->'capabilities' FROM platform.admin_roles WHERE id='mixed')='["resources.manage"]'
  AND NOT EXISTS (SELECT 1 FROM platform.admin_roles WHERE id='obsolete')
  AND (SELECT revision FROM platform.admin_subjects WHERE subject='affected')=8`).Scan(&eligRev, &roleOK); err != nil || eligRev != 7 || !roleOK {
				t.Fatalf("legacy business state corrupted: eligRev=%d roleOK=%v err=%v", eligRev, roleOK, err)
			}

			// 3. Upgraded outbox_events accepts the new 'delivering' lease status and goose metadata matches.
			if _, err := owner.Exec(ctx, `UPDATE platform.outbox_events SET status='delivering', lease_owner='w1', lease_until=now()+interval '15 seconds' WHERE id=$1`, got[0].id); err != nil {
				t.Fatalf("upgraded outbox_events rejected delivering status: %v", err)
			}
			var gooseCount, checksumCount int
			if err := owner.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM platform.goose_db_version WHERE is_applied AND version_id > 0),
 (SELECT count(*) FROM platform.schema_migration_checksums)`).Scan(&gooseCount, &checksumCount); err != nil || gooseCount != 3 || checksumCount != 3 {
				t.Fatalf("unexpected migration metadata counts: goose=%d checksum=%d err=%v", gooseCount, checksumCount, err)
			}
		})
	}
}

func TestMigrateGooseAbortsOnConflictingLegacyOutboxUUID(t *testing.T) {
	owner := createDisposableDB(t, "platform_uuid_conflict")
	seedLegacyDatabaseFromFixture(t, owner, "legacy_v0140_schema.ddl", 10)

	collidingID := "44444444-4444-7444-8444-444444444444"
	if _, err := owner.Exec(ctx, `INSERT INTO platform.ops_alert_policy_revisions(revision, cooldown_seconds) VALUES (1, 180)`); err != nil {
		t.Fatalf("seed ops alert revision: %v", err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO platform.ops_alert_policy_outbox(revision, event_id, created_at) VALUES (1, $1, now())`, collidingID); err != nil {
		t.Fatalf("seed ops alert outbox: %v", err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO platform.outbox_events(id, topic, aggregate_id, revision, payload, status, created_at)
VALUES ($1, 'platform.policy.changed', 'policy:other', 1, '{"different":true}', 'pending', now())`, collidingID); err != nil {
		t.Fatalf("seed colliding outbox row: %v", err)
	}

	if err := p.Migrate(ctx, owner); err == nil {
		t.Fatal("expected migration to abort on differing UUID collision, got nil")
	}

	// Legacy table and its row must remain intact after rollback.
	var remaining int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM platform.ops_alert_policy_outbox WHERE event_id = $1`, collidingID).Scan(&remaining); err != nil || remaining != 1 {
		t.Fatalf("legacy ops_alert_policy_outbox was lost after aborted migration: count=%d err=%v", remaining, err)
	}
}

func TestMigrateGooseWaitsForInFlightLegacyOutboxWriter(t *testing.T) {
	for _, isolation := range []string{"read committed", "repeatable read"} {
		t.Run(isolation, func(t *testing.T) {
			owner := createDisposableDB(t, "platform_inflight_legacy")
			seedLegacyDatabaseFromFixture(t, owner, "legacy_v0140_release_schema.ddl", 9)

			// Open a migration pool configured with the target default_transaction_isolation.
			migCfg := owner.Config().Copy()
			migCfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
				_, err := conn.Exec(ctx, "SET default_transaction_isolation = '"+isolation+"'")
				return err
			}
			migPool, err := pgxpool.NewWithConfig(ctx, migCfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(migPool.Close)

			// Start an in-flight legacy writer transaction holding ROW EXCLUSIVE on ops_alert_policy_outbox.
			writerTx, err := owner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = writerTx.Rollback(context.Background()) }()

			concurrentID := "55555555-5555-7555-8555-555555555555"
			if _, err := writerTx.Exec(ctx, `INSERT INTO platform.ops_alert_policy_revisions(revision, cooldown_seconds) VALUES (1, 240)`); err != nil {
				t.Fatal(err)
			}
			if _, err := writerTx.Exec(ctx, `INSERT INTO platform.ops_alert_policy_outbox(revision, event_id, created_at) VALUES (1, $1, now())`, concurrentID); err != nil {
				t.Fatal(err)
			}

			migDone := make(chan error, 1)
			go func() {
				migDone <- p.Migrate(ctx, migPool)
			}()

			// Wait until Migrate is blocked waiting for ACCESS EXCLUSIVE lock on ops_alert_policy_outbox.
			deadline := time.Now().Add(5 * time.Second)
			for {
				var waiting bool
				if err := owner.QueryRow(ctx, `
SELECT EXISTS (
 SELECT 1 FROM pg_locks l
 JOIN pg_class c ON c.oid = l.relation
 JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE n.nspname = 'platform' AND c.relname = 'ops_alert_policy_outbox'
   AND l.mode = 'AccessExclusiveLock' AND NOT l.granted
)`).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				if waiting {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("Migrate did not wait on ACCESS EXCLUSIVE lock before reading ops_alert_policy_outbox")
				}
				time.Sleep(15 * time.Millisecond)
			}

			// Commit the legacy writer; Migrate must then observe and migrate the committed row.
			if err := writerTx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-migDone; err != nil {
				t.Fatalf("Migrate failed after in-flight writer committed: %v", err)
			}

			var migratedCount int
			if err := owner.QueryRow(ctx, `SELECT count(*) FROM platform.outbox_events WHERE id = $1 AND topic = $2`, concurrentID, p.OpsAlertPolicyChangedTopic).Scan(&migratedCount); err != nil || migratedCount != 1 {
				t.Fatalf("concurrently committed legacy outbox event was lost under %s: count=%d err=%v", isolation, migratedCount, err)
			}
		})
	}
}
