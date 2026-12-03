// Package accounts decides where one WhatsApp account's data lives inside
// the data directory, and moves a pre-0.3.8 single-account layout into it.
//
// Everything that is *about* an account — its messages, its downloaded
// media, its trust list, its readable-chat allowlist, its pending
// scheduled sends — belongs to that account and to no other. Before this
// package they shared one set of files, so pairing a second number showed
// the first number's chats, trusted its contacts, and would have fired its
// scheduled sends from the new number.
//
// The fix is separation by place rather than by predicate: each account
// gets a directory, and a query physically cannot reach another account's
// rows because they are in a different file. Nothing has to remember to
// filter, including code written long after this.
//
// What stays shared is what belongs to the machine rather than to any
// account: the outbox files are sent from, which directories a send may
// read, the rate limits, the HTTP bearer token, and the run lock.
package accounts

import (
	"github.com/idle-sync/whatsapp-connect-mcp/internal/store"

	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" database/sql driver
)

// dirName is the parent directory every account directory sits under.
const dirName = "accounts"

// pendingID names the directory used before pairing, when no account is
// known yet. An unpaired install holds no WhatsApp connection, so nothing
// is written there; it exists so the store has somewhere valid to point
// while the QR code is on screen.
const pendingID = "_pending"

// ID is an account's directory name: the digits of its phone JID.
//
// The JID's user part is used rather than the whole JID because it is the
// part that identifies the account and the part that is safe as a
// filename, and because it survives re-pairing — the device suffix does
// not. Re-pairing the same number therefore lands back in the same
// directory, with its settings intact (its history is wiped at logout —
// see Wipe), which is the whole point.
func ID(ownJID string) string {
	user := ownJID
	if at := strings.Index(user, "@"); at >= 0 {
		user = user[:at]
	}
	if colon := strings.Index(user, ":"); colon >= 0 { // strip any device suffix
		user = user[:colon]
	}
	// Anything that is not a digit cannot have come from a phone JID; refuse
	// it rather than building a path out of it.
	for _, r := range user {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return user
}

// Paths locates one account's files.
type Paths struct {
	Dir string // the account's directory
}

// For returns the paths for the account whose own JID is ownJID, creating
// the directory. An empty ownJID — an install that has not paired yet —
// returns the pending directory.
func For(dataDir, ownJID string) (Paths, error) {
	id := ID(ownJID)
	if id == "" {
		id = pendingID
	}
	dir := filepath.Join(dataDir, dirName, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Paths{}, fmt.Errorf("create account directory: %w", err)
	}
	return Paths{Dir: dir}, nil
}

// Messages is the account's message database.
func (p Paths) Messages() string { return filepath.Join(p.Dir, "messages.db") }

// Media is the directory downloaded message media is written under.
func (p Paths) Media() string { return filepath.Join(p.Dir, "media") }

// Backups is the directory backup snapshots are written to.
func (p Paths) Backups() string { return filepath.Join(p.Dir, "backups") }

// Config is the account's own settings: its trust list and its
// readable-chat allowlist. Machine-wide settings stay in the data
// directory's config.json.
func (p Paths) Config() string { return filepath.Join(p.Dir, "account.json") }

// Schedules is the account's pending scheduled sends. This one is why the
// separation is not merely tidiness: a schedule is a message that will
// actually be sent, and a shared file would fire one account's pending
// send from whichever number happened to be paired when its time came.
func (p Paths) Schedules() string { return filepath.Join(p.Dir, "schedules.json") }

// SessionTrust is the account's process-scoped trust grants.
func (p Paths) SessionTrust() string { return filepath.Join(p.Dir, "session-trust") }

// legacyNames maps a file or directory in the old flat layout to its name
// inside an account directory. config.json is absent deliberately: it is
// split rather than moved, since it holds both account and machine
// settings — see config.SplitLegacy.
var legacyNames = func() map[string]string {
	m := map[string]string{
		"media":          "media",
		"backups":        "backups",
		"schedules.json": "schedules.json",
		"session-trust":  "session-trust",
	}
	for _, f := range store.Files("messages.db") {
		m[f] = f
	}
	return m
}()

// ErrLegacyOccupied reports that both a pre-0.3.8 file and an account file
// of the same name exist, so adopting would have to overwrite one.
var ErrLegacyOccupied = errors.New("both a legacy and a per-account copy exist")

// AdoptLegacy moves a pre-0.3.8 flat layout into this account's directory.
//
// It is the whole migration: a rename per file, no rows rewritten. That is
// deliberate. The alternative — one shared database with an account column
// folded into each primary key — cannot be done in SQLite without
// rebuilding every table, which renumbers rowids; and rowid here is both
// the FTS index's link to its content and the cursor poll_new_messages
// hands out, so renumbering silently corrupts search results and makes
// agents skip messages they never received.
//
// Adoption runs only for a paired account: an install still showing a QR
// code has no idea whose these files are, and guessing would file one
// person's history under another's number. It is skipped, not failed, when
// there is nothing to move, so it is safe to call on every start.
func AdoptLegacy(dataDir string, p Paths) (moved []string, err error) {
	for legacy, target := range legacyNames {
		from := filepath.Join(dataDir, legacy)
		if _, err := os.Lstat(from); err != nil {
			continue // nothing to adopt
		}
		to := filepath.Join(p.Dir, target)
		if _, err := os.Lstat(to); err == nil {
			// Never overwrite: a populated account directory beside a legacy
			// file is not a case to resolve automatically.
			return moved, fmt.Errorf("%w: %s", ErrLegacyOccupied, legacy)
		}
		if err := os.Rename(from, to); err != nil {
			return moved, fmt.Errorf("adopt %s: %w", legacy, err)
		}
		moved = append(moved, legacy)
	}
	return moved, nil
}

// Current reports the JID of the account this install is paired to, or ""
// when it is not paired.
//
// It reads session.db directly rather than opening whatsmeow's session
// container. The container is not a read-only thing — it creates its
// schema on open — and this has to run before the bridge exists, precisely
// so the right message store can be opened for the account the bridge is
// about to connect. A missing file is "not paired", not an error: that is
// the state of every install before its first QR scan.
func Current(dataDir string) (string, error) {
	path := filepath.Join(dataDir, "session.db")
	if _, err := os.Stat(path); err != nil {
		return "", nil
	}
	// Opened read-only so this can never create or migrate the file. The
	// immutable flag is deliberately not set: serve may hold the same
	// database, and its WAL must still be consulted.
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return "", fmt.Errorf("open session store: %w", err)
	}
	defer func() { _ = db.Close() }()

	var jid sql.NullString
	err = db.QueryRow(`SELECT jid FROM whatsmeow_device LIMIT 1`).Scan(&jid)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", nil // the table exists but no device is paired
	case err != nil:
		// A session.db without the device table is one whatsmeow has not
		// initialised yet, which is again simply "not paired".
		if strings.Contains(err.Error(), "no such table") {
			return "", nil
		}
		return "", fmt.Errorf("read paired device: %w", err)
	}
	return jid.String, nil
}

// Wipe deletes everything an account received from WhatsApp — its message
// database (with SQLite's sidecar files), its downloaded media, the
// snapshots under its backups directory — and what would act on its
// behalf later: pending scheduled sends and process-scoped trust grants.
// It runs when the account is logged out — from the phone or from here —
// so that a device WhatsApp no longer trusts holds nothing of what it was
// trusted with.
//
// What stays is the local human's own settings: the trust list and
// readable-chat allowlist (account.json). Re-pairing the same number finds
// its settings as they were and its history empty; the phone fills the
// recent part of it back in, and fetch_older_messages the rest.
//
// The caller must have released the message database first (Store.Attach
// to another file): Windows will not delete a file a handle is open on,
// and on every other OS the deletion would silently orphan the handle. A
// read still in flight on the released handle keeps the file open a little
// longer, so a failed deletion is retried for a few seconds before it is
// reported. Anything missing is skipped, not failed — a logout that
// arrives for an account that never stored anything is still a logout.
//
// Every path is attempted whatever happened to the ones before it: a
// message database a read still holds open must not leave the media and
// the backup snapshots — full copies of that same database — in place.
// The error, if any, names every path that could not be deleted.
func Wipe(p Paths) (removed []string, err error) {
	// A zero or relative Paths would resolve media/ and backups/ against
	// the working directory: refuse it rather than delete whatever is
	// there. For builds Paths from the data directory, which is absolute.
	if p.Dir == "" || !filepath.IsAbs(p.Dir) {
		return nil, errors.New("wipe: no account directory")
	}
	deadline := time.Now().Add(removeWait)
	var failures []error
	messages := p.Messages()
	for _, path := range store.Files(messages) {
		if err := removeRetrying(removeFile, path, deadline); err == nil {
			removed = append(removed, filepath.Base(path))
		} else if !errors.Is(err, os.ErrNotExist) {
			failures = append(failures, fmt.Errorf("wipe %s: %w", filepath.Base(path), err))
		}
	}
	for _, dir := range []string{p.Media(), p.Backups()} {
		// RemoveAll on a missing directory is nil, so absence is not a
		// case to detect first — and a stat failing for any other reason
		// is a directory that is there, and must be attempted.
		if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := removeRetrying(removeTree, dir, deadline); err != nil {
			failures = append(failures, fmt.Errorf("wipe %s: %w", filepath.Base(dir), err))
			continue
		}
		removed = append(removed, filepath.Base(dir))
	}
	// Pending scheduled sends (recipient and full text of each) and the
	// process-scoped trust grants (who may be sent to unconfirmed): both
	// are this account's, and both would act on a re-pairing otherwise.
	for _, path := range []string{p.Schedules(), p.SessionTrust()} {
		if err := removeRetrying(removeFile, path, deadline); err == nil {
			removed = append(removed, filepath.Base(path))
		} else if !errors.Is(err, os.ErrNotExist) {
			failures = append(failures, fmt.Errorf("wipe %s: %w", filepath.Base(path), err))
		}
	}
	return removed, errors.Join(failures...)
}

// Retry window for a deletion that fails because the file is still open:
// closing the store's handle does not wait for a read already in flight
// (database/sql closes a checked-out connection only when it is returned),
// and on Windows an open file cannot be deleted. Reads are bounded — the
// guard has already locked new ones out by the time a wipe runs — so a
// short window is enough; a backup's VACUUM is the slow case. One deadline
// covers the whole wipe, so its worst case is removeWait plus one attempt
// per remaining path, not removeWait per path. Variables so tests can
// shorten them.
var (
	removeWait       = 5 * time.Second
	removeRetryEvery = 10 * time.Millisecond
	removeRetryMax   = 500 * time.Millisecond
)

// The deleters Wipe uses; variables so a test can make one of them fail
// without arranging an undeletable file.
var (
	removeFile = os.Remove
	removeTree = os.RemoveAll
)

// removeRetrying calls remove on path until it succeeds, reports the path
// as already gone, or deadline passes, returning the last error then. It
// always tries at least once, so a path reached after an earlier one used
// up the time still gets its attempt. Waits start at removeRetryEvery and
// double, up to removeRetryMax.
func removeRetrying(remove func(string) error, path string, deadline time.Time) error {
	wait := removeRetryEvery
	for {
		err := remove(path)
		left := time.Until(deadline)
		if err == nil || errors.Is(err, os.ErrNotExist) || left <= 0 {
			return err
		}
		time.Sleep(min(wait, left))
		wait = min(2*wait, removeRetryMax)
	}
}

// Root is the directory every account directory sits under. reset deletes
// it wholesale: a full wipe that left another number's messages behind
// would be a surprising thing to find afterwards.
func Root(dataDir string) string { return filepath.Join(dataDir, dirName) }
