// Package migrate runs per-schema PostgreSQL 18 SQL migrations using pressly/goose/v3
// with schema-scoped advisory locking and SHA-256 tamper verification.
package migrate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/database"
)

var (
	ErrInvalid          = errors.New("invalid migration options")
	ErrChecksumMismatch = errors.New("applied migration checksum mismatch")
)

var (
	schemaNameRe = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)
	migrationRe  = regexp.MustCompile(`^(\d{5})_[a-z0-9_]+\.sql$`)
)

// validateMigrationSQL enforces that every Goose migration executes atomically inside
// Goose's managed transaction:
//  1. Whitelists only safe Goose annotations (Up, Down, StatementBegin, StatementEnd),
//     matching Goose's prefix stripping so NO TRANSACTION, ENVSUB ON, and compact
//     whitespace variants like "--+gooseNO TRANSACTION" are all rejected before execution.
//  2. Uses PostgreSQL scan.l lexical rules (including '$' inside unquoted identifiers
//     and Unicode dollar-quote tags) to reject top-level transaction control statements
//     (COMMIT, ROLLBACK, ABORT, END, BEGIN, START, PREPARE TRANSACTION).
func validateMigrationSQL(filename string, raw []byte) error {
	src := string(raw)
	for _, line := range strings.Split(src, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "--") {
			continue
		}
		lower := strings.ToLower(trimmed)
		if !strings.Contains(lower, "+goose") {
			continue
		}
		noDashes := strings.ReplaceAll(trimmed, "--", "")
		idx := strings.Index(strings.ToLower(noDashes), "+goose")
		cmd := strings.TrimSpace(noDashes[:idx] + noDashes[idx+len("+goose"):])
		if strings.Contains(strings.ToLower(cmd), "+goose") {
			return fmt.Errorf("%w: migration %q contains multiple +goose annotations on one line", ErrInvalid, filename)
		}
		switch strings.ToLower(cmd) {
		case "up", "down", "statementbegin", "statementend":
			// Allowed transactional annotations.
		default:
			return fmt.Errorf("%w: migration %q uses forbidden +goose annotation %q", ErrInvalid, filename, cmd)
		}
	}

	// Scan top-level SQL statements outside comments, quoted literals, and dollar-quoted blocks.
	i := 0
	n := len(src)
	atStmtStart := true
	prevWasPrepare := false
	beginAtomicDepth := 0
	for i < n {
		c := src[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v' {
			i++
			continue
		}
		if c >= 0x80 {
			r, size := utf8.DecodeRuneInString(src[i:])
			if unicode.IsSpace(r) {
				i += size
				continue
			}
		}
		// Line comment.
		if c == '-' && i+1 < n && src[i+1] == '-' {
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		// Block comment (PostgreSQL supports nested /* /* */ */).
		if c == '/' && i+1 < n && src[i+1] == '*' {
			depth := 1
			i += 2
			for i < n && depth > 0 {
				if src[i] == '/' && i+1 < n && src[i+1] == '*' {
					depth++
					i += 2
				} else if src[i] == '*' && i+1 < n && src[i+1] == '/' {
					depth--
					i += 2
				} else {
					i++
				}
			}
			continue
		}
		// Escape string literal (E'...' / e'...' with backslash escapes).
		if (c == 'e' || c == 'E') && i+1 < n && src[i+1] == '\'' {
			atStmtStart = false
			prevWasPrepare = false
			i += 2
			for i < n {
				if src[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if src[i] == '\'' {
					if i+1 < n && src[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			continue
		}
		// Single- or double-quoted literal/identifier.
		if c == '\'' || c == '"' {
			quote := c
			atStmtStart = false
			prevWasPrepare = false
			i++
			for i < n {
				if src[i] == quote {
					if i+1 < n && src[i+1] == quote {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			continue
		}
		// Dollar-quoted string ($tag$...$tag$, supporting Unicode tags per PG scan.l).
		if c == '$' {
			if tag, ok := matchDollarTag(src[i:]); ok {
				atStmtStart = false
				prevWasPrepare = false
				i += len(tag)
				if end := strings.Index(src[i:], tag); end >= 0 {
					i += end + len(tag)
				} else {
					i = n
				}
				continue
			}
		}
		if c == ';' {
			atStmtStart = true
			prevWasPrepare = false
			i++
			continue
		}
		// Identifier / keyword token (per PostgreSQL scan.l: '$' is allowed in ident_cont).
		r, size := utf8.DecodeRuneInString(src[i:])
		if isPGIdentStart(r) {
			start := i
			i += size
			for i < n {
				nr, nsize := utf8.DecodeRuneInString(src[i:])
				if !isPGIdentCont(nr) {
					break
				}
				i += nsize
			}
			word := strings.ToUpper(src[start:i])
			if prevWasPrepare {
				prevWasPrepare = false
				if word == "TRANSACTION" {
					return fmt.Errorf("%w: migration %q contains forbidden top-level PREPARE TRANSACTION statement", ErrInvalid, filename)
				}
				continue
			}
			if word == "BEGIN" {
				if nextWord, ok := peekNextWord(src[i:]); ok && strings.EqualFold(nextWord, "ATOMIC") {
					beginAtomicDepth++
					atStmtStart = false
					continue
				}
			}
			if atStmtStart {
				switch word {
				case "COMMIT", "ROLLBACK", "ABORT", "BEGIN", "START":
					return fmt.Errorf("%w: migration %q contains forbidden top-level transaction control statement %q", ErrInvalid, filename, word)
				case "END":
					if beginAtomicDepth > 0 {
						beginAtomicDepth--
					} else {
						return fmt.Errorf("%w: migration %q contains forbidden top-level transaction control statement %q", ErrInvalid, filename, word)
					}
				case "PREPARE":
					prevWasPrepare = true
				}
				atStmtStart = false
			}
			continue
		}
		atStmtStart = false
		prevWasPrepare = false
		i += size
	}
	return nil
}

func peekNextWord(s string) (string, bool) {
	i := 0
	n := len(s)
	for i < n {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v' {
			i++
			continue
		}
		if c >= 0x80 {
			r, size := utf8.DecodeRuneInString(s[i:])
			if unicode.IsSpace(r) {
				i += size
				continue
			}
		}
		if c == '-' && i+1 < n && s[i+1] == '-' {
			i += 2
			for i < n && s[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && s[i+1] == '*' {
			depth := 1
			i += 2
			for i < n && depth > 0 {
				if s[i] == '/' && i+1 < n && s[i+1] == '*' {
					depth++
					i += 2
				} else if s[i] == '*' && i+1 < n && s[i+1] == '/' {
					depth--
					i += 2
				} else {
					i++
				}
			}
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if !isPGIdentStart(r) {
			return "", false
		}
		start := i
		i += size
		for i < n {
			nr, nsize := utf8.DecodeRuneInString(s[i:])
			if !isPGIdentCont(nr) {
				break
			}
			i += nsize
		}
		return s[start:i], true
	}
	return "", false
}

func isPGIdentStart(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_' || (r >= 0x80 && r != utf8.RuneError && !unicode.IsSpace(r))
}

func isPGIdentCont(r rune) bool {
	return isPGIdentStart(r) || (r >= '0' && r <= '9') || r == '$'
}

func isPGDollarTagCont(r rune) bool {
	return isPGIdentStart(r) || (r >= '0' && r <= '9')
}

func matchDollarTag(s string) (string, bool) {
	if len(s) < 2 || s[0] != '$' {
		return "", false
	}
	if s[1] == '$' {
		return "$$", true
	}
	r, size := utf8.DecodeRuneInString(s[1:])
	if !isPGIdentStart(r) {
		return "", false
	}
	for i := 1 + size; i < len(s); {
		if s[i] == '$' {
			return s[:i+1], true
		}
		nr, nsize := utf8.DecodeRuneInString(s[i:])
		if !isPGDollarTagCont(nr) {
			return "", false
		}
		i += nsize
	}
	return "", false
}

// Options configures schema-isolated Goose migrations.
type Options struct {
	Schema string
	FS     fs.FS
	Dir    string
}

type fileEntry struct {
	version  int64
	filename string
	sha256   string
	content  []byte
}

// snapshotFS is an immutable in-memory fs.FS built once from the exact bytes
// hashed and validated in loadMigrationFiles, eliminating TOCTOU drift between
// checksum verification and Goose execution.
type snapshotFS struct {
	entries []fileEntry
	byName  map[string][]byte
}

var (
	_ fs.ReadDirFS  = (*snapshotFS)(nil)
	_ fs.ReadFileFS = (*snapshotFS)(nil)
)

func newSnapshotFS(files []fileEntry) *snapshotFS {
	byName := make(map[string][]byte, len(files))
	for _, f := range files {
		byName[f.filename] = f.content
	}
	return &snapshotFS{entries: files, byName: byName}
}

func (s *snapshotFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	if name == "." {
		return &snapshotDir{entries: s.dirEntries()}, nil
	}
	data, ok := s.byName[name]
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return &snapshotFile{name: name, r: bytes.NewReader(data), size: int64(len(data))}, nil
}

func (s *snapshotFS) ReadFile(name string) ([]byte, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrInvalid}
	}
	data, ok := s.byName[name]
	if !ok {
		return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrNotExist}
	}
	return bytes.Clone(data), nil
}

func (s *snapshotFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if name != "." {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
	}
	return s.dirEntries(), nil
}

func (s *snapshotFS) dirEntries() []fs.DirEntry {
	out := make([]fs.DirEntry, 0, len(s.entries))
	for _, f := range s.entries {
		out = append(out, snapshotDirEntry{name: f.filename, size: int64(len(f.content))})
	}
	return out
}

type snapshotFile struct {
	name string
	r    *bytes.Reader
	size int64
}

func (f *snapshotFile) Stat() (fs.FileInfo, error) {
	return snapshotFileInfo{name: f.name, size: f.size}, nil
}
func (f *snapshotFile) Read(p []byte) (int, error) { return f.r.Read(p) }
func (f *snapshotFile) Close() error               { return nil }

type snapshotDir struct {
	entries []fs.DirEntry
	offset  int
}

func (d *snapshotDir) Stat() (fs.FileInfo, error) {
	return snapshotFileInfo{name: ".", dir: true}, nil
}
func (d *snapshotDir) Read([]byte) (int, error) { return 0, io.EOF }
func (d *snapshotDir) Close() error             { return nil }
func (d *snapshotDir) ReadDir(n int) ([]fs.DirEntry, error) {
	if n <= 0 {
		rem := d.entries[d.offset:]
		d.offset = len(d.entries)
		return rem, nil
	}
	if d.offset >= len(d.entries) {
		return nil, io.EOF
	}
	end := min(d.offset+n, len(d.entries))
	out := d.entries[d.offset:end]
	d.offset = end
	return out, nil
}

type snapshotDirEntry struct {
	name string
	size int64
}

func (e snapshotDirEntry) Name() string      { return e.name }
func (e snapshotDirEntry) IsDir() bool       { return false }
func (e snapshotDirEntry) Type() fs.FileMode { return 0 }
func (e snapshotDirEntry) Info() (fs.FileInfo, error) {
	return snapshotFileInfo{name: e.name, size: e.size}, nil
}

type snapshotFileInfo struct {
	name string
	size int64
	dir  bool
}

func (fi snapshotFileInfo) Name() string { return fi.name }
func (fi snapshotFileInfo) Size() int64  { return fi.size }
func (fi snapshotFileInfo) Mode() fs.FileMode {
	if fi.dir {
		return fs.ModeDir | 0o555
	}
	return 0o444
}
func (fi snapshotFileInfo) ModTime() time.Time { return time.Time{} }
func (fi snapshotFileInfo) IsDir() bool        { return fi.dir }
func (fi snapshotFileInfo) Sys() any           { return nil }

func validateSchema(schema string) error {
	if !schemaNameRe.MatchString(schema) || strings.HasPrefix(schema, "pg_") || schema == "public" || schema == "information_schema" {
		return fmt.Errorf("%w: invalid schema %q", ErrInvalid, schema)
	}
	return nil
}

func loadMigrationFiles(subFS fs.FS) ([]fileEntry, error) {
	entries, err := fs.ReadDir(subFS, ".")
	if err != nil {
		return nil, fmt.Errorf("%w: read migrations dir: %v", ErrInvalid, err)
	}
	var out []fileEntry
	seen := map[int64]bool{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		m := migrationRe.FindStringSubmatch(entry.Name())
		if m == nil {
			return nil, fmt.Errorf("%w: migration filename %q must match 00001_name.sql", ErrInvalid, entry.Name())
		}
		ver, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil || ver <= 0 {
			return nil, fmt.Errorf("%w: invalid migration version in %q", ErrInvalid, entry.Name())
		}
		if seen[ver] {
			return nil, fmt.Errorf("%w: duplicate migration version %d", ErrInvalid, ver)
		}
		seen[ver] = true
		raw, err := fs.ReadFile(subFS, entry.Name())
		if err != nil {
			return nil, fmt.Errorf("read migration %q: %w", entry.Name(), err)
		}
		if err := validateMigrationSQL(entry.Name(), raw); err != nil {
			return nil, err
		}
		sum := sha256.Sum256(raw)
		out = append(out, fileEntry{
			version:  ver,
			filename: entry.Name(),
			sha256:   hex.EncodeToString(sum[:]),
			content:  bytes.Clone(raw),
		})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: no SQL migration files found", ErrInvalid)
	}
	slices.SortFunc(out, func(a, b fileEntry) int {
		if a.version < b.version {
			return -1
		}
		if a.version > b.version {
			return 1
		}
		return 0
	})
	return out, nil
}

func verifyRecordedChecksums(ctx context.Context, conn *sql.Conn, schema, versionTable, checksumTable string, byVersion map[int64]fileEntry) error {
	rows, err := conn.QueryContext(ctx, "SELECT version, filename, sha256 FROM "+checksumTable+" ORDER BY version")
	if err != nil {
		return fmt.Errorf("load applied checksums: %w", err)
	}
	recorded := map[int64]string{}
	for rows.Next() {
		var ver int64
		var fname, digest string
		if err := rows.Scan(&ver, &fname, &digest); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan applied checksum: %w", err)
		}
		recorded[ver] = digest
		current, ok := byVersion[ver]
		if !ok {
			_ = rows.Close()
			return fmt.Errorf("%w: applied version %d (%s) missing from migration FS", ErrChecksumMismatch, ver, fname)
		}
		if current.sha256 != digest {
			_ = rows.Close()
			return fmt.Errorf("%w: version %d (%s) modified after apply (expected %s, got %s)", ErrChecksumMismatch, ver, current.filename, digest, current.sha256)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate applied checksums: %w", err)
	}
	_ = rows.Close()

	var versionTableExists bool
	if err := conn.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_tables WHERE schemaname = $1 AND tablename = 'goose_db_version')`,
		schema,
	).Scan(&versionTableExists); err != nil {
		return fmt.Errorf("check goose version table existence: %w", err)
	}
	if !versionTableExists {
		return nil
	}

	if _, err := conn.ExecContext(ctx, "REVOKE ALL ON TABLE "+versionTable+" FROM PUBLIC"); err != nil {
		return fmt.Errorf("lock down goose version table: %w", err)
	}

	appliedRows, err := conn.QueryContext(ctx,
		"SELECT version_id FROM "+versionTable+" WHERE is_applied AND version_id > 0 ORDER BY version_id",
	)
	if err != nil {
		return fmt.Errorf("read goose applied versions: %w", err)
	}
	defer appliedRows.Close()
	for appliedRows.Next() {
		var ver int64
		if err := appliedRows.Scan(&ver); err != nil {
			return fmt.Errorf("scan goose version: %w", err)
		}
		if _, ok := recorded[ver]; !ok {
			return fmt.Errorf("%w: applied version %d in goose_db_version is missing from schema_migration_checksums", ErrChecksumMismatch, ver)
		}
	}
	if err := appliedRows.Err(); err != nil {
		return fmt.Errorf("iterate goose versions: %w", err)
	}
	return nil
}

type storeOpCtxKey struct{}

func withStoreOp(ctx context.Context) context.Context {
	return context.WithValue(ctx, storeOpCtxKey{}, true)
}

func isStoreOp(ctx context.Context) bool {
	v, _ := ctx.Value(storeOpCtxKey{}).(bool)
	return v
}

// pinnedStdlibConn binds Goose's *sql.DB to the exact single *stdlib.Conn that
// already holds the schema advisory lock, and enforces at runtime that non-store
// migration statements only execute inside an active transaction.
// Close is a no-op because the outer *sql.Conn owns returning the connection to pgxpool.
type pinnedStdlibConn struct {
	*stdlib.Conn
	mu   sync.Mutex
	inTx bool
}

type pinnedTx struct {
	driver.Tx
	conn *pinnedStdlibConn
}

func (t *pinnedTx) Commit() error {
	defer func() {
		t.conn.mu.Lock()
		t.conn.inTx = false
		t.conn.mu.Unlock()
	}()
	return t.Tx.Commit()
}

func (t *pinnedTx) Rollback() error {
	defer func() {
		t.conn.mu.Lock()
		t.conn.inTx = false
		t.conn.mu.Unlock()
	}()
	return t.Tx.Rollback()
}

func (c *pinnedStdlibConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.Conn.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.inTx = true
	c.mu.Unlock()
	return &pinnedTx{Tx: tx, conn: c}, nil
}

func (c *pinnedStdlibConn) ExecContext(ctx context.Context, query string, argsV []driver.NamedValue) (driver.Result, error) {
	c.mu.Lock()
	inTx := c.inTx
	c.mu.Unlock()
	if !inTx && !isStoreOp(ctx) {
		return nil, fmt.Errorf("%w: non-transactional migration execution is forbidden", ErrInvalid)
	}
	res, err := c.Conn.ExecContext(ctx, query, argsV)
	if err != nil {
		return nil, err
	}
	if inTx && !isStoreOp(ctx) {
		pgc := c.Conn.Conn().PgConn()
		if pgc.ParameterStatus("standard_conforming_strings") != "on" {
			return nil, fmt.Errorf("%w: migration disabled standard_conforming_strings", ErrInvalid)
		}
		if pgc.TxStatus() != 'T' {
			return nil, fmt.Errorf("%w: migration ended outer transaction prematurely", ErrInvalid)
		}
	}
	return res, nil
}

func (c *pinnedStdlibConn) Close() error { return nil }

// pinnedConnector hands out the single locked session connection at most once.
// If the underlying PostgreSQL session terminates mid-migration (for example via
// idle_session_timeout or pg_terminate_backend), any reconnection attempt fails
// loudly instead of running unlocked DDL on a new session.
type pinnedConnector struct {
	mu        sync.Mutex
	conn      *pinnedStdlibConn
	handedOut bool
}

func (c *pinnedConnector) Connect(context.Context) (driver.Conn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.handedOut {
		return nil, errors.New("migration lock session lost; refusing to reconnect without advisory lock")
	}
	c.handedOut = true
	return c.conn, nil
}

func (c *pinnedConnector) Driver() driver.Driver { return nil }

// checksumPostgresStore implements goose's database.StoreExtender with safe
// PostgreSQL identifier quoting (supporting reserved keywords such as "user")
// and writes goose_db_version + schema_migration_checksums in the same migration
// transaction so a partially failed batch never leaves an applied version without
// its immutable checksum.
type checksumPostgresStore struct {
	schema        string
	versionTable  string
	checksumTable string
	byVersion     map[int64]fileEntry
}

var _ database.StoreExtender = (*checksumPostgresStore)(nil)

func (s *checksumPostgresStore) Tablename() string {
	return s.versionTable
}

func (s *checksumPostgresStore) TableExists(ctx context.Context, db database.DBTxConn) (bool, error) {
	var exists bool
	err := db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_tables WHERE schemaname = $1 AND tablename = 'goose_db_version')`,
		s.schema,
	).Scan(&exists)
	return exists, err
}

func (s *checksumPostgresStore) CreateVersionTable(ctx context.Context, db database.DBTxConn) error {
	_, err := db.ExecContext(withStoreOp(ctx), fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS %[1]s (
 id integer PRIMARY KEY GENERATED BY DEFAULT AS IDENTITY,
 version_id bigint NOT NULL,
 is_applied boolean NOT NULL,
 tstamp timestamp NOT NULL DEFAULT now()
);
REVOKE ALL ON TABLE %[1]s FROM PUBLIC;`, s.versionTable))
	return err
}

func (s *checksumPostgresStore) Insert(ctx context.Context, db database.DBTxConn, req database.InsertRequest) error {
	ctx = withStoreOp(ctx)
	if _, err := db.ExecContext(ctx,
		"INSERT INTO "+s.versionTable+" (version_id, is_applied) VALUES ($1, $2)",
		req.Version, true,
	); err != nil {
		return err
	}
	if req.Version > 0 {
		entry, ok := s.byVersion[req.Version]
		if !ok {
			return fmt.Errorf("%w: migration version %d missing from migration FS", ErrChecksumMismatch, req.Version)
		}
		if _, err := db.ExecContext(ctx,
			"INSERT INTO "+s.checksumTable+" (version, filename, sha256) VALUES ($1, $2, $3)",
			entry.version, entry.filename, entry.sha256,
		); err != nil {
			return fmt.Errorf("record checksum for version %d: %w", req.Version, err)
		}
	}
	return nil
}

func (s *checksumPostgresStore) Delete(ctx context.Context, db database.DBTxConn, version int64) error {
	ctx = withStoreOp(ctx)
	if _, err := db.ExecContext(ctx, "DELETE FROM "+s.versionTable+" WHERE version_id = $1", version); err != nil {
		return err
	}
	if version > 0 {
		if _, err := db.ExecContext(ctx, "DELETE FROM "+s.checksumTable+" WHERE version = $1", version); err != nil {
			return err
		}
	}
	return nil
}

func (s *checksumPostgresStore) GetMigration(ctx context.Context, db database.DBTxConn, version int64) (*database.GetMigrationResult, error) {
	var res database.GetMigrationResult
	err := db.QueryRowContext(ctx,
		"SELECT tstamp, is_applied FROM "+s.versionTable+" WHERE version_id = $1 ORDER BY tstamp DESC LIMIT 1",
		version,
	).Scan(&res.Timestamp, &res.IsApplied)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, database.ErrVersionNotFound
	}
	if err != nil {
		return nil, err
	}
	return &res, nil
}

func (s *checksumPostgresStore) GetLatestVersion(ctx context.Context, db database.DBTxConn) (int64, error) {
	var version sql.NullInt64
	if err := db.QueryRowContext(ctx, "SELECT max(version_id) FROM "+s.versionTable).Scan(&version); err != nil {
		return 0, err
	}
	if !version.Valid {
		return 0, database.ErrVersionNotFound
	}
	return version.Int64, nil
}

func (s *checksumPostgresStore) ListMigrations(ctx context.Context, db database.DBTxConn) ([]*database.ListMigrationsResult, error) {
	rows, err := db.QueryContext(ctx, "SELECT version_id, is_applied FROM "+s.versionTable+" ORDER BY id DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var results []*database.ListMigrationsResult
	for rows.Next() {
		var r database.ListMigrationsResult
		if err := rows.Scan(&r.Version, &r.IsApplied); err != nil {
			return nil, err
		}
		results = append(results, &r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

// Up applies all pending migrations for opts.Schema in strictly increasing version order.
// It acquires a single connection from pool (preserving all pgxpool hooks and credentials),
// holds a schema-scoped PostgreSQL session advisory lock on that exact session for the
// entire bootstrap, checksum verification, and Goose execution lifecycle, and records new
// version + checksum rows atomically inside each Goose migration transaction.
func Up(ctx context.Context, pool *pgxpool.Pool, opts Options) error {
	if pool == nil || opts.FS == nil {
		return fmt.Errorf("%w: pool and FS are required", ErrInvalid)
	}
	if err := validateSchema(opts.Schema); err != nil {
		return err
	}
	dir := opts.Dir
	if dir == "" {
		dir = "."
	}
	subFS, err := fs.Sub(opts.FS, dir)
	if err != nil {
		return fmt.Errorf("%w: sub fs %q: %v", ErrInvalid, dir, err)
	}
	files, err := loadMigrationFiles(subFS)
	if err != nil {
		return err
	}

	byVersion := make(map[int64]fileEntry, len(files))
	for _, f := range files {
		byVersion[f.version] = f
	}

	// Bridge pgxpool to *sql.DB solely for pressly/goose/v3 execution while preserving
	// all pool hooks (BeforeConnect, AfterConnect, PrepareConn) and credentials.
	poolDB := stdlib.OpenDBFromPool(pool)
	defer poolDB.Close()

	rawConn, err := poolDB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration session from pool: %w", err)
	}
	defer rawConn.Close()

	if _, err := rawConn.ExecContext(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 726391840201))`, opts.Schema); err != nil {
		return fmt.Errorf("acquire migration advisory lock: %w", err)
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = rawConn.ExecContext(unlockCtx, `SELECT pg_advisory_unlock(hashtextextended($1, 726391840201))`, opts.Schema)
	}()

	quotedSchema := pgx.Identifier{opts.Schema}.Sanitize()
	versionTable := quotedSchema + ".goose_db_version"
	checksumTable := quotedSchema + ".schema_migration_checksums"

	if _, err := rawConn.ExecContext(ctx, fmt.Sprintf(`
CREATE SCHEMA IF NOT EXISTS %[1]s;
REVOKE ALL ON SCHEMA %[1]s FROM PUBLIC;
CREATE TABLE IF NOT EXISTS %[2]s (
 version bigint PRIMARY KEY CHECK (version > 0),
 filename text NOT NULL,
 sha256 text NOT NULL,
 applied_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
REVOKE ALL ON TABLE %[2]s FROM PUBLIC;`, quotedSchema, checksumTable)); err != nil {
		return fmt.Errorf("bootstrap migration metadata: %w", err)
	}

	if err := verifyRecordedChecksums(ctx, rawConn, opts.Schema, versionTable, checksumTable, byVersion); err != nil {
		return err
	}

	// Enforce standard_conforming_strings=on for the migration session so PostgreSQL's
	// lexical parsing always matches our static validator, restoring the caller's setting on exit.
	var prevSCS string
	if err := rawConn.QueryRowContext(ctx, `SHOW standard_conforming_strings`).Scan(&prevSCS); err != nil {
		return fmt.Errorf("read standard_conforming_strings: %w", err)
	}
	if prevSCS != "on" {
		if _, err := rawConn.ExecContext(ctx, `SET standard_conforming_strings = on`); err != nil {
			return fmt.Errorf("enable standard_conforming_strings: %w", err)
		}
		defer func() {
			restoreCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = rawConn.ExecContext(restoreCtx, `SET standard_conforming_strings = off`)
		}()
	}

	store := &checksumPostgresStore{
		schema:        opts.Schema,
		versionTable:  versionTable,
		checksumTable: checksumTable,
		byVersion:     byVersion,
	}
	immutableFS := newSnapshotFS(files)

	// Pin Goose onto the exact same locked *stdlib.Conn so MaxConns=1 never deadlocks
	// and the lock session stays active throughout every migration statement.
	return rawConn.Raw(func(driverConn any) error {
		sc, ok := driverConn.(*stdlib.Conn)
		if !ok {
			return fmt.Errorf("unexpected driver connection type %T", driverConn)
		}
		pinnedDB := sql.OpenDB(&pinnedConnector{conn: &pinnedStdlibConn{Conn: sc}})
		pinnedDB.SetMaxOpenConns(1)
		pinnedDB.SetMaxIdleConns(1)
		defer pinnedDB.Close()

		provider, err := goose.NewProvider(
			goose.DialectCustom,
			pinnedDB,
			immutableFS,
			goose.WithStore(store),
			goose.WithVerbose(false),
		)
		if err != nil {
			return fmt.Errorf("create goose provider: %w", err)
		}
		if _, err := provider.Up(ctx); err != nil {
			return fmt.Errorf("apply goose migrations for %s: %w", opts.Schema, err)
		}
		return nil
	})
}
