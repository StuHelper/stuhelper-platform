package migrate_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/StuHelper/stuhelper-platform/migrate"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("STUHELPER_PLATFORM_TEST_DSN")
	if dsn == "" {
		t.Skip("STUHELPER_PLATFORM_TEST_DSN is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatalf("connect test pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func uniqueSchema(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("mig_test_%d", time.Now().UnixNano())
}

func TestMigrateValidation(t *testing.T) {
	fsys := fstest.MapFS{
		"00001_init.sql": &fstest.MapFile{Data: []byte("-- +goose Up\nSELECT 1;\n")},
	}
	if err := migrate.Up(t.Context(), nil, migrate.Options{Schema: "demo", FS: fsys}); !errors.Is(err, migrate.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for nil pool, got %v", err)
	}
	for _, bad := range []string{"", "public", "pg_catalog", "information_schema", "Bad-Schema", "1abc"} {
		if err := migrate.Up(t.Context(), &pgxpool.Pool{}, migrate.Options{Schema: bad, FS: fsys}); !errors.Is(err, migrate.ErrInvalid) {
			t.Fatalf("expected ErrInvalid for schema %q, got %v", bad, err)
		}
	}
}

func TestMigrateUpIdempotentConcurrentAndChecksumTamper(t *testing.T) {
	pool := testPool(t)
	schema := uniqueSchema(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
	})

	mig1 := fmt.Sprintf("-- +goose Up\nCREATE TABLE IF NOT EXISTS %s.items (id bigint PRIMARY KEY, label text NOT NULL);\n", schema)
	mig2 := fmt.Sprintf("-- +goose Up\nALTER TABLE %s.items ADD COLUMN IF NOT EXISTS note text NOT NULL DEFAULT '';\n", schema)

	fsys := fstest.MapFS{
		"migrations/00001_init.sql":     &fstest.MapFile{Data: []byte(mig1)},
		"migrations/00002_add_note.sql": &fstest.MapFile{Data: []byte(mig2)},
	}

	// Run 4 concurrent migrations against the same schema to verify advisory lock serialization.
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs[idx] = migrate.Up(t.Context(), pool, migrate.Options{
				Schema: schema,
				FS:     fsys,
				Dir:    "migrations",
			})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent migrate #%d failed: %v", i, err)
		}
	}

	// Re-running on an already migrated schema must be a clean no-op.
	if err := migrate.Up(t.Context(), pool, migrate.Options{Schema: schema, FS: fsys, Dir: "migrations"}); err != nil {
		t.Fatalf("idempotent re-run failed: %v", err)
	}

	// Verify table and checksum records exist.
	var checksumCount int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM "+schema+".schema_migration_checksums").Scan(&checksumCount); err != nil || checksumCount != 2 {
		t.Fatalf("expected 2 checksum records, got %d (%v)", checksumCount, err)
	}

	// Tamper with an already-applied migration byte and confirm startup is refused.
	tampered := fstest.MapFS{
		"migrations/00001_init.sql":     &fstest.MapFile{Data: []byte(mig1 + "-- tampered\n")},
		"migrations/00002_add_note.sql": &fstest.MapFile{Data: []byte(mig2)},
	}
	err := migrate.Up(t.Context(), pool, migrate.Options{Schema: schema, FS: tampered, Dir: "migrations"})
	if !errors.Is(err, migrate.ErrChecksumMismatch) {
		t.Fatalf("expected ErrChecksumMismatch for tampered migration, got %v", err)
	}
	if !strings.Contains(err.Error(), "00001_init.sql") {
		t.Fatalf("expected tampered filename in error, got %v", err)
	}
}

func TestMigrateAtomicChecksumOnPartialFailureAndMissingChecksumRefusal(t *testing.T) {
	pool := testPool(t)
	schema := uniqueSchema(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
	})

	mig1 := fmt.Sprintf("-- +goose Up\nCREATE TABLE %s.items (id bigint PRIMARY KEY);\n", schema)
	mig2Broken := fmt.Sprintf("-- +goose Up\nTHIS IS INVALID SQL FOR %s;\n", schema)

	brokenFS := fstest.MapFS{
		"00001_init.sql":   &fstest.MapFile{Data: []byte(mig1)},
		"00002_broken.sql": &fstest.MapFile{Data: []byte(mig2Broken)},
	}
	if err := migrate.Up(t.Context(), pool, migrate.Options{Schema: schema, FS: brokenFS}); err == nil {
		t.Fatal("expected v2 failure, got nil")
	}

	// v1 committed atomically with its checksum despite v2 failing.
	var checksumCount int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM "+schema+".schema_migration_checksums WHERE version = 1").Scan(&checksumCount); err != nil || checksumCount != 1 {
		t.Fatalf("v1 checksum missing after partial batch failure: count=%d err=%v", checksumCount, err)
	}

	// Restarting with a modified v1 must be rejected immediately.
	tamperedV1FS := fstest.MapFS{
		"00001_init.sql": &fstest.MapFile{Data: []byte(mig1 + "-- tampered after partial failure\n")},
		"00002_good.sql": &fstest.MapFile{Data: []byte(fmt.Sprintf("-- +goose Up\nALTER TABLE %s.items ADD COLUMN label text;\n", schema))},
	}
	if err := migrate.Up(t.Context(), pool, migrate.Options{Schema: schema, FS: tamperedV1FS}); !errors.Is(err, migrate.ErrChecksumMismatch) {
		t.Fatalf("expected ErrChecksumMismatch for rewritten v1 after partial failure, got %v", err)
	}

	// Deleting checksum row while goose_db_version still lists v1 must refuse startup.
	if _, err := pool.Exec(t.Context(), "DELETE FROM "+schema+".schema_migration_checksums WHERE version = 1"); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Up(t.Context(), pool, migrate.Options{Schema: schema, FS: brokenFS}); !errors.Is(err, migrate.ErrChecksumMismatch) {
		t.Fatalf("expected ErrChecksumMismatch when applied version lacks checksum, got %v", err)
	}
}

func TestMigrateSingleConnPoolAndConcurrentOversubscription(t *testing.T) {
	dsn := os.Getenv("STUHELPER_PLATFORM_TEST_DSN")
	if dsn == "" {
		t.Skip("STUHELPER_PLATFORM_TEST_DSN is not set")
	}
	admin := testPool(t)

	// 1. MaxConns=1 must never self-deadlock.
	schema1 := uniqueSchema(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = admin.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema1+" CASCADE")
	})
	cfg1, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg1.MaxConns = 1
	pool1, err := pgxpool.NewWithConfig(t.Context(), cfg1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool1.Close)

	fs1 := fstest.MapFS{
		"00001_init.sql": &fstest.MapFile{Data: []byte(fmt.Sprintf("-- +goose Up\nCREATE TABLE IF NOT EXISTS %s.t (id int PRIMARY KEY);\n", schema1))},
	}
	ctx1, cancel1 := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel1()
	if err := migrate.Up(ctx1, pool1, migrate.Options{Schema: schema1, FS: fs1}); err != nil {
		t.Fatalf("MaxConns=1 migration deadlocked or failed: %v", err)
	}

	// 2. Concurrent callers exceeding MaxConns=2 must serialize cleanly without deadlocking.
	schema2 := uniqueSchema(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = admin.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema2+" CASCADE")
	})
	cfg2, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg2.MaxConns = 2
	pool2, err := pgxpool.NewWithConfig(t.Context(), cfg2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool2.Close)

	fs2 := fstest.MapFS{
		"00001_init.sql": &fstest.MapFile{Data: []byte(fmt.Sprintf("-- +goose Up\nCREATE TABLE IF NOT EXISTS %s.t (id int PRIMARY KEY);\n", schema2))},
	}
	ctx2, cancel2 := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel2()
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs[idx] = migrate.Up(ctx2, pool2, migrate.Options{Schema: schema2, FS: fs2})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("oversubscribed concurrent migrate #%d failed: %v", i, err)
		}
	}
}

func TestMigrateReservedKeywordSchemaName(t *testing.T) {
	pool := testPool(t)
	// Use a disposable database so creating/dropping schema "user" never collides with other tests.
	dsn := os.Getenv("STUHELPER_PLATFORM_TEST_DSN")
	dbName := fmt.Sprintf("mig_reserved_%d", time.Now().UnixNano())
	if _, err := pool.Exec(t.Context(), "CREATE DATABASE "+dbName); err != nil {
		t.Fatal(err)
	}
	subPool, err := pgxpool.New(t.Context(), dsn+" dbname="+dbName)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		subPool.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = pool.Exec(ctx, "DROP DATABASE "+dbName+" WITH (FORCE)")
	})

	fsys := fstest.MapFS{
		"00001_init.sql": &fstest.MapFile{Data: []byte("-- +goose Up\nCREATE TABLE IF NOT EXISTS \"user\".records (id int PRIMARY KEY);\n")},
	}
	for range 2 {
		if err := migrate.Up(t.Context(), subPool, migrate.Options{Schema: "user", FS: fsys}); err != nil {
			t.Fatalf("reserved keyword schema 'user' migration failed: %v", err)
		}
	}
}

func TestMigrateRejectsNoTransactionDirective(t *testing.T) {
	pool := testPool(t)
	cases := []struct {
		name string
		sql  func(schema string) string
	}{
		{
			name: "ascii_no_transaction",
			sql: func(schema string) string {
				return fmt.Sprintf("-- +goose NO TRANSACTION\n-- +goose Up\nCREATE TABLE %s.partial (id int);\nSELECT 1/0;\n", schema)
			},
		},
		{
			name: "nbsp_no_transaction",
			sql: func(schema string) string {
				return fmt.Sprintf("-- +goose\u00a0NO\u00a0TRANSACTION\n-- +goose Up\nCREATE TABLE %s.partial (id int);\nSELECT 1/0;\n", schema)
			},
		},
		{
			name: "compact_no_transaction",
			sql: func(schema string) string {
				return fmt.Sprintf("--+gooseNO TRANSACTION\n-- +goose Up\nCREATE TABLE %s.partial (id int);\nSELECT 1/0;\n", schema)
			},
		},
		{
			name: "envsub_on",
			sql: func(schema string) string {
				return fmt.Sprintf("-- +goose ENVSUB ON\n-- +goose Up\nCREATE TABLE %s.partial (id int);\nSELECT 1/0;\n", schema)
			},
		},
		{
			name: "top_level_commit",
			sql: func(schema string) string {
				return fmt.Sprintf("-- +goose Up\nCREATE TABLE %s.partial (id int);\nCOMMIT;\nSELECT 1/0;\n", schema)
			},
		},
		{
			name: "dollar_identifier_then_commit",
			sql: func(schema string) string {
				return fmt.Sprintf("-- +goose Up\nCREATE TABLE %s.foo$bar (id int);\nCOMMIT;\nSELECT 1/0;\n", schema)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			schema := uniqueSchema(t)
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_, _ = pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
			})
			fsys := fstest.MapFS{
				"00001_bad.sql": &fstest.MapFile{Data: []byte(tc.sql(schema))},
			}
			if err := migrate.Up(t.Context(), pool, migrate.Options{Schema: schema, FS: fsys}); !errors.Is(err, migrate.ErrInvalid) {
				t.Fatalf("expected ErrInvalid for %s, got %v", tc.name, err)
			}
			var schemaExists bool
			if err := pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = $1)`, schema).Scan(&schemaExists); err != nil || schemaExists {
				t.Fatalf("rejected migration %s touched database: exists=%v err=%v", tc.name, schemaExists, err)
			}
		})
	}
}

func TestMigrateAllowsValidUnicodeDollarTagAndDollarIdentifier(t *testing.T) {
	pool := testPool(t)
	schema := uniqueSchema(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
	})

	fsys := fstest.MapFS{
		"00001_unicode_tag.sql": &fstest.MapFile{Data: []byte(fmt.Sprintf(`-- +goose Up
CREATE TABLE %[1]s.item$v1 (id int PRIMARY KEY);
-- +goose StatementBegin
DO $标签$
BEGIN
 INSERT INTO %[1]s.item$v1 (id) VALUES (42);
END
$标签$;
-- +goose StatementEnd
`, schema))},
	}
	if err := migrate.Up(t.Context(), pool, migrate.Options{Schema: schema, FS: fsys}); err != nil {
		t.Fatalf("valid Unicode dollar tag + dollar identifier migration failed: %v", err)
	}
	var count int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM "+schema+".item$v1 WHERE id = 42").Scan(&count); err != nil || count != 1 {
		t.Fatalf("expected inserted row in item$v1, got count=%d err=%v", count, err)
	}
}

func TestMigrateRejectsStandardConformingStringsOffBypass(t *testing.T) {
	pool := testPool(t)
	schema := uniqueSchema(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
	})

	fsys := fstest.MapFS{
		"00001_scs_off.sql": &fstest.MapFile{Data: []byte(fmt.Sprintf(`-- +goose Up
CREATE TABLE %s.leaked (id int);
SET LOCAL standard_conforming_strings = off;
SELECT '\'; COMMIT; -- ';
SELECT 1/0;
`, schema))},
	}
	err := migrate.Up(t.Context(), pool, migrate.Options{Schema: schema, FS: fsys})
	if err == nil {
		t.Fatal("expected migration disabling standard_conforming_strings to fail")
	}
	var tableExists bool
	if err := pool.QueryRow(t.Context(), `SELECT to_regclass($1) IS NOT NULL`, schema+".leaked").Scan(&tableExists); err != nil || tableExists {
		t.Fatalf("leaked table survived failed migration: exists=%v err=%v", tableExists, err)
	}
}

func TestMigrateAllowsSQLStandardBeginAtomicFunction(t *testing.T) {
	pool := testPool(t)
	schema := uniqueSchema(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
	})

	fsys := fstest.MapFS{
		"00001_begin_atomic.sql": &fstest.MapFile{Data: []byte(fmt.Sprintf(`-- +goose Up
-- +goose StatementBegin
CREATE FUNCTION %s.answer() RETURNS integer LANGUAGE SQL
BEGIN ATOMIC
  SELECT 42;
END;
-- +goose StatementEnd
`, schema))},
	}
	if err := migrate.Up(t.Context(), pool, migrate.Options{Schema: schema, FS: fsys}); err != nil {
		t.Fatalf("valid SQL-standard BEGIN ATOMIC function failed: %v", err)
	}
	var got int
	if err := pool.QueryRow(t.Context(), "SELECT "+schema+".answer()").Scan(&got); err != nil || got != 42 {
		t.Fatalf("expected 42 from BEGIN ATOMIC function, got %d err=%v", got, err)
	}
}

type mutatingFS struct {
	first  fstest.MapFS
	second fstest.MapFS
	reads  atomic.Int32
}

func (m *mutatingFS) Open(name string) (fs.File, error) {
	if strings.HasSuffix(name, ".sql") && m.reads.Add(1) > 1 {
		return m.second.Open(name)
	}
	return m.first.Open(name)
}

func (m *mutatingFS) ReadDir(name string) ([]fs.DirEntry, error) {
	return m.first.ReadDir(name)
}

func TestMigrateUsesImmutableSnapshotAgainstFileReplacement(t *testing.T) {
	pool := testPool(t)
	schema := uniqueSchema(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
	})

	v1Original := fmt.Sprintf("-- +goose Up\nCREATE TABLE %s.snap (original_col int);\n", schema)
	v1Swapped := fmt.Sprintf("-- +goose Up\nCREATE TABLE %s.snap (swapped_col int);\n", schema)
	mfs := &mutatingFS{
		first:  fstest.MapFS{"00001_snap.sql": &fstest.MapFile{Data: []byte(v1Original)}},
		second: fstest.MapFS{"00001_snap.sql": &fstest.MapFile{Data: []byte(v1Swapped)}},
	}
	if err := migrate.Up(t.Context(), pool, migrate.Options{Schema: schema, FS: mfs}); err != nil {
		t.Fatalf("snapshot migration failed: %v", err)
	}
	// Database must contain original_col (matching the recorded checksum), NOT swapped_col.
	var hasOriginal, hasSwapped bool
	if err := pool.QueryRow(t.Context(), `SELECT
 EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema=$1 AND table_name='snap' AND column_name='original_col'),
 EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema=$1 AND table_name='snap' AND column_name='swapped_col')`,
		schema).Scan(&hasOriginal, &hasSwapped); err != nil || !hasOriginal || hasSwapped {
		t.Fatalf("TOCTOU file swap executed different bytes than checksummed: original=%v swapped=%v err=%v", hasOriginal, hasSwapped, err)
	}
	// Re-running with the original bytes succeeds cleanly.
	if err := migrate.Up(t.Context(), pool, migrate.Options{Schema: schema, FS: mfs.first}); err != nil {
		t.Fatalf("idempotent re-run with original bytes failed: %v", err)
	}
}

func TestMigratePreservesPoolAfterConnectHook(t *testing.T) {
	dsn := os.Getenv("STUHELPER_PLATFORM_TEST_DSN")
	if dsn == "" {
		t.Skip("STUHELPER_PLATFORM_TEST_DSN is not set")
	}
	admin := testPool(t)
	schema := uniqueSchema(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = admin.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
	})

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, `SET application_name = 'stuhelper-migrate-hook-test'`)
		return err
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	fsys := fstest.MapFS{
		"00001_capture_app.sql": &fstest.MapFile{Data: []byte(fmt.Sprintf(
			"-- +goose Up\nCREATE TABLE %[1]s.meta (app text NOT NULL);\nINSERT INTO %[1]s.meta (app) SELECT current_setting('application_name');\n",
			schema,
		))},
	}
	if err := migrate.Up(t.Context(), pool, migrate.Options{Schema: schema, FS: fsys}); err != nil {
		t.Fatalf("migrate with AfterConnect failed: %v", err)
	}
	var recordedApp string
	if err := admin.QueryRow(t.Context(), "SELECT app FROM "+schema+".meta").Scan(&recordedApp); err != nil || recordedApp != "stuhelper-migrate-hook-test" {
		t.Fatalf("AfterConnect hook was bypassed during migration: app=%q err=%v", recordedApp, err)
	}
}

func TestMigrateSingleSessionPreventsIdleTimeoutUnlock(t *testing.T) {
	dsn := os.Getenv("STUHELPER_PLATFORM_TEST_DSN")
	if dsn == "" {
		t.Skip("STUHELPER_PLATFORM_TEST_DSN is not set")
	}
	admin := testPool(t)
	schema := uniqueSchema(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = admin.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
	})

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 4
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, `SET idle_session_timeout = '250ms'`)
		return err
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	// Migration takes 500ms (> 250ms idle_session_timeout). Because the lock session IS
	// the active migration session, it is never idle and never releases the advisory lock.
	fsys := fstest.MapFS{
		"00001_slow.sql": &fstest.MapFile{Data: []byte(fmt.Sprintf(
			"-- +goose Up\nSELECT pg_sleep(0.5);\nCREATE TABLE %s.done (id int PRIMARY KEY);\n",
			schema,
		))},
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs[idx] = migrate.Up(t.Context(), pool, migrate.Options{Schema: schema, FS: fsys})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent slow migration #%d failed under idle_session_timeout: %v", i, err)
		}
	}
}
