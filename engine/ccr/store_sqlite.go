//go:build !js

// The host (non-js/wasm) recovery store: a local SQLite database under
// ~/.caveman/. The js/wasm build uses the in-memory store in store_wasm.go.
package ccr

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"modernc.org/sqlite"
)

// Store is a SQLite-backed recovery store.
type Store struct {
	mu          sync.Mutex
	db          *sql.DB
	maxBytes    int64
	path        string
	files       sqliteGeneration
	closed      bool
	quarantined error
	// pageCap is the max_page_count that SQLite applied. The connection hook
	// reads it for every new connection. Zero means no cap is set yet.
	pageCap atomic.Int64
	// refused holds a refusal* value. It is set when a write fails with
	// SQLITE_FULL and cleared by a later successful write.
	refused atomic.Int32
	// integrity is an integrity* value; integrityDetail holds the findings
	// that made it integrityDamaged. A damaged store refuses every write.
	integrity       atomic.Int32
	integrityDetail atomic.Pointer[string]
	logger          atomic.Pointer[slog.Logger]
	// futileReclaimAt is when a reclaim last freed nothing, guarded by mu. A
	// full store with nothing it may expire does not rescan on every write.
	futileReclaimAt time.Time
}

const (
	refusalNone int32 = iota
	refusalPageCap
	refusalDiskFull
	refusalPayloadBudget
)

// refusalMarginPages is the room, in pages, that a write needs beyond its
// payload for b-tree and index pages. A write that fails when less room than
// payload plus this margin remains below the page cap failed because of the cap.
const refusalMarginPages int64 = 64

// recordRefusal runs after a write failed with SQLITE_FULL. It decides now
// whether the page cap or the disk caused the failure, because later writes
// change the page count. Free pages below the cap count as room, because a
// write reuses them before it grows the file. If it cannot read the page
// counts, it records page_cap, because every store has a cap and the cap is
// the likely cause.
func (s *Store) recordRefusal(needed int64) {
	reason := refusalPageCap
	var pages, free, pageSize, limit int64
	if s.db.QueryRow(`PRAGMA max_page_count`).Scan(&limit) == nil &&
		s.db.QueryRow(`PRAGMA page_count`).Scan(&pages) == nil &&
		s.db.QueryRow(`PRAGMA freelist_count`).Scan(&free) == nil &&
		s.db.QueryRow(`PRAGMA page_size`).Scan(&pageSize) == nil &&
		limit > 0 && pageSize > 0 {
		remaining := (limit - pages + free) * pageSize
		if remaining >= needed+refusalMarginPages*pageSize {
			reason = refusalDiskFull
		}
	}
	s.refused.Store(reason)
}

// pageCapConnector opens connections on a driver that only this store uses.
// Its hook sets max_page_count on every new connection. The setting belongs to
// one connection and is not stored in the file, so a connection that
// database/sql replaces would otherwise have no cap. A private driver keeps the
// hook away from the other SQLite databases in the process.
type pageCapConnector struct {
	drv *sqlite.Driver
	dsn string
}

func (c *pageCapConnector) Connect(context.Context) (driver.Conn, error) {
	return c.drv.Open(c.dsn)
}

func (c *pageCapConnector) Driver() driver.Driver { return c.drv }

// testConnectionHook is set only by tests. It runs code on every new store
// connection. The package-level sqlite hook does not reach the private driver.
var testConnectionHook sqlite.ConnectionHookFn

func newPageCapConnector(dsn string, pageCap *atomic.Int64) *pageCapConnector {
	drv := &sqlite.Driver{}
	if testConnectionHook != nil {
		drv.RegisterConnectionHook(testConnectionHook)
	}
	drv.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, _ string) error {
		pages := pageCap.Load()
		if pages <= 0 {
			return nil
		}
		_, err := conn.ExecContext(context.Background(), fmt.Sprintf(`PRAGMA max_page_count=%d`, pages), nil)
		return err
	})
	return &pageCapConnector{drv: drv, dsn: dsn}
}

const DefaultMaxStorageBytes int64 = 512 << 20 // 512 MiB retained payloads

// Path is the canonical path of the database file, or ":memory:".
func (s *Store) Path() string { return s.path }

// Persistent distinguishes durable exact recovery from an in-memory test store.
func (s *Store) Persistent() bool { return s != nil && s.path != ":memory:" }

const minimumStoragePages int64 = 16

const schema = `
CREATE TABLE IF NOT EXISTS recoveries (
  handle TEXT PRIMARY KEY,
  created_at TEXT NOT NULL,
  content_type TEXT NOT NULL,
  compressor TEXT NOT NULL,
  tokens_before INTEGER NOT NULL,
  tokens_after INTEGER NOT NULL,
  original BLOB NOT NULL,
  metadata BLOB
);
CREATE TABLE IF NOT EXISTS typed_objects (
  object_id TEXT PRIMARY KEY,
  object_type TEXT NOT NULL,
  content_hash TEXT NOT NULL,
  source TEXT NOT NULL,
  created_at TEXT NOT NULL,
  repository_state TEXT NOT NULL,
  session_id TEXT NOT NULL,
  transform_version TEXT NOT NULL,
  currentness TEXT NOT NULL,
  lifecycle TEXT NOT NULL,
  dependencies_json TEXT NOT NULL,
  original_byte_length INTEGER NOT NULL,
  stored_byte_length INTEGER NOT NULL,
  data BLOB NOT NULL
);
CREATE INDEX IF NOT EXISTS typed_objects_session_created
  ON typed_objects(session_id, created_at DESC);
CREATE TABLE IF NOT EXISTS ccr_meta (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS expired_objects (
  object_id TEXT PRIMARY KEY,
  expired_at TEXT NOT NULL
) WITHOUT ROWID;`

// ownerIndexSQL supports the dedup owner lookup. It only covers full copies
// of repository maps, the one type PutObject deduplicates: an index over every
// full row would cost tens of MiB on a large store, all of it counted against
// the page cap. It must run after ensureDataRefColumn.
const ownerIndexSQL = `CREATE INDEX IF NOT EXISTS typed_objects_owner
  ON typed_objects(object_type, content_hash, created_at, object_id)
  WHERE data_ref = '' AND object_type = 'RepositoryMap'`

// dataRefIndexSQL lists the rows that point at another row's bytes, so the
// store can ask "does anything still use this owner" without reading every
// row. Only reference rows are indexed. It must run after ensureDataRefColumn.
const dataRefIndexSQL = `CREATE INDEX IF NOT EXISTS typed_objects_data_ref
  ON typed_objects(data_ref) WHERE data_ref != ''`

// ownerLookupSQL finds the owner row for a deduplicated repository map. The
// type is a literal so the planner can prove the partial owner index applies.
// The object_id tie-breaker makes the choice stable when created_at values are
// equal.
const ownerLookupSQL = `SELECT object_id FROM typed_objects
 WHERE object_type = 'RepositoryMap' AND content_hash = ?
   AND data_ref = '' AND object_id != ?
 ORDER BY created_at ASC, object_id ASC LIMIT 1`

// fallbackCopyLimit is the most full copies that resolveObjectData tests when
// the row that data_ref names does not hold the right bytes.
const fallbackCopyLimit = 4

// querier is the part of *sql.DB and *sql.Tx that the store helpers use.
type querier interface {
	QueryRow(query string, args ...any) *sql.Row
	Query(query string, args ...any) (*sql.Rows, error)
	Exec(query string, args ...any) (sql.Result, error)
}

// testAfterObjectRead is set only by tests. It runs after a reader has read an
// object row and before it resolves data_ref.
var testAfterObjectRead func()

// SQLiteDSN builds the driver DSN for path. The two pragmas are load-bearing,
// not tuning: this recovery store is opened once per CLI process (caveman-mcp,
// cavemem, caveman-engine, caveman-browse) yet several such processes share one
// ~/.caveman/*.db file. Without journal_mode(WAL) a reader is locked out while a
// write is in flight, and without busy_timeout a contender returns SQLITE_BUSY
// instead of waiting — a lost Put means an elided payload with no recoverable
// original, and a lost Get reads as an unknown handle. This mirrors the exact
// reasoning used by the other local SQLite store; the two must not diverge.
func SQLiteDSN(path string) string {
	const pragmas = "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	if path == ":memory:" {
		return "file::memory:?" + pragmas
	}
	// A file: URI so a path containing '?' or '#' cannot be truncated into a
	// different database file by the driver's DSN split.
	u := url.URL{Scheme: "file", OmitHost: true, Path: path}
	return u.String() + "?" + pragmas
}

const busyRetryBudget = 30 * time.Second

// RetryOnBusy runs fn, retrying while SQLite reports the database is locked
// (SQLITE_BUSY). Short-lived local processes can initialize the same database
// concurrently, and a multi-statement migration can hold the write lock longer
// than a single connection's busy_timeout. Retries have a thirty-second wall-clock
// budget; one already-running SQLite call may finish after that deadline, but no
// new attempt starts after it.
// Callers must be idempotent because fn may run more than once.
// The budget is wall-clock, not an attempt count, so it absorbs a call that
// consumed its whole busy_timeout before reporting SQLITE_BUSY and still has a
// retry left. Ordinary in-process contention is covered by busy_timeout alone
// and must NOT be wrapped here — a retry loop around it would mask a real stall.
// The two exceptions are cold-start schema work and mem's idempotent Remember
// insert, both of which race across short-lived processes.
func RetryOnBusy(fn func() error) error {
	return retryOnBusy(fn, busyRetryBudget, time.Now, time.Sleep)
}

func retryOnBusy(fn func() error, maxWait time.Duration, now func() time.Time, sleep func(time.Duration)) error {
	const attempts = 40
	deadline := now().Add(maxWait)
	var err error
	for i := 0; i < attempts; i++ {
		if i > 0 && !now().Before(deadline) {
			return err
		}
		if err = fn(); err == nil || !isBusy(err) {
			return err
		}
		remaining := deadline.Sub(now())
		if remaining <= 0 {
			return err
		}
		delay := time.Duration(25*(i+1)) * time.Millisecond
		if delay > remaining {
			delay = remaining
		}
		sleep(delay)
	}
	return err
}

func isBusy(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "database is locked") || strings.Contains(s, "SQLITE_BUSY")
}

// Open opens (creating if needed) the SQLite database at path and migrates the
// schema. Use ":memory:" for an ephemeral store (tests, the eval harness).
func Open(path string) (*Store, error) {
	maxBytes, err := BudgetFromEnv()
	if err != nil {
		return nil, err
	}
	return OpenWithBudget(path, maxBytes)
}

// OpenWithBudget opens a persistent store with an explicit retained-payload
// budget. New writes fail with ErrBudgetExceeded; existing recovery rows are
// never evicted because an emitted transformed request may still reference any
// handle.
func OpenWithBudget(path string, maxBytes int64) (*Store, error) {
	return openWithBudget(path, maxBytes, nil)
}

func openWithBudget(path string, maxBytes int64, afterPrepare func()) (*Store, error) {
	return openWithBudgetHooks(path, maxBytes, afterPrepare, nil)
}

func openWithBudgetHooks(path string, maxBytes int64, afterPrepare, afterOpen func()) (*Store, error) {
	store := &Store{}
	if maxBytes <= 0 {
		return nil, fmt.Errorf("ccr max storage bytes must be positive")
	}
	// SQLite pages are at least 512 bytes. Reject budgets that cannot satisfy
	// CCR's minimum page count before preparing files or opening a connection.
	// The actual database page size is checked by configureStorageBudget.
	if maxBytes < minimumStoragePages*512 {
		return nil, fmt.Errorf("ccr storage budget %d is below minimum %d", maxBytes, minimumStoragePages*512)
	}
	canonicalPath, err := PrepareSQLitePathCanonical(path)
	if err != nil {
		return nil, err
	}
	if afterPrepare != nil {
		afterPrepare()
	}
	before, err := inspectSQLiteGeneration(canonicalPath)
	if err != nil {
		return nil, err
	}
	dsn := SQLiteDSN(canonicalPath)
	if canonicalPath != ":memory:" {
		// PrepareSQLitePathCanonical already created the file. Never recreate
		// it if it vanishes between preparation and the driver's open.
		dsn += "&mode=rw"
	}
	// Plain BeginTx sends BEGIN IMMEDIATE, so a write transaction takes the
	// write lock at its first statement. A read-only BeginTx still sends a plain
	// BEGIN. SQLiteDSN stays unchanged because mem shares it.
	dsn += "&_txlock=immediate"
	db := sql.OpenDB(newPageCapConnector(dsn, &store.pageCap))
	// One writer connection. With a single connection every statement serializes
	// in-process (no self-contention) while busy_timeout absorbs cross-process
	// contention; it is also mandatory for an in-memory DSN, where a second
	// pooled connection would be a second, empty database.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	walJournal := false
	if canonicalPath != ":memory:" {
		// This first connection runs the DSN pragmas, busy_timeout first (the
		// driver always applies it before the rest). Switching a fresh file to
		// WAL still returns SQLITE_BUSY without waiting when another process is
		// mid-switch — SQLite skips the busy handler where waiting could
		// deadlock — so a fan-out of fresh processes lost opens. Retry it.
		if err := RetryOnBusy(func() error { return persistSQLiteWAL(db) }); err != nil {
			closeSQLiteAfterOpenFailure(db, canonicalPath)
			return nil, fmt.Errorf("configure sqlite journal: %w", err)
		}
		// A filesystem that cannot back -shm (NFS, SMB, some roaming profiles)
		// leaves the DSN's journal_mode request unapplied. Requiring the WAL
		// sidecars there would report a perfectly good database as replaced.
		mode, err := sqliteJournalMode(db)
		if err != nil {
			closeSQLiteAfterOpenFailure(db, canonicalPath)
			return nil, fmt.Errorf("read sqlite journal mode: %w", err)
		}
		walJournal = strings.EqualFold(mode, "wal")
	}
	if err := RetryOnBusy(func() error { _, e := db.Exec(schema); return e }); err != nil {
		closeSQLiteAfterOpenFailure(db, canonicalPath)
		return nil, fmt.Errorf("migrate sqlite %q: %w", canonicalPath, err)
	}
	if err := RetryOnBusy(func() error { return ensureMetadataColumn(db) }); err != nil {
		closeSQLiteAfterOpenFailure(db, canonicalPath)
		return nil, fmt.Errorf("migrate sqlite metadata %q: %w", canonicalPath, err)
	}
	if err := RetryOnBusy(func() error { return ensureDataRefColumn(db) }); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate sqlite data_ref %q: %w", canonicalPath, err)
	}
	// Both indexes need data_ref, so they must come after the column exists.
	for _, index := range []string{ownerIndexSQL, dataRefIndexSQL} {
		if err := RetryOnBusy(func() error { _, e := db.Exec(index); return e }); err != nil {
			closeSQLiteAfterOpenFailure(db, canonicalPath)
			return nil, fmt.Errorf("migrate sqlite typed object index %q: %w", canonicalPath, err)
		}
	}
	if err := RetryOnBusy(func() error { return ensureStorageUsage(db) }); err != nil {
		closeSQLiteAfterOpenFailure(db, canonicalPath)
		return nil, fmt.Errorf("migrate sqlite storage usage %q: %w", canonicalPath, err)
	}
	if err := configureStorageBudget(db, maxBytes, &store.pageCap); err != nil {
		closeSQLiteAfterOpenFailure(db, canonicalPath)
		return nil, fmt.Errorf("configure sqlite storage budget %q: %w", canonicalPath, err)
	}
	opened, err := inspectSQLiteGeneration(canonicalPath)
	if err != nil {
		closeSQLiteAfterOpenFailure(db, canonicalPath)
		return nil, err
	}
	if !before.sameExisting(opened) || (walJournal && (opened[1] == nil || opened[2] == nil)) {
		closeSQLiteAfterOpenFailure(db, canonicalPath)
		return nil, ErrStorageChanged
	}
	// The schema/budget queries have opened the WAL. Capture the resulting
	// journals before final permission checks, so losing a newly-created
	// journal is distinguishable from normal creation during SQLite open.
	before = opened
	if afterOpen != nil {
		afterOpen()
	}
	if err := secureSQLiteFiles(canonicalPath); err != nil {
		closeSQLiteAfterOpenFailure(db, canonicalPath)
		return nil, err
	}
	// CCR is one local embedded database. Serialize access through one connection:
	// this prevents SQLITE_BUSY under background capture and keeps :memory:
	// stores on the same schema-bearing connection.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	files, err := inspectSQLiteGeneration(canonicalPath)
	if err != nil {
		closeSQLiteAfterOpenFailure(db, canonicalPath)
		return nil, err
	}
	if !before.same(files) {
		closeSQLiteAfterOpenFailure(db, canonicalPath)
		return nil, ErrStorageChanged
	}
	store.db = db
	store.maxBytes = maxBytes
	store.path = canonicalPath
	store.files = files
	return store, nil
}

// PrepareSQLitePath creates or tightens a persistent SQLite file before the
// driver sees it. Recovery databases can contain prompts, credentials, and tool
// results, so neither a permissive umask nor a caller-supplied symlink may widen
// access. Existing WAL/SHM files receive the same checks.
func PrepareSQLitePath(path string) error {
	_, err := PrepareSQLitePathCanonical(path)
	return err
}

// PrepareSQLitePathCanonical secures path and returns the one canonical path
// callers must use for every subsequent open and sidecar check. Returning the
// resolved parent closes the check/use gap from a swappable parent symlink.
func PrepareSQLitePathCanonical(path string) (string, error) {
	if path == ":memory:" {
		return path, nil
	}
	if strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("ccr sqlite path is required")
	}
	parent := filepath.Dir(path)
	absoluteParent, err := filepath.Abs(parent)
	if err != nil {
		return "", fmt.Errorf("resolve sqlite parent %q: %w", parent, err)
	}
	resolvedParent, err := filepath.EvalSymlinks(absoluteParent)
	if err != nil {
		return "", fmt.Errorf("resolve sqlite parent %q: %w", parent, err)
	}
	parentInfo, err := os.Stat(resolvedParent)
	if err != nil {
		return "", fmt.Errorf("inspect sqlite parent %q: %w", resolvedParent, err)
	}
	if !parentInfo.IsDir() {
		return "", fmt.Errorf("sqlite parent %q must be a directory", resolvedParent)
	}
	if err := validateSQLiteParentSecurity(resolvedParent, parentInfo); err != nil {
		return "", err
	}
	canonicalPath := filepath.Join(resolvedParent, filepath.Base(path))
	if err := secureSQLiteFile(canonicalPath, true); err != nil {
		return "", fmt.Errorf("secure sqlite %q: %w", canonicalPath, err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := secureSQLiteFile(canonicalPath+suffix, false); err != nil {
			return "", fmt.Errorf("secure sqlite sidecar %q: %w", canonicalPath+suffix, err)
		}
	}
	return canonicalPath, nil
}

func secureSQLiteFiles(path string) error {
	if path == ":memory:" {
		return nil
	}
	if _, err := inspectSQLiteGeneration(path); err != nil {
		return err
	}
	for _, suffix := range sqliteSuffixes {
		if err := secureSQLiteFile(path+suffix, false); err != nil {
			return err
		}
	}
	return nil
}

func secureSQLiteFile(path string, create bool) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) && create {
		createErr := createSQLiteFile(path)
		if createErr == nil {
			return nil
		}
		if !errors.Is(createErr, os.ErrExist) {
			return createErr
		}
		info, err = os.Lstat(path)
	}
	if errors.Is(err, os.ErrNotExist) && !create {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("refusing non-regular file")
	}
	err = chmodSQLiteFile(path, info)
	if errors.Is(err, os.ErrNotExist) && !create {
		// The sidecar vanished while securing it — a concurrent process
		// checkpointed the WAL and removed it. Nothing left to secure.
		return nil
	}
	if err != nil {
		return err
	}
	secured, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) && !create {
		return nil
	}
	if err != nil {
		return err
	}
	if !os.SameFile(info, secured) {
		return fmt.Errorf("file changed while securing")
	}
	return nil
}

// configureStorageBudget sets the page cap on the current connection and
// records the applied value in pageCap, so the connection hook can repeat it.
func configureStorageBudget(db *sql.DB, maxBytes int64, pageCap *atomic.Int64) error {
	var pageSize int64
	if err := db.QueryRow(`PRAGMA page_size`).Scan(&pageSize); err != nil {
		return fmt.Errorf("read page size: %w", err)
	}
	if pageSize <= 0 {
		return errors.New("invalid sqlite page size")
	}
	maxPages := maxBytes / pageSize
	if maxPages < minimumStoragePages {
		return fmt.Errorf("budget %d is below CCR storage minimum %d", maxBytes, minimumStoragePages*pageSize)
	}
	var applied int64
	if err := db.QueryRow(fmt.Sprintf(`PRAGMA max_page_count=%d`, maxPages)).Scan(&applied); err != nil {
		return err
	}
	if applied < maxPages {
		maxPages = applied
	}
	pageCap.Store(maxPages)
	autoCheckpoint := maxPages / 16
	if autoCheckpoint < 1 {
		autoCheckpoint = 1
	}
	if _, err := db.Exec(fmt.Sprintf(`PRAGMA wal_autocheckpoint=%d`, autoCheckpoint)); err != nil {
		return err
	}
	_, err := db.Exec(fmt.Sprintf(`PRAGMA journal_size_limit=%d`, maxBytes/8))
	return err
}

func ensureMetadataColumn(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(recoveries)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			return err
		}
		if name == "metadata" {
			return rows.Err()
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = db.Exec(`ALTER TABLE recoveries ADD COLUMN metadata BLOB`)
	return err
}

func ensureDataRefColumn(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(typed_objects)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			return err
		}
		if name == "data_ref" {
			return rows.Err()
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = db.Exec(`ALTER TABLE typed_objects ADD COLUMN data_ref TEXT NOT NULL DEFAULT ''`)
	if err != nil && isDuplicateColumn(err) {
		// A concurrent process's Open() already added it.
		return nil
	}
	return err
}

func isDuplicateColumn(err error) bool {
	return err != nil && strings.Contains(err.Error(), "duplicate column name")
}

// OpenMemory opens an ephemeral in-memory store.
func OpenMemory() (*Store, error) { return OpenWithBudget(":memory:", DefaultMaxStorageBytes) }

// Put stores a recovery and returns its handle. It is idempotent: storing the
// same original twice (the handle is derived from the bytes) overwrites the row
// with identical content and returns the same handle.
func (s *Store) put(rec Recovery) (string, error) {
	if err := s.refuseDamaged(); err != nil {
		return "", fmt.Errorf("ccr put: %w", err)
	}
	handle, err := s.putOnce(rec)
	// A full store frees room under the retention policy, then the write
	// gets one more try. If nothing could be freed it stays refused, and the
	// caller passes the original through as before (#1370).
	if errors.Is(err, ErrBudgetExceeded) && s.reclaimForWrite() {
		handle, err = s.putOnce(rec)
	}
	return handle, err
}

func (s *Store) putOnce(rec Recovery) (string, error) {
	handle := Handle(rec.Original)
	// One write transaction holds the lock from the check to the insert.
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return "", fmt.Errorf("ccr put: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	unchanged, err := s.recoveryUnchanged(tx, handle, rec)
	if err != nil {
		return "", fmt.Errorf("ccr put: %w", err)
	}
	if unchanged {
		return handle, nil
	}
	if err := s.checkRecoveryBudget(tx, handle, int64(len(rec.Original)+len(rec.Metadata))); err != nil {
		if errors.Is(err, ErrBudgetExceeded) {
			s.refused.Store(refusalPayloadBudget)
		}
		return "", fmt.Errorf("ccr put: %w", err)
	}
	_, err = tx.Exec(
		`INSERT INTO recoveries (handle, created_at, content_type, compressor, tokens_before, tokens_after, original, metadata)
		 VALUES (?,?,?,?,?,?,?,?)
		 ON CONFLICT(handle) DO UPDATE SET
		   created_at=excluded.created_at,
		   content_type=CASE WHEN excluded.tokens_before = 0 AND recoveries.tokens_before > 0 THEN recoveries.content_type ELSE excluded.content_type END,
		   compressor=CASE WHEN excluded.tokens_before = 0 AND recoveries.tokens_before > 0 THEN recoveries.compressor ELSE excluded.compressor END,
		   tokens_before=CASE WHEN excluded.tokens_before = 0 AND recoveries.tokens_before > 0 THEN recoveries.tokens_before ELSE excluded.tokens_before END,
		   tokens_after=CASE WHEN excluded.tokens_before = 0 AND recoveries.tokens_before > 0 THEN recoveries.tokens_after ELSE excluded.tokens_after END,
		   original=excluded.original,
		   metadata=CASE
		     WHEN recoveries.metadata IS NULL OR length(recoveries.metadata) = 0 THEN excluded.metadata
		     ELSE recoveries.metadata
		   END`,
		handle, time.Now().UTC().Format(time.RFC3339Nano),
		rec.ContentType, rec.Compressor, rec.TokensBefore, rec.TokensAfter, rec.Original, rec.Metadata,
	)
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		if isFull(err) {
			// Roll back first. recordRefusal needs the only connection.
			_ = tx.Rollback()
			s.recordRefusal(int64(len(rec.Original) + len(rec.Metadata)))
			return "", fmt.Errorf("ccr put: %w", ErrBudgetExceeded)
		}
		return "", fmt.Errorf("ccr put: %w", err)
	}
	s.refused.Store(refusalNone)
	return handle, nil
}

func (s *Store) recoveryUnchanged(q querier, handle string, rec Recovery) (bool, error) {
	var contentType, compressor string
	var tokensBefore, tokensAfter int
	var original, metadata []byte
	err := q.QueryRow(
		`SELECT content_type, compressor, tokens_before, tokens_after, original, metadata
		 FROM recoveries WHERE handle=?`,
		handle,
	).Scan(&contentType, &compressor, &tokensBefore, &tokensAfter, &original, &metadata)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return contentType == rec.ContentType &&
		compressor == rec.Compressor &&
		tokensBefore == rec.TokensBefore &&
		tokensAfter == rec.TokensAfter &&
		bytes.Equal(original, rec.Original) &&
		bytes.Equal(metadata, rec.Metadata), nil
}

func (s *Store) checkRecoveryBudget(q querier, handle string, newBytes int64) error {
	used, err := s.storageBytes(q)
	if err != nil {
		return err
	}
	var existing int64
	err = q.QueryRow(`SELECT COALESCE(length(original),0)+COALESCE(length(metadata),0) FROM recoveries WHERE handle=?`, handle).Scan(&existing)
	if errors.Is(err, sql.ErrNoRows) {
		existing = 0
	} else if err != nil {
		return err
	}
	if used-existing+newBytes > s.maxBytes {
		return ErrBudgetExceeded
	}
	return nil
}

// storageBytes is the retained payload the budget counts. It reads the
// trigger-kept counter (see storageUsageSchema), one row, instead of summing
// every row of both tables: that sum ran on every Put and PutObject, on the one
// connection the gateway's compressor and the native runtime share, so a
// weeks-old store spent each write scanning itself and native hooks ran out
// their 250 ms budget queued behind those scans (issue #1279). A counter that
// cannot be read (its row or table removed behind this process) falls back to
// the scan, never to zero. q is the caller's transaction when there is one, so
// the read sees that transaction's own deletes (capacity reclaim, #1370).
func (s *Store) storageBytes(q querier) (int64, error) {
	var used int64
	if err := q.QueryRow(`SELECT bytes FROM ccr_storage_usage WHERE id = 1`).Scan(&used); err == nil {
		return used, nil
	}
	err := q.QueryRow(`SELECT ` + storageUsageScan).Scan(&used)
	return used, err
}

// storageUsageScan is the full-table definition of the retained payload. The
// counter triggers below keep exactly this sum, term for term.
const storageUsageScan = `
  COALESCE((SELECT SUM(length(original)+COALESCE(length(metadata),0)) FROM recoveries),0) +
  COALESCE((SELECT SUM(length(data)+length(dependencies_json)) FROM typed_objects),0)`

// storageUsageSchema keeps the retained-payload total in one row. The counter
// lives in the database, not in this process, because several processes write
// the same ccr.db (proxy, caveman-mcp, cavemem, ...): triggers run inside every
// writer's own transaction, including binaries that predate them, so the total
// stays exact across processes and restarts. Each term matches storageUsageScan,
// NULLs included (SUM skips a NULL term; COALESCE adds 0 for it).
const storageUsageSchema = `
CREATE TABLE IF NOT EXISTS ccr_storage_usage (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  bytes INTEGER NOT NULL
);
CREATE TRIGGER IF NOT EXISTS ccr_storage_usage_recoveries_insert AFTER INSERT ON recoveries BEGIN
  UPDATE ccr_storage_usage SET bytes = bytes
    + COALESCE(length(NEW.original)+COALESCE(length(NEW.metadata),0),0) WHERE id = 1;
END;
CREATE TRIGGER IF NOT EXISTS ccr_storage_usage_recoveries_update AFTER UPDATE OF original, metadata ON recoveries BEGIN
  UPDATE ccr_storage_usage SET bytes = bytes
    - COALESCE(length(OLD.original)+COALESCE(length(OLD.metadata),0),0)
    + COALESCE(length(NEW.original)+COALESCE(length(NEW.metadata),0),0) WHERE id = 1;
END;
CREATE TRIGGER IF NOT EXISTS ccr_storage_usage_recoveries_delete AFTER DELETE ON recoveries BEGIN
  UPDATE ccr_storage_usage SET bytes = bytes
    - COALESCE(length(OLD.original)+COALESCE(length(OLD.metadata),0),0) WHERE id = 1;
END;
CREATE TRIGGER IF NOT EXISTS ccr_storage_usage_objects_insert AFTER INSERT ON typed_objects BEGIN
  UPDATE ccr_storage_usage SET bytes = bytes
    + COALESCE(length(NEW.data)+length(NEW.dependencies_json),0) WHERE id = 1;
END;
CREATE TRIGGER IF NOT EXISTS ccr_storage_usage_objects_update AFTER UPDATE OF data, dependencies_json ON typed_objects BEGIN
  UPDATE ccr_storage_usage SET bytes = bytes
    - COALESCE(length(OLD.data)+length(OLD.dependencies_json),0)
    + COALESCE(length(NEW.data)+length(NEW.dependencies_json),0) WHERE id = 1;
END;
CREATE TRIGGER IF NOT EXISTS ccr_storage_usage_objects_delete AFTER DELETE ON typed_objects BEGIN
  UPDATE ccr_storage_usage SET bytes = bytes
    - COALESCE(length(OLD.data)+length(OLD.dependencies_json),0) WHERE id = 1;
END;`

// storageUsageNames are every schema object storageUsageSchema creates.
var storageUsageNames = []string{
	"ccr_storage_usage",
	"ccr_storage_usage_recoveries_insert", "ccr_storage_usage_recoveries_update", "ccr_storage_usage_recoveries_delete",
	"ccr_storage_usage_objects_insert", "ccr_storage_usage_objects_update", "ccr_storage_usage_objects_delete",
}

// ensureStorageUsage installs the counter and seeds it with the one full scan
// it replaces. Creating the triggers and seeding happen in one IMMEDIATE
// transaction, under the write lock, so no write from any process can land
// between the sum and the first trigger. An install that is already complete
// costs one catalog read.
func ensureStorageUsage(db *sql.DB) error {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(storageUsageNames)), ",")
	args := make([]any, len(storageUsageNames))
	for i, name := range storageUsageNames {
		args[i] = name
	}
	var present int
	if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE name IN (`+placeholders+`)`, args...).Scan(&present); err != nil {
		return err
	}
	if present == len(storageUsageNames) {
		var rows int
		if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM ccr_storage_usage WHERE id = 1`).Scan(&rows); err != nil {
			return err
		}
		if rows == 1 {
			return nil
		}
	}
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(ctx, `ROLLBACK`)
		}
	}()
	if _, err := conn.ExecContext(ctx, storageUsageSchema); err != nil {
		return err
	}
	// Re-seed whenever anything was missing: a partial install cannot be
	// trusted to have counted every write, and the write lock makes the sum exact.
	if _, err := conn.ExecContext(ctx, `INSERT OR REPLACE INTO ccr_storage_usage (id, bytes) VALUES (1, (SELECT `+storageUsageScan+`))`); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return err
	}
	committed = true
	return nil
}

func isFull(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "database or disk is full") || strings.Contains(text, "sqlite_full")
}

// Get returns the exact original bytes for a handle, or ErrNotFound.
func (s *Store) get(handle string) ([]byte, error) {
	if strings.HasPrefix(handle, "ccr_obj_") {
		obj, err := s.getObject(handle)
		if err != nil {
			return nil, err
		}
		return append([]byte(nil), obj.Data...), nil
	}
	var original []byte
	row := s.db.QueryRow(`SELECT original FROM recoveries WHERE handle = ?`, handle)
	switch err := row.Scan(&original); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, ErrNotFound
	case err != nil:
		return nil, fmt.Errorf("ccr get: %w", err)
	}
	if Handle(original) != handle {
		return nil, fmt.Errorf("%w: %s", ErrCorruptRecovery, handle)
	}
	return original, nil
}

// GetMetadata returns optional compressor metadata stored with a handle. A known
// handle with no metadata returns nil, nil; an unknown handle returns ErrNotFound.
func (s *Store) getMetadata(handle string) ([]byte, error) {
	if strings.HasPrefix(handle, "ccr_obj_") {
		if _, err := s.getObject(handle); err != nil {
			return nil, err
		}
		return nil, nil
	}
	var metadata []byte
	row := s.db.QueryRow(`SELECT metadata FROM recoveries WHERE handle = ?`, handle)
	switch err := row.Scan(&metadata); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, ErrNotFound
	case err != nil:
		return nil, fmt.Errorf("ccr metadata get: %w", err)
	}
	return metadata, nil
}

// PutObject stores one immutable typed working-memory object. Repeated puts of
// the same content-derived ID are idempotent; currentness changes use
// SetObjectCurrentness so invalidation stays explicit. A RepositoryMap put
// whose content is already stored under any other object ID is stored as a
// reference to that row instead of a second copy of the bytes; readers resolve
// the reference, so callers still see a byte-exact Data on every object.
func (s *Store) putObject(input Object) (string, error) {
	if err := s.refuseDamaged(); err != nil {
		return "", fmt.Errorf("ccr typed object put: %w", err)
	}
	id, err := s.putObjectOnce(input)
	if errors.Is(err, ErrBudgetExceeded) && s.reclaimForWrite() {
		id, err = s.putObjectOnce(input)
	}
	return id, err
}

func (s *Store) putObjectOnce(input Object) (string, error) {
	obj, err := prepareObject(input)
	if err != nil {
		return "", err
	}
	deps, err := json.Marshal(obj.Dependencies)
	if err != nil {
		return "", fmt.Errorf("ccr typed object dependencies: %w", err)
	}
	storedData := obj.Data
	var dataRef string
	// One write transaction holds the lock from the owner lookup to the insert,
	// so no other process can change the owner or the budget in between.
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return "", fmt.Errorf("ccr typed object put: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if obj.Type == ObjectRepositoryMap {
		// content_hash is sha256 of data, checked in prepareObject, so an equal
		// hash means byte-equal content and nothing else needs to match. The
		// lookup deliberately does NOT filter on session_id, source or
		// repository_state: all three are part of the object ID, so all three
		// mint a fresh row for content already stored. repository_state is the
		// one that bites hardest — it advances on every commit while the map
		// itself is often unchanged, so a long session re-stores the same
		// multi-MB map per commit even though the session never changed
		// (issue #1023).
		err = tx.QueryRow(ownerLookupSQL, obj.ContentHash, obj.ID).Scan(&dataRef)
		if errors.Is(err, sql.ErrNoRows) {
			dataRef, err = "", nil
		}
		if err != nil {
			return "", fmt.Errorf("ccr typed object dedup lookup: %w", err)
		}
		if dataRef != "" {
			storedData = []byte{}
		}
	}
	used, err := s.storageBytes(tx)
	if err != nil {
		return "", fmt.Errorf("ccr typed object budget: %w", err)
	}
	var existingBytes int64
	err = tx.QueryRow(`SELECT length(data)+length(dependencies_json) FROM typed_objects WHERE object_id=?`, obj.ID).Scan(&existingBytes)
	if errors.Is(err, sql.ErrNoRows) {
		existingBytes = 0
	} else if err != nil {
		return "", fmt.Errorf("ccr typed object budget: %w", err)
	}
	if used-existingBytes+int64(len(storedData)+len(deps)) > s.maxBytes {
		s.refused.Store(refusalPayloadBudget)
		return "", fmt.Errorf("ccr typed object put: %w", ErrBudgetExceeded)
	}
	result, err := tx.Exec(
		`INSERT INTO typed_objects (
		 object_id, object_type, content_hash, source, created_at, repository_state,
		 session_id, transform_version, currentness, lifecycle, dependencies_json,
		 original_byte_length, stored_byte_length, data, data_ref
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(object_id) DO NOTHING`,
		obj.ID, obj.Type, obj.ContentHash, obj.Source, obj.CreatedAt.Format(time.RFC3339Nano),
		obj.RepositoryState, obj.SessionID, obj.TransformVersion, obj.Currentness,
		obj.Lifecycle, string(deps), obj.OriginalByteLength, obj.StoredByteLength, storedData, dataRef,
	)
	if err != nil {
		if isFull(err) {
			// Roll back first. recordRefusal needs the only connection.
			_ = tx.Rollback()
			s.recordRefusal(int64(len(storedData) + len(deps)))
			return "", fmt.Errorf("ccr typed object put: %w", ErrBudgetExceeded)
		}
		return "", fmt.Errorf("ccr typed object put: %w", err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return "", fmt.Errorf("ccr typed object put rows: %w", err)
	}
	if inserted == 0 {
		existing, err := s.getObjectFrom(tx, obj.ID)
		if err != nil {
			return "", fmt.Errorf("ccr typed object collision lookup: %w", err)
		}
		if !sameImmutableObject(existing, obj) {
			return "", errors.New("ccr: typed object id collision")
		}
	}
	if err := tx.Commit(); err != nil {
		if isFull(err) {
			_ = tx.Rollback()
			s.recordRefusal(int64(len(storedData) + len(deps)))
			return "", fmt.Errorf("ccr typed object put: %w", ErrBudgetExceeded)
		}
		return "", fmt.Errorf("ccr typed object put: %w", err)
	}
	// An unchanged object adds no row, so it does not show that room exists.
	// Only a committed new row clears the refusal.
	if inserted > 0 {
		s.refused.Store(refusalNone)
	}
	return obj.ID, nil
}

func scanObject(scanner interface{ Scan(...any) error }) (Object, string, error) {
	var obj Object
	var created, deps, dataRef string
	if err := scanner.Scan(
		&obj.ID, &obj.Type, &obj.ContentHash, &obj.Source, &created, &obj.RepositoryState,
		&obj.SessionID, &obj.TransformVersion, &obj.Currentness, &obj.Lifecycle, &deps,
		&obj.OriginalByteLength, &obj.StoredByteLength, &obj.Data, &dataRef,
	); err != nil {
		return Object{}, "", err
	}
	parsed, err := time.Parse(time.RFC3339Nano, created)
	if err != nil {
		return Object{}, "", fmt.Errorf("ccr typed object created_at: %w", err)
	}
	obj.CreatedAt = parsed
	if err := json.Unmarshal([]byte(deps), &obj.Dependencies); err != nil {
		return Object{}, "", fmt.Errorf("ccr typed object dependencies decode: %w", err)
	}
	return obj, dataRef, nil
}

const objectColumns = `object_id, object_type, content_hash, source, created_at,
 repository_state, session_id, transform_version, currentness, lifecycle,
 dependencies_json, original_byte_length, stored_byte_length, data, data_ref`

// resolveObjectData fills obj.Data from the row it references when obj was
// stored as a dedup pointer (see PutObject); dataRef == "" means obj already
// carries its own data. Either way, the data must match obj.ContentHash. If it
// does not, for example when the reference points to a row that is itself a
// reference, the function tests up to fallbackCopyLimit full copies of the same
// content. If none matches, the read fails with ErrCorruptRecovery. Storage
// errors are returned as errors, never as ErrCorruptRecovery.
func (s *Store) resolveObjectData(q querier, obj Object, dataRef string) (Object, error) {
	if testAfterObjectRead != nil {
		testAfterObjectRead()
	}
	if dataRef != "" {
		var data []byte
		err := q.QueryRow(`SELECT data FROM typed_objects WHERE object_id = ?`, dataRef).Scan(&data)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return Object{}, fmt.Errorf("ccr typed object dedup resolve: %w", err)
		}
		// A missing owner row leaves data empty, and the check below fails.
		obj.Data = data
	}
	verr := verifyObjectData(obj)
	if verr == nil {
		return obj, nil
	}
	data, found, err := fallbackObjectData(q, obj)
	if err != nil {
		return Object{}, err
	}
	if !found {
		return Object{}, verr
	}
	obj.Data = data
	return obj, nil
}

// fallbackObjectData returns the first full copy of obj's content whose bytes
// match obj.ContentHash.
func fallbackObjectData(q querier, obj Object) ([]byte, bool, error) {
	// A repository map names its type literally, so the lookup can use the
	// partial owner index instead of reading every row.
	typeTerm, args := `object_type = ?`, []any{obj.Type, obj.ContentHash, obj.ID, fallbackCopyLimit}
	if obj.Type == ObjectRepositoryMap {
		typeTerm, args = `object_type = 'RepositoryMap'`, args[1:]
	}
	rows, err := q.Query(
		`SELECT data FROM typed_objects
		 WHERE `+typeTerm+` AND content_hash = ? AND data_ref = '' AND object_id != ?
		 ORDER BY created_at ASC, object_id ASC LIMIT ?`,
		args...)
	if err != nil {
		return nil, false, fmt.Errorf("ccr typed object fallback lookup: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return nil, false, fmt.Errorf("ccr typed object fallback scan: %w", err)
		}
		if verifyObjectData(Object{ID: obj.ID, ContentHash: obj.ContentHash, Data: data}) == nil {
			return data, true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("ccr typed object fallback rows: %w", err)
	}
	return nil, false, nil
}

// readTx starts a read-only transaction. Every read that resolves data_ref uses
// one, so the row and its owner come from the same snapshot.
func (s *Store) readTx() (*sql.Tx, error) {
	return s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
}

func (s *Store) getObject(id string) (Object, error) {
	tx, err := s.readTx()
	if err != nil {
		return Object{}, fmt.Errorf("ccr typed object get: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	return s.getObjectFrom(tx, id)
}

func (s *Store) getObjectFrom(q querier, id string) (Object, error) {
	obj, dataRef, err := scanObject(q.QueryRow(`SELECT `+objectColumns+` FROM typed_objects WHERE object_id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		// An expired object answers "expired", so an agent holding its
		// ccr:// reference stops asking instead of retrying an unknown id.
		var expiredAt string
		if q.QueryRow(`SELECT expired_at FROM expired_objects WHERE object_id = ?`, id).Scan(&expiredAt) == nil {
			return Object{}, fmt.Errorf("%w (%s expired %s)", ErrExpired, id, expiredAt)
		}
		return Object{}, ErrNotFound
	}
	if err != nil {
		return Object{}, fmt.Errorf("ccr typed object get: %w", err)
	}
	return s.resolveObjectData(q, obj, dataRef)
}

func (s *Store) setObjectCurrentness(id string, currentness Currentness) error {
	if err := validateCurrentness(currentness); err != nil {
		return err
	}
	if err := s.refuseDamaged(); err != nil {
		return fmt.Errorf("ccr typed object currentness: %w", err)
	}
	result, err := s.db.Exec(`UPDATE typed_objects SET currentness = ? WHERE object_id = ?`, currentness, id)
	if err != nil {
		return fmt.Errorf("ccr typed object currentness: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("ccr typed object currentness rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) archiveSessionObjects(sessionID string) (int64, error) {
	if err := s.refuseDamaged(); err != nil {
		return 0, fmt.Errorf("ccr archive session: %w", err)
	}
	result, err := s.db.Exec(
		`UPDATE typed_objects SET lifecycle = ? WHERE session_id = ? AND lifecycle != ?`,
		LifecycleArchived, sessionID, LifecycleArchived,
	)
	if err != nil {
		return 0, fmt.Errorf("ccr archive session: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("ccr archive session rows: %w", err)
	}
	return n, nil
}

func (s *Store) setObjectLifecycle(id string, lifecycle Lifecycle) error {
	if err := validateLifecycle(lifecycle); err != nil {
		return err
	}
	if err := s.refuseDamaged(); err != nil {
		return fmt.Errorf("ccr typed object lifecycle: %w", err)
	}
	result, err := s.db.Exec(`UPDATE typed_objects SET lifecycle = ? WHERE object_id = ?`, lifecycle, id)
	if err != nil {
		return fmt.Errorf("ccr typed object lifecycle: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("ccr typed object lifecycle rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) listSessionObjects(sessionID string, limit int) ([]Object, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 10000 {
		limit = 10000
	}
	tx, err := s.readTx()
	if err != nil {
		return nil, fmt.Errorf("ccr typed object list: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.Query(`SELECT `+objectColumns+` FROM typed_objects WHERE session_id = ? ORDER BY created_at DESC, object_id DESC LIMIT ?`, sessionID, limit)
	if err != nil {
		return nil, fmt.Errorf("ccr typed object list: %w", err)
	}
	defer rows.Close()
	objects := make([]Object, 0)
	// Drain the cursor BEFORE resolving any data_ref. The store runs on a
	// single serialized connection (SetMaxOpenConns(1)), so a query issued
	// while this cursor is still open waits forever for a connection the
	// cursor itself holds — a deadlock, not a slow path. Resolution therefore
	// happens after the rows are closed, below.
	refs := make([]string, 0)
	for rows.Next() {
		obj, dataRef, err := scanObject(rows)
		if err != nil {
			return nil, fmt.Errorf("ccr typed object list scan: %w", err)
		}
		objects = append(objects, obj)
		refs = append(refs, dataRef)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ccr typed object list rows: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("ccr typed object list close: %w", err)
	}
	for i := range objects {
		resolved, err := s.resolveObjectData(tx, objects[i], refs[i])
		if err != nil {
			return nil, err
		}
		objects[i] = resolved
	}
	return objects, nil
}

// FindTaskDecision returns one Decision Ledger object by its stable decision
// ID. Callers still validate the versioned decision schema before rendering it.
func (s *Store) findTaskDecision(decisionID string) (Object, error) {
	tx, err := s.readTx()
	if err != nil {
		return Object{}, fmt.Errorf("ccr task decision find: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	obj, dataRef, err := scanObject(tx.QueryRow(
		`SELECT `+objectColumns+` FROM typed_objects
		 WHERE object_type = ? AND json_extract(CAST(data AS TEXT), '$.decision_id') = ?
		 ORDER BY created_at DESC, object_id DESC LIMIT 1`,
		ObjectTaskDecision, decisionID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Object{}, ErrNotFound
	}
	if err != nil {
		return Object{}, fmt.Errorf("ccr task decision find: %w", err)
	}
	return s.resolveObjectData(tx, obj, dataRef)
}

// Summary aggregates stored recoveries into totals + per-content-type buckets.
func (s *Store) summary() (Stats, error) {
	out := Stats{ByContentType: map[string]Bucket{}, Basis: "inferred"}
	rows, err := s.db.Query(
		`SELECT content_type, COUNT(*), COALESCE(SUM(tokens_before),0), COALESCE(SUM(tokens_after),0)
		 FROM recoveries GROUP BY content_type`)
	if err != nil {
		return out, fmt.Errorf("ccr summary: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var ct string
		var b Bucket
		if err := rows.Scan(&ct, &b.Count, &b.TokensBefore, &b.TokensAfter); err != nil {
			return out, fmt.Errorf("ccr summary scan: %w", err)
		}
		b.Ratio = ratio(b.TokensBefore, b.TokensAfter)
		out.ByContentType[ct] = b
		out.Totals.Count += b.Count
		out.Totals.TokensBefore += b.TokensBefore
		out.Totals.TokensAfter += b.TokensAfter
	}
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("ccr summary rows: %w", err)
	}
	if err := rows.Close(); err != nil {
		return out, fmt.Errorf("ccr summary close: %w", err)
	}
	out.Totals.Ratio = ratio(out.Totals.TokensBefore, out.Totals.TokensAfter)
	used, err := s.storageBytes(s.db)
	if err != nil {
		return out, fmt.Errorf("ccr summary storage: %w", err)
	}
	out.StorageBytes = used
	out.MaxStorageBytes = s.maxBytes
	// pageCap is the cap that a connection requests. SQLite applies a larger
	// value when the file already has more pages, so read the applied one.
	var limit, pages, free int64
	if err := s.db.QueryRow(`PRAGMA max_page_count`).Scan(&limit); err != nil {
		return out, fmt.Errorf("ccr summary page cap: %w", err)
	}
	if err := s.db.QueryRow(`PRAGMA page_count`).Scan(&pages); err != nil {
		return out, fmt.Errorf("ccr summary page count: %w", err)
	}
	if err := s.db.QueryRow(`PRAGMA freelist_count`).Scan(&free); err != nil {
		return out, fmt.Errorf("ccr summary free pages: %w", err)
	}
	switch {
	case used >= s.maxBytes, s.refused.Load() == refusalPayloadBudget:
		out.StorageFullReason = StorageFullPayloadBudget
	// Free pages below the cap are room: the next write reuses them.
	case limit > 0 && pages-free >= limit:
		out.StorageFullReason = StorageFullPageCap
	case s.refused.Load() == refusalPageCap:
		out.StorageFullReason = StorageFullPageCap
	case s.refused.Load() == refusalDiskFull:
		out.StorageFullReason = StorageFullDiskFull
	}
	out.StorageFull = out.StorageFullReason != ""
	switch s.integrity.Load() {
	case integrityOK:
		out.Integrity = IntegrityOK
	case integrityDamaged:
		out.Integrity = IntegrityDamaged
		if detail := s.integrityDetail.Load(); detail != nil {
			out.IntegrityDetail = *detail
		}
	}
	return out, nil
}
