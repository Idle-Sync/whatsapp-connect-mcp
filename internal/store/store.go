// Package store manages the SQLite-backed message store (messages.db):
// opening the database with the pragmas the rest of the application relies
// on and running schema migrations at open.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"sync"

	_ "modernc.org/sqlite" // registers the "sqlite" database/sql driver
)

// Store wraps the SQLite database handle backing messages.db.
//
// Every account keeps its own messages.db, so which file this handle
// points at is decided by which WhatsApp account is paired. That is not
// always known when the process starts: an unpaired install has no account
// until someone scans the QR code. Attach exists for exactly that moment —
// see its comment for why swapping the handle is safe and why the
// alternative (one shared file with an account column) is not.
//
// The handle is behind conn() rather than a bare field so a swap cannot
// race a query. The field is deliberately named dbh, not db: it is short
// enough to be typed by accident, and a missed call site must fail to
// compile rather than quietly read through a stale handle.
type Store struct {
	mu   sync.RWMutex
	dbh  *sql.DB
	path string

	// attachMu serializes Attach end to end. Two callers can learn of the
	// same pairing at once (the bridge's paired hook fires at device load
	// and again at connect); without this both would open and migrate the
	// same fresh file, and one would fail on tables the other just made.
	attachMu sync.Mutex

	// ready, when set, is the condition every read requires — see Guard.
	// Nil means unguarded: reads always answer.
	ready func() bool
}

// ErrLocked is returned by every read while the store is guarded and its
// condition does not hold. It names the cause (no confirmed WhatsApp
// connection) rather than pretending the store is empty: an agent that
// gets an empty list concludes there are no messages and moves on; one
// that is told the reads are locked knows to wait or ask.
var ErrLocked = errors.New("not connected to WhatsApp — stored messages stay locked until WhatsApp confirms this device is still linked; nothing can be read until then")

// conn returns the current database handle. Callers must not retain it
// across a possible Attach.
func (s *Store) conn() *sql.DB {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.dbh == nil {
		return detachedDB
	}
	return s.dbh
}

// detachedDB is what conn answers while nothing is attached: a closed
// handle, so every write fails with "database is closed" rather than a nil
// dereference. sql.Open only fails when the driver is not registered, a
// build mistake, so that panics at startup rather than leaving it nil.
var detachedDB = func() *sql.DB {
	db, err := sql.Open("sqlite", "file::memory:")
	if err != nil {
		panic("store: sqlite driver not registered: " + err.Error())
	}
	_ = db.Close()
	return db
}()

// readConn is how every content read gets its handle: ErrLocked while the
// guard's condition does not hold or nothing is attached, the current
// handle otherwise. Reads take the handle only from here, so a read added
// later cannot skip the lock by forgetting a separate check (the guard
// test also enumerates every exported method). Callers must not retain
// the handle across a possible Attach.
func (s *Store) readConn() (*sql.DB, error) {
	if err := s.readable(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.dbh == nil {
		return nil, ErrLocked
	}
	return s.dbh, nil
}

// Guard makes every read conditional on ready. Reads answer only while
// ready() reports true; otherwise they return ErrLocked without touching
// the database. Writes are unaffected — they carry data in, and the events
// that produce them only arrive over a confirmed connection anyway.
//
// This is the one place the rule "no confirmed WhatsApp connection, no
// data" is enforced: the MCP tools, the send tools' contact lookups, the
// scheduled-send tools and the dashboard all read through this store, so
// none of them can forget it, and a tool added later cannot either. The
// condition is a func rather than a flag so it is answered live per read
// and can never go stale: a connection that dropped a millisecond ago
// locks the very next read.
//
// The integrity check (QuickCheck) is exempt: it reads no content, and
// the doctor must be able to run it while locked to say why reads fail.
//
// Short-lived commands (status, backup, logout) never call Guard: they run
// on the local human's own machine at their own request, against files
// that person already holds; this gate is about what a connected agent or
// a browser can be shown, not about the files themselves.
func (s *Store) Guard(ready func() bool) {
	s.mu.Lock()
	s.ready = ready
	s.mu.Unlock()
}

// Readable reports ErrLocked while the guard's condition does not hold,
// nil otherwise — the same answer every read gives, for callers that hold
// content the store does not (draft and schedule previews, cached
// avatars) and must refuse it on the same terms.
func (s *Store) Readable() error { return s.readable() }

// readable is the guard's condition, as readConn checks it.
func (s *Store) readable() error {
	s.mu.RLock()
	ready := s.ready
	s.mu.RUnlock()
	if ready != nil && !ready() {
		return ErrLocked
	}
	return nil
}

// Files is every file the database at path consists of on disk: the file
// itself and the write-ahead log and shared-memory sidecars WAL mode keeps
// beside it. Anything that deletes or moves a database deletes or moves
// all three.
//
// sqlite-specific: Postgres keeps no per-database files to name here.
func Files(path string) []string {
	return []string{path, path + "-wal", path + "-shm"}
}

// openDB opens the SQLite database at path with the pragmas the rest of
// the application relies on, and applies any pending schema migrations.
func openDB(path string) (*sql.DB, error) {
	// sqlite-specific: busy_timeout, journal_mode(WAL), and foreign_keys are
	// SQLite PRAGMAs passed as DSN options. Postgres equivalent: ordinary
	// connection/session settings (statement_timeout, the WAL-equivalent
	// durability is a server default, foreign keys are always enforced).
	dsn := fmt.Sprintf(
		"file:%s?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)",
		path,
	)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	if err := migrate(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate database: %w", err)
	}
	return db, nil
}

// Open opens (creating if necessary) the message store at path.
func Open(path string) (*Store, error) {
	db, err := openDB(path)
	if err != nil {
		return nil, err
	}
	return &Store{dbh: db, path: path}, nil
}

// Attach points this store at a different messages.db, closing the one it
// held. It exists for one moment in the process's life: an install that
// started unpaired has just finished pairing, so the account — and with it
// which file its messages belong in — is only now known.
//
// That moment is narrow by construction. An unpaired install holds no
// WhatsApp connection, so nothing is arriving to be written; the handle
// being replaced is one nothing has used. The swap takes the write lock,
// so a dashboard read that happens to land mid-swap waits rather than
// tearing, and the old handle is closed only after the new one is in
// place.
//
// Attaching the file already attached is a no-op rather than an error, so
// a caller need not track whether pairing changed anything.
func (s *Store) Attach(path string) error {
	if path == "" {
		return errors.New("attach: no path")
	}
	s.attachMu.Lock()
	defer s.attachMu.Unlock()

	s.mu.RLock()
	same := s.path == path
	s.mu.RUnlock()
	if same {
		return nil
	}

	db, err := openDB(path)
	if err != nil {
		return err
	}

	s.mu.Lock()
	old := s.dbh
	s.dbh, s.path = db, path
	s.mu.Unlock()

	if old != nil {
		_ = old.Close()
	}
	return nil
}

// Detach closes the database handle and forgets the path, so the next
// Attach opens whatever it names afresh — even the same path. For the
// wipe: releasing the account's file by attaching the pending one can
// fail, and a store still naming the file about to be deleted would treat
// the re-pairing's attach of that same path as a no-op and go on serving
// the deleted file through the orphaned handle. Reads and writes fail
// until something is attached.
func (s *Store) Detach() {
	s.attachMu.Lock()
	defer s.attachMu.Unlock()
	s.mu.Lock()
	old := s.dbh
	s.dbh, s.path = nil, ""
	s.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
}

// Generation identifies this database file: a random value minted when it
// was created and never changed, so a cursor stamped with it can tell a
// fresh database (after a logout wipe and re-pairing) from the one it came
// from. Not a content read: it is deliberately not guarded, so a cursor can
// be rendered or checked while the store is locked. With nothing attached
// (between a wipe and the next pairing) there is no generation, and it
// answers ErrLocked rather than a raw "database is closed".
func (s *Store) Generation() (string, error) {
	s.mu.RLock()
	detached := s.dbh == nil
	s.mu.RUnlock()
	if detached {
		return "", ErrLocked
	}
	var gen string
	if err := s.conn().QueryRow(`SELECT value FROM store_meta WHERE key = 'generation'`).Scan(&gen); err != nil {
		return "", fmt.Errorf("read store generation: %w", err)
	}
	return gen, nil
}

// Close closes the underlying database handle.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dbh == nil {
		return nil
	}
	err := s.dbh.Close()
	s.dbh = nil
	return err
}

// QuickCheck runs SQLite's file-integrity pragma and reports a non-nil
// error if the database is damaged.
//
// sqlite-specific: quick_check is a SQLite file-integrity PRAGMA. Postgres
// has no client-side equivalent; page/checksum integrity there is the
// server's job (data checksums, WAL replay).
func (s *Store) QuickCheck() error {
	var result string
	if err := s.conn().QueryRow(`PRAGMA quick_check`).Scan(&result); err != nil {
		return fmt.Errorf("run integrity check: %w", err)
	}
	if result != "ok" {
		return errors.New("database integrity check failed")
	}
	return nil
}
