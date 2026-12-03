// Package bridge wraps a whatsmeow session: pairing, connection, decoding
// inbound events into store-shaped records, outbound sends, and on-demand
// media download. It is the only package that imports whatsmeow.
package bridge

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	waStore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
	_ "modernc.org/sqlite" // registers the "sqlite" database/sql driver

	"github.com/idle-sync/whatsapp-connect-mcp/internal/mediapath"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/store"
)

// Ingest is the subset of store.Store's write API the bridge needs to
// persist decoded WhatsApp events and outbound read receipts. Satisfied by
// *store.Store.
type Ingest interface {
	UpsertChat(jid, name string, isGroup bool, lastMessageAt int64) error
	UpsertMessage(m store.Message) error
	UpsertContact(jid, phone, pushName, fullName, businessName string) error
	UpsertLIDMapping(lid, pn string) error
	MarkRead(chatJID string, ids []string, readAt int64) error
	InsertCall(id, peerJID string, ts int64, direction, status string, isVideo bool) error
	FoldLIDs(resolve func(lid string) string) (store.FoldStats, error)
}

// Bridge wraps a whatsmeow client bound to a session stored under dataDir
// and an Ingest sink for decoded events. Zero value is not usable;
// construct with Open.
type Bridge struct {
	container *sqlstore.Container
	store     Ingest
	dataDir   string

	// lidCache memoizes LID→phone-number resolutions (bare LID user →
	// bare phone JID) so ingest pays the session-store lookup once per
	// person, not once per message. See lid.go.
	lidCache sync.Map

	// mediaRoots confines which local files an outbound send may read. Its
	// zero value allows nothing, so a Bridge opened without roots (setup,
	// status, and the other non-sending commands) cannot send media at all
	// — the safe direction for a caller that never needed to.
	mediaRoots mediapath.Roots

	// openedAt and lastEventAt are the ingestion-liveness signals behind
	// LastEventAt/OpenedAt: doctor's event-flow check compares them against
	// the connection state to notice a stalled event pipeline (a socket
	// that stays "connected" while no events reach handleEvent).
	openedAt    time.Time
	lastEventAt atomic.Int64

	// Catch-up state for WaitForCatchUp. catchUpSeq orders Connected and
	// OfflineSyncCompleted events (a shared counter, so ordering never
	// depends on clock resolution): the session is caught up when the
	// latest completion came after the latest connect. connectedAtMs
	// anchors the grace deadline for a session whose completion marker
	// never arrives. catchUpGrace is a field (defaulted in Open) so tests
	// can shorten it.
	catchUpSeq     atomic.Int64
	connectedSeq   atomic.Int64
	offlineSyncSeq atomic.Int64
	connectedAtMs  atomic.Int64
	catchUpGrace   time.Duration

	// diag receives operator-facing connection diagnostics (logouts,
	// stream conflicts) — the events that explain why a pairing vanished
	// or ingestion stopped. Local console/journal output only, never tool
	// results.
	diag io.Writer

	// openCtx is the context Open was called with — process-scoped by
	// contract (serve's and setup's signal contexts) — and governs the
	// pairing-recovery goroutine a logout re-initialization starts.
	openCtx context.Context

	// pairPoll is how often WaitForPairing re-reads the session store for
	// an externally completed pairing. A field so tests don't sleep 15s.
	pairPoll time.Duration

	// avatarHTTP fetches profile-picture bytes from the URL whatsmeow
	// resolves. A field (defaulted in Open) rather than a package global,
	// and so tests can point it at a local server.
	avatarHTTP *http.Client

	// clientMu guards client and handlerRegistrations. The client is
	// swapped exactly twice in a Bridge's life at most: once at Open and
	// once per logout re-initialization; every other access is a read.
	clientMu sync.RWMutex
	client   *whatsmeow.Client
	// handlerID is handleEvent's registration on the current client, so
	// the registration can be removed when the client is replaced: a client
	// that has been swapped out still dispatches to its handlers (a late
	// LoggedOut from its stream-error goroutine, say), and one that could
	// reach handleEvent would act on the bridge's new pairing.
	handlerID uint32
	// handlerRegistrations counts how many times setClient has built a
	// client and registered the event handler on it. It exists so tests can
	// prove every client setClient ever produces gets the handler exactly
	// once, which is what guarantees no call sequence can double-dispatch
	// events.
	handlerRegistrations int
	// pairedJID is the own chat JID of the account this bridge last knew
	// itself to be paired as, remembered at every connect (and whenever a
	// paired device is loaded) so a logout can still name the account whose
	// data is now to go. It has to be remembered rather than read: by the
	// time a server-side logout is dispatched, whatsmeow has already blanked
	// the device identity. Guarded by clientMu.
	pairedJID string
	// ingestPaused is pausedIngest's condition: set the instant loggedOut
	// records a logout — before the wipe — and cleared when a pairing is
	// next remembered. Never set by a mere disconnect, so a reconnect's
	// catch-up is kept. While pairErr is set the paired hook has refused
	// the current account, so the reconnects that follow, which remember
	// the same account again, do not lift the pause either.
	ingestPaused atomic.Bool
	// pairErr is the paired hook's last refusal, nil once it accepts: the
	// one record of "this run cannot serve the paired account", read by
	// Ready on every check and reported through Status so the dashboard
	// can say why.
	pairErr atomic.Pointer[string]

	// keepAliveLocked records that the lock in force was raised by missed
	// keepalives — the one lock a restored keepalive may lift. Cleared by
	// every change to a state other than connecting, so a stale
	// KeepAliveRestored from an old socket cannot lift a lock raised by a
	// disconnect, and consulted by connectErr so an already-connected
	// answer from the unanswering socket does not lift it either.
	keepAliveLocked atomic.Bool

	// lockSeq counts the locks lockLink raises, so a confirmLink started
	// for one lifts it only if no later lock has been raised since.
	// lockMu makes raising a lock and confirmLink's lifting of it one step
	// each, so neither can land between the other's check and its change.
	lockSeq atomic.Uint64
	lockMu  sync.Mutex
	// probe is the request confirmLink sends; nil means probeLink. A
	// field so tests can answer it without a socket.
	probe func(ctx context.Context, cl *whatsmeow.Client) error
	// confirmFirst, when set, replaces confirmRetryFirst for this bridge:
	// a field rather than a change to the package value, so a test can
	// shorten it without racing confirmLink loops other tests left running.
	confirmFirst time.Duration
	// download fetches a message's attachment; nil means downloadMessage.
	// A field so tests can hold a download open across a logout.
	download func(ctx context.Context, msg *waE2E.Message) ([]byte, error)

	// onLoggedOut runs once per logout, server- or user-initiated, with the
	// account that was logged out. See OnLoggedOut. onPaired runs whenever
	// the remembered account changes to a new one. See OnPaired.
	onLoggedOut func(ownJID string)
	onPaired    func(ownJID string) error
	// pairMu serializes remember end to end, hook included: whatsmeow
	// dispatches PairSuccess and Connected from separate goroutines, and
	// a second remember for the same account must not lift the ingest
	// pause while the first is still attaching the store.
	pairMu sync.Mutex
	// retryingHook is set while a goroutine is re-running a paired hook
	// that failed, on a timer — a connection that stays up gives no other
	// occasion to ask again.
	retryingHook atomic.Bool
	// logoutGen counts logouts, so a hook retry started for one pairing
	// can tell that a logout has happened since.
	logoutGen atomic.Uint64
	// logoutMu runs finishLogout one logout at a time; logouts counts
	// those in flight.
	logoutMu sync.Mutex
	logouts  sync.WaitGroup
	// logoutsPending counts logouts whose slow part has not finished.
	// PairQR refuses while it is above zero: until the client is rebuilt
	// the current one is the logged-out one, and a pairing on it would be
	// overwritten by the wipe and the rebuild still to come.
	logoutsPending atomic.Int32

	// recovering counts the pairing-recovery goroutines a logout has
	// started, so a test can cancel openCtx and wait for them to stop
	// before it touches the client the way a real pairing would.
	recovering sync.WaitGroup

	// Connection-health tracking behind Status(): the lifecycle state (one
	// of the connState constants), when it was entered, how many times the
	// session has reconnected after its first Connected, how many inbound
	// events failed to write to the store, and why the connection was last
	// lost. All fed by handleEvent; read by Status/IngestErrors/
	// LastDisconnect.
	state          atomic.Int32
	stateSince     atomic.Int64
	everConnected  atomic.Bool
	reconnects     atomic.Uint64
	ingestErrors   atomic.Uint64
	ingestErrOnce  sync.Once
	disconnectMu   sync.Mutex
	lastDisconnect string
}

// errInvalidRecipient is returned whenever a caller-supplied JID string
// cannot be parsed. It is deliberately generic per the invariant that
// errors never carry the JID that failed.
var errInvalidRecipient = errors.New("invalid recipient")

// Open opens (creating if necessary) the whatsmeow session store at
// <dataDir>/session.db and constructs a Bridge that decodes inbound events
// into st. It does not connect to WhatsApp; call Connect or PairQR for
// that.
//
// ctx must be process-scoped (serve's and setup's signal context, not a
// request-scoped one): a mid-run logout starts a recovery goroutine that
// runs for the rest of ctx's lifetime, waiting for a new pairing.
//
// roots confines which local files outbound media sends may read. Callers
// that never send (setup, status, doctor) should pass the zero value, which
// denies everything.
func Open(ctx context.Context, dataDir string, st Ingest, roots mediapath.Roots) (*Bridge, error) {
	dbPath := filepath.ToSlash(filepath.Join(dataDir, "session.db"))
	dsn := fmt.Sprintf(
		"file:%s?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)",
		dbPath,
	)

	container, err := sqlstore.New(ctx, "sqlite", dsn, waLog.Noop)
	if err != nil {
		return nil, fmt.Errorf("open session store: %w", err)
	}

	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		return nil, fmt.Errorf("load device: %w", err)
	}

	b := &Bridge{
		container: container, dataDir: dataDir,
		mediaRoots: roots, openedAt: time.Now(), catchUpGrace: defaultCatchUpGrace,
		diag: os.Stderr, openCtx: ctx, pairPoll: pairPollInterval,
		avatarHTTP: &http.Client{Timeout: avatarFetchTimeout},
	}
	b.store = &pausedIngest{next: st, paused: b.ingestPaused.Load}
	b.setClient(device)
	if device.ID == nil {
		b.setState(stUnpaired)
	} else {
		b.setState(stOffline)
	}
	return b, nil
}

// pausedIngest is the Ingest the bridge writes through: every write is
// dropped while paused reports true. It exists for the moment after a
// logout — whatsmeow dispatches events from more than one goroutine, so a
// history-sync batch can still be mid-flight when the account is wiped,
// and without this its remaining rows would land in whatever store the
// bridge is pointed at next. Dropping is silent by design: nothing that
// arrives for an unpaired device is data anyone may keep.
//
// next is a named field, not an embedded interface, on purpose: a method
// added to Ingest later must be written here too or the build fails, rather
// than being promoted straight through, past the pause.
type pausedIngest struct {
	next   Ingest
	paused func() bool
}

func (p *pausedIngest) UpsertChat(jid, name string, isGroup bool, lastMessageAt int64) error {
	if p.paused() {
		return nil
	}
	return p.next.UpsertChat(jid, name, isGroup, lastMessageAt)
}

func (p *pausedIngest) UpsertMessage(m store.Message) error {
	if p.paused() {
		return nil
	}
	return p.next.UpsertMessage(m)
}

func (p *pausedIngest) UpsertContact(jid, phone, pushName, fullName, businessName string) error {
	if p.paused() {
		return nil
	}
	return p.next.UpsertContact(jid, phone, pushName, fullName, businessName)
}

func (p *pausedIngest) UpsertLIDMapping(lid, pn string) error {
	if p.paused() {
		return nil
	}
	return p.next.UpsertLIDMapping(lid, pn)
}

func (p *pausedIngest) MarkRead(chatJID string, ids []string, readAt int64) error {
	if p.paused() {
		return nil
	}
	return p.next.MarkRead(chatJID, ids, readAt)
}

func (p *pausedIngest) InsertCall(id, peerJID string, ts int64, direction, status string, isVideo bool) error {
	if p.paused() {
		return nil
	}
	return p.next.InsertCall(id, peerJID, ts, direction, status, isVideo)
}

func (p *pausedIngest) FoldLIDs(resolve func(lid string) string) (store.FoldStats, error) {
	if p.paused() {
		return store.FoldStats{}, nil
	}
	return p.next.FoldLIDs(resolve)
}

// setClient builds a whatsmeow client for device, registers handleEvent on
// it, and makes it the Bridge's current client. It is the only way a
// client comes to exist on a Bridge, which is what guarantees every client
// has the handler registered exactly once — no call sequence of Connect
// and PairQR can ever double-dispatch events.
func (b *Bridge) setClient(device *waStore.Device) {
	c := whatsmeow.NewClient(device, waLog.Noop)
	// The handler acts only while c is still the bridge's client. A client
	// swapped out by a logout re-init keeps dispatching from its own
	// goroutines (a late LoggedOut from the old stream, say) and must not
	// reach the bridge's new pairing. The removal below is the tidy-up;
	// this check is the guarantee, because the removal cannot be done
	// here and now: whatsmeow holds its handler lock for the whole of a
	// dispatch, setClient runs inside one (a logout's re-init), and
	// RemoveEventHandler takes that lock — a deadlock, as whatsmeow's own
	// doc warns.
	id := c.AddEventHandler(func(evt any) {
		if b.wa() != c {
			return
		}
		b.handleEvent(evt)
	})

	b.clientMu.Lock()
	old, oldID := b.client, b.handlerID
	b.client = c
	b.handlerID = id
	b.handlerRegistrations++
	b.clientMu.Unlock()
	if old != nil {
		go old.RemoveEventHandler(oldID)
	}
	if device.ID != nil {
		b.remember(device.ID.ToNonAD().String())
	}
}

// rememberPaired records the account the current client is paired as, if
// any. Called on every Connected event: an in-process pairing fills in the
// device identity on the client setClient already built, so the identity
// known at setClient time is not the last word.
func (b *Bridge) rememberPaired() {
	own := b.wa().Store.ID
	if own == nil {
		return
	}
	b.remember(own.ToNonAD().String())
}

// remember stores own as the paired account and, when that is news — a
// first pairing, or a re-pairing after a logout cleared it — runs the
// paired hook outside the lock, so the hook may do I/O. Ingest resumes
// only if the hook accepted the pairing: the hook is what points the
// store at the account's file, and a write let through after it refused
// or failed would land in whatever file is attached — the pending one.
func (b *Bridge) remember(own string) {
	b.pairMu.Lock()
	defer b.pairMu.Unlock()
	b.rememberLocked(own)
}

// rememberLocked is remember with pairMu already held.
func (b *Bridge) rememberLocked(own string) {
	b.clientMu.Lock()
	changed := b.pairedJID != own
	b.pairedJID = own
	hook := b.onPaired
	b.clientMu.Unlock()
	// A hook that refused last time is asked again — at every later
	// connect, and on a timer meanwhile (a connection that stays up
	// offers no other occasion): its failure may have been passing (a
	// file still held open, a disk momentarily full), and a bridge that
	// never asked again would drop messages for as long as it ran.
	if hook != nil && (changed || b.unservable()) {
		err := hook(own)
		b.setPairErr(err)
		if err != nil {
			// Set, not merely left alone: a run that started unpaired was
			// never paused, and the pairing it cannot serve is about to
			// send its history.
			b.ingestPaused.Store(true)
			_, _ = fmt.Fprintf(b.diag, "whatsapp: paired, but this account cannot be served yet (%v) — nothing is stored or shown until that is fixed; retried shortly\n", err)
			b.retryHookLater(own)
		}
	}
	if b.unservable() {
		return
	}
	b.ingestPaused.Store(false)
}

// setPairErr records the paired hook's outcome: err, or nil once it
// accepted.
func (b *Bridge) setPairErr(err error) {
	if err == nil {
		b.pairErr.Store(nil)
		return
	}
	msg := err.Error()
	b.pairErr.Store(&msg)
}

// unservable reports whether the paired hook has refused the current
// account.
func (b *Bridge) unservable() bool { return b.pairErr.Load() != nil }

// hookRetryEvery is how often a failed paired hook is re-run while the
// account stays unservable. A field-like var so tests need not wait.
var hookRetryEvery = 30 * time.Second

// retryHookLater re-runs remember for own on a timer until the hook
// accepts, the account changes, or the bridge's context ends. One retrier
// at a time.
func (b *Bridge) retryHookLater(own string) {
	if !b.retryingHook.CompareAndSwap(false, true) {
		return
	}
	gen := b.logoutGen.Load()
	go func() {
		defer b.retryingHook.Store(false)
		for b.unservable() {
			select {
			case <-b.openCtx.Done():
				return
			case <-time.After(hookRetryEvery):
			}
			if !b.rememberIfStill(own, gen) {
				return
			}
		}
	}()
}

// rememberIfStill re-runs remember for own, unless own is no longer the
// paired account or a logout has happened since gen. The check and the
// hook run under pairMu, which loggedOut also takes to clear the
// account: a logout cannot slip in between, and a retry cannot re-adopt
// (re-create the directory of, and re-attach the store to) an account
// WhatsApp has just unlinked. It reports whether it ran.
func (b *Bridge) rememberIfStill(own string, gen uint64) bool {
	b.pairMu.Lock()
	defer b.pairMu.Unlock()
	b.clientMu.RLock()
	still := b.pairedJID == own
	b.clientMu.RUnlock()
	if !still || b.logoutGen.Load() != gen {
		return false
	}
	b.rememberLocked(own)
	return true
}

// OnPaired registers fn to run, with the account's own chat JID, whenever
// this bridge learns it is paired as an account it was not paired as
// before: at a pairing completed in this process, at one completed by
// another process (`setup`) and noticed by WaitForPairing, and at a
// re-pairing after a logout. It runs before events for that account can
// flow — at the device load for an external pairing, at the PairSuccess
// event for an in-process one, which whatsmeow dispatches (from the
// pairing goroutine) before the reconnect that carries the link-time
// sync — so what serve does in it (point the message store at the
// account's own file) is in place for the first write. The Connected
// event remembers the account too, as a backstop, and is a no-op when
// nothing changed.
//
// A bridge opened on an already-paired device remembers that account in
// Open, before any hook can be registered, so fn does not fire for it:
// the caller chose that account's files at startup itself.
//
// fn returning an error means this run cannot serve that account; the
// post-logout ingest pause then stays on, so nothing is written anywhere,
// and fn is asked again — at the next connect, and on a timer meanwhile.
func (b *Bridge) OnPaired(fn func(ownJID string) error) {
	b.clientMu.Lock()
	b.onPaired = fn
	b.clientMu.Unlock()
}

// Ready reports whether WhatsApp has confirmed this device is linked and
// the connection carrying that confirmation is still up — the one
// condition under which stored messages may be shown to anyone. It is the
// store guard's condition (store.Guard), asked on every read.
//
// It is derived from this bridge's own lifecycle state rather than from
// whatsmeow's IsLoggedIn, which stays true across a dropped socket while
// the auto-reconnect runs: a machine that lost its network would otherwise
// go on serving stored messages with nothing confirming they may be read.
func (b *Bridge) Ready() bool {
	// An authenticated socket for an account this run cannot serve (the
	// paired hook refused it, or its store could not be attached) is not
	// ready either: the store is still the pending one, and reads against
	// it would answer "no messages" for an account that has plenty.
	return connState(b.state.Load()) == stConnected && !b.unservable()
}

// OnLoggedOut registers fn to run when this bridge is logged out, whether
// by the phone (Linked devices > Log out, arriving as a server event) or
// by the local human (Logout). fn receives the own chat JID of the account
// that was logged out and runs synchronously, before the bridge rebuilds
// itself for a new pairing — so by the time anything can observe
// "unpaired", the account's data is already gone. It is the hook serve
// wires to the account wipe.
func (b *Bridge) OnLoggedOut(fn func(ownJID string)) {
	b.clientMu.Lock()
	b.onLoggedOut = fn
	b.clientMu.Unlock()
}

// errSessionNotCleared is what a logout returns when WhatsApp has unlinked
// the device but session.db could not be cleared of it locally.
var errSessionNotCleared = errors.New("logged out on WhatsApp's servers, but the local session could not be cleared — run `whatsapp-connect-mcp remove`, then `setup`, to pair again")

// loggedOut is the one path every logout goes through: it takes the
// remembered account (clearing it, so a second signal for the same logout
// cannot wipe twice), locks reads and pauses ingest, and then, on a
// goroutine of its own, scrubs what whatsmeow leaves behind in the session
// store, runs the logout hook, and rebuilds the client for a fresh
// pairing. The returned channel receives that second part's result.
//
// The split is what keeps a logout from stalling the process. The first
// part is the one that matters for safety, and it is done before this
// returns. The second can take seconds (a busy session store, a wipe
// waiting out a read in flight), and run inline it would hold whatsmeow's
// event dispatch, and every handler change queued behind it, for all of
// that time. Logouts finish one at a time, in order.
//
// The account wipe runs whether or not the session store could be
// cleared: WhatsApp has already unlinked the device, so its data is not
// this machine's to keep either way. What changes on that failure is what
// comes after — see finishLogout.
func (b *Bridge) loggedOut() <-chan error {
	// Under pairMu (then clientMu, the order remember takes them in), so
	// a paired hook running now finishes before the account is cleared,
	// and a retry queued behind this sees the logout and stops.
	b.pairMu.Lock()
	b.clientMu.Lock()
	own := b.pairedJID
	b.pairedJID = ""
	hook := b.onLoggedOut
	b.clientMu.Unlock()

	// Before anything is deleted: a history-sync batch still being
	// written on another goroutine must find its remaining writes dropped,
	// not landing in the store the wipe points at next.
	b.ingestPaused.Store(true)
	b.lockMu.Lock() // one step against a lock being lifted concurrently
	b.noteDisconnect("logged_out")
	b.setState(stUnpaired)
	b.lockMu.Unlock()
	b.setPairErr(nil) // the next pairing's hook decides afresh, and reads stay locked by the state
	// Only now, with reads locked, does the logout count move: a caller
	// that reads the new count (LogoutCount, before its lock check) then
	// fails that check, and one that read the old count is refused by
	// DownloadMedia. Counting first would leave a gap in which a caller
	// took the new count and still passed the lock.
	b.logoutGen.Add(1)
	b.pairMu.Unlock()

	done := make(chan error, 1)
	b.logouts.Add(1)
	b.logoutsPending.Add(1)
	go func() {
		defer b.logouts.Done()
		defer b.logoutsPending.Add(-1)
		b.logoutMu.Lock()
		defer b.logoutMu.Unlock()
		done <- b.finishLogout(own, hook)
	}()
	return done
}

// finishLogout is loggedOut's slow part: see there.
func (b *Bridge) finishLogout(own string, hook func(string)) error {
	if own == "" {
		// Nothing was paired as far as this bridge knows — a QR pairing
		// WhatsApp refused, say: there is no account to wipe and no device
		// row of ours to purge, and touching the session store would only
		// ever hurt. The client is still rebuilt, so the bridge can pair
		// again without a restart.
		b.reinitAfterLogout()
		return nil
	}
	purgeErr := b.purgeSessionLeftovers()
	if hook != nil {
		hook(own)
	}
	if purgeErr != nil {
		// The revoked device may still be in session.db. Re-reading it
		// would come back "paired" to a device WhatsApp has rejected — and,
		// through the paired hook, re-create the store just wiped. So: an
		// unsaved fresh device, no pairing wait, and an error that says
		// what to do. Nothing reads or ingests until the human acts.
		_, _ = fmt.Fprintln(b.diag, "whatsapp: could not clear the session store after the logout — run `whatsapp-connect-mcp remove`, then `setup`, to pair again")
		b.setClient(b.container.NewDevice())
		b.setState(stUnpaired)
		return errSessionNotCleared
	}
	b.reinitAfterLogout()
	return nil
}

// LogoutCount is how many logouts this bridge has seen. A caller that
// will write account files takes it before its lock check and before it
// resolves the account's directory, and passes it to DownloadMedia, which
// writes nothing if a logout has happened since: the directory may be one
// the wipe has already cleared.
func (b *Bridge) LogoutCount() uint64 { return b.logoutGen.Load() }

// waitLogouts blocks until every logout started so far has finished its
// slow part. For tests, and for Close.
func (b *Bridge) waitLogouts() { b.logouts.Wait() }

// purgeSessionLeftovers clears session.db of everything about the account
// that was just logged out. Deleting the device row cascades through every
// table keyed on it (keys, sessions, contacts, chat settings, app state);
// two tables are not keyed on it and are named here on purpose: the
// privacy tokens (one row per contact, naming them) and whatsmeow's LID
// map, a global table of which privacy identifier belongs to which phone
// number — both a list of who this account talked to, which is exactly
// what a logout is meant to leave nothing of.
//
// It goes through its own short-lived handle rather than the container's
// (which whatsmeow keeps private): both are WAL connections to the same
// file with a busy timeout, and every statement is idempotent against
// whatsmeow's own concurrent delete. Doing this synchronously also settles
// a race the server-side logout otherwise has — whatsmeow deletes the
// device row on another goroutine, and a re-init that read it first would
// come back paired to a device WhatsApp has already rejected.
func (b *Bridge) purgeSessionLeftovers() error {
	path := filepath.ToSlash(filepath.Join(b.dataDir, "session.db"))
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)")
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	for _, stmt := range []string{
		`DELETE FROM whatsmeow_device`,
		`DELETE FROM whatsmeow_privacy_tokens`,
		`DELETE FROM whatsmeow_lid_map`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// wa returns the current whatsmeow client. Callers use it for one
// operation and take it fresh next time — retaining it would pin a client
// a logout re-initialization has already replaced.
func (b *Bridge) wa() *whatsmeow.Client {
	b.clientMu.RLock()
	defer b.clientMu.RUnlock()
	return b.client
}

// reinitAfterLogout swaps in a fresh client for the (now empty) device
// store and starts waiting for a new pairing, so a serve that was logged
// out heals the moment the user re-pairs — no restart.
func (b *Bridge) reinitAfterLogout() {
	device, err := b.container.GetFirstDevice(b.openCtx)
	if err != nil {
		_, _ = fmt.Fprintln(b.diag,
			"whatsapp: could not reset the session after the logout — restart the server, then run `whatsapp-connect-mcp setup`")
		return
	}
	b.setClient(device)
	b.setState(stUnpaired)
	b.recovering.Add(1)
	go func() {
		defer b.recovering.Done()
		b.recoverPairing()
	}()
}

// recoverPairing waits (for the process lifetime, if need be) for a new
// pairing to appear, then reconnects. Runs only after a logout re-init.
func (b *Bridge) recoverPairing() {
	if err := b.WaitForPairing(b.openCtx); err != nil {
		if !errors.Is(err, context.Canceled) {
			_, _ = fmt.Fprintln(b.diag,
				"whatsapp: could not re-check pairing after the logout — restart the server, then run `whatsapp-connect-mcp setup`")
		}
		return
	}
	// Retried, with a doubling delay: the first attempt routinely lands on
	// the still-unauthenticated pairing socket (errPairingSocketOpen), and
	// whatsmeow's own post-pairing reconnect is a single try that nothing
	// else backs up. This is the only connect driver after a logout.
	_ = RetryConnect(b.openCtx, b.Connect, ConnectRetryFirst, ConnectRetryCap, func(err error, next time.Duration) {
		_, _ = fmt.Fprintf(b.diag, "whatsapp: reconnect after re-pairing failed: %v — retrying in %s\n", err, next)
	})
}

// Backoff for the connects nothing else retries: serve's startup connect
// and the reconnect after a re-pairing. The first retry comes after
// ConnectRetryFirst, doubling per failure up to ConnectRetryCap, forever.
// whatsmeow auto-reconnects only a connection that once existed, so a
// first connect that fails (a service manager starts serve at login,
// often before DNS answers) is retried by nothing else.
const (
	ConnectRetryFirst = 5 * time.Second
	ConnectRetryCap   = time.Minute
)

// RetryConnect calls connect until it succeeds or ctx is done, waiting a
// doubling delay from first up to most between attempts, and calls report
// with each failure and the wait before the next try. It returns nil on
// success and ctx.Err() on cancellation, never a connect error, since
// every one of those is retried. connect's errors are category-only
// (waErr) and do not wrap ctx.Err(), so cancellation is checked on ctx.
func RetryConnect(ctx context.Context, connect func(context.Context) error, first, most time.Duration, report func(err error, next time.Duration)) error {
	delay := first
	for {
		err := connect(ctx)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		report(err, delay)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay = min(2*delay, most)
	}
}

// Close disconnects the client, if connected, and closes the underlying
// session database.
func (b *Bridge) Close() error {
	b.waitLogouts() // a wipe in flight still needs the session store
	b.wa().Disconnect()
	if err := b.container.Close(); err != nil {
		return fmt.Errorf("close session store: %w", err)
	}
	return nil
}

// defaultCatchUpGrace bounds how long WaitForCatchUp will hold a read
// after a connect whose offline-sync-completed marker never arrives. The
// offline queue normally drains (and the marker arrives) within a few
// seconds of connecting.
const defaultCatchUpGrace = 15 * time.Second

// pairPollInterval is the default pairPoll: how often WaitForPairing
// re-reads the session store while waiting for pairing to complete.
const pairPollInterval = 15 * time.Second

// WaitForCatchUp blocks until the offline queue WhatsApp redelivers after
// a (re)connect has drained — signalled by OfflineSyncCompleted — so a
// read served afterwards reflects messages that arrived while the server
// was down, rather than a mirror that is knowably behind. It returns
// immediately when the session is already caught up (the steady state:
// two atomic loads), when the bridge has never connected, when ctx is
// cancelled, or at the grace deadline for a session whose completion
// marker never arrives.
func (b *Bridge) WaitForCatchUp(ctx context.Context) {
	const pollInterval = 50 * time.Millisecond
	for {
		cseq := b.connectedSeq.Load()
		if cseq == 0 || b.offlineSyncSeq.Load() > cseq {
			return
		}
		deadline := time.UnixMilli(b.connectedAtMs.Load()).Add(b.catchUpGrace)
		if !time.Now().Before(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollInterval):
		}
	}
}

// LastEventAt reports when handleEvent last saw any WhatsApp event, zero
// if none since Open. Together with OpenedAt it is the signal doctor's
// event-flow check reads.
func (b *Bridge) LastEventAt() time.Time {
	ts := b.lastEventAt.Load()
	if ts == 0 {
		return time.Time{}
	}
	return time.Unix(ts, 0)
}

// OpenedAt reports when this Bridge was constructed — the baseline the
// event-flow check falls back to for a session with no events yet.
func (b *Bridge) OpenedAt() time.Time {
	return b.openedAt
}

// NeedsPairing reports whether the session store has no paired device yet,
// i.e. PairQR must be run before Connect will do anything useful.
func (b *Bridge) NeedsPairing() bool {
	return b.wa().Store.ID == nil
}

// OwnJID returns the paired account's own chat JID — the phone JID with
// the device suffix stripped, which is both what a self-chat is addressed
// by and what stays stable across re-pairs of the same number. Empty when
// this install is not paired.
func (b *Bridge) OwnJID() string {
	own := b.wa().Store.ID
	if own == nil {
		return ""
	}
	return own.ToNonAD().String()
}

// LoggedIn reports whether the client is currently connected and
// authenticated with WhatsApp.
func (b *Bridge) LoggedIn() bool {
	return b.wa().IsLoggedIn()
}

// ReloadDevice re-reads the session store's device identity. When a paired
// device now exists while the current client is unpaired — pairing
// completed in another process — the bridge swaps to a fresh client for
// it. A no-op when already paired or still unpaired.
func (b *Bridge) ReloadDevice(ctx context.Context) error {
	if !b.NeedsPairing() {
		return nil
	}
	device, err := b.container.GetFirstDevice(ctx)
	if err != nil {
		return fmt.Errorf("reload device: %w", err)
	}
	if device.ID == nil {
		return nil
	}
	b.setClient(device)
	b.setState(stOffline)
	return nil
}

// WaitForPairing blocks until the session is paired, re-checking the
// session store every pairPoll — the one pairing-wait mechanism, used by
// serve at startup and by the logout recovery goroutine. Returns ctx.Err()
// on cancellation and nil once paired (immediately, if already paired).
func (b *Bridge) WaitForPairing(ctx context.Context) error {
	for b.NeedsPairing() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(b.pairPoll):
		}
		if err := b.ReloadDevice(ctx); err != nil {
			return err
		}
	}
	return nil
}

// PairQR runs the QR-code pairing flow: it connects the (unpaired) client
// and invokes show with each QR code payload as WhatsApp issues it, until
// the phone scans one and pairing succeeds, an error occurs, or ctx is
// cancelled. Must be called before Connect, and only when NeedsPairing is
// true.
func (b *Bridge) PairQR(ctx context.Context, show func(code string)) error {
	if b.logoutsPending.Load() > 0 {
		return errLogoutFinishing
	}
	b.setState(stConnecting)
	cl := b.wa()

	qrChan, err := cl.GetQRChannel(ctx)
	if err != nil {
		return b.waErr("start pairing", err)
	}
	if err := cl.ConnectContext(ctx); err != nil {
		return b.waErr("connect", err)
	}

	for item := range qrChan {
		switch item.Event {
		case whatsmeow.QRChannelEventCode:
			show(item.Code)
		case "success":
			return nil
		default:
			return fmt.Errorf("pairing failed: %s", item.Event)
		}
	}
	return errors.New("pairing channel closed unexpectedly")
}

// Connect brings an already-paired client online. The inbound event handler
// is already registered (Open does that once, up front), so calling
// Connect more than once cannot cause events to be dispatched twice. An
// already-connected client is success, not an error: with in-process
// pairing (the dashboard) and the background pairing wait both able to
// connect, the second caller must be a harmless no-op.
func (b *Bridge) Connect(ctx context.Context) error {
	b.setState(stConnecting)
	return b.connectErr(b.wa().ConnectContext(ctx))
}

// connectErr maps a ConnectContext error for Connect and its tests, and
// settles the state the attempt leaves behind. Success keeps stConnecting
// for the Connected event to advance; already-connected is success too,
// and lands in stConnected directly only when that socket has already
// authenticated (no Connected event will re-fire for it). An
// already-connected socket that has not — the pre-login socket a QR
// pairing is still using when the pairing poller races it — stays in
// stConnecting: whatsmeow drops that socket and reconnects, and the
// Connected event on the new one is the confirmation Ready waits for.
// Anything else classifies through waErr and lands in stOffline:
// no connection ever existed, so whatsmeow has nothing to auto-reconnect,
// and a status that kept saying "connecting" would be a lie the dashboard
// shows for as long as the process lives (the login-time race where the
// service starts before DNS is up did exactly that).
func (b *Bridge) connectErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, whatsmeow.ErrAlreadyConnected):
		// An authenticated socket that the keepalives have stopped
		// vouching for is not confirmed either: whatsmeow's IsLoggedIn
		// stays true on a dead socket, which is the whole reason the
		// keepalive lock exists. It lifts when a ping answers.
		if b.wa().IsLoggedIn() && !b.keepAliveLocked.Load() {
			b.setState(stConnected)
			return nil
		}
		// The socket is the pre-login one a QR pairing is still using.
		// whatsmeow drops it and reconnects on its own once pairing lands;
		// if that reconnect fails nothing else would ever try again, so
		// this is reported as a retryable failure — serve's connect loop
		// keeps calling until a Connect finds an authenticated socket.
		return errPairingSocketOpen
	}
	b.setState(stOffline)
	return b.waErr("connect", err)
}

// errPairingSocketOpen is Connect's answer while the unauthenticated
// pairing socket is still up: not a failure of anything, and not a success
// either — try again shortly.
var errPairingSocketOpen = errors.New("connect: the pairing connection is still open and not yet logged in — retrying")

// Logout unlinks this device from the account on WhatsApp's servers — the
// same operation as removing it under Linked devices on the phone — then
// resets to a fresh unpaired client ready to pair again, exactly like a
// server-initiated logout does. This is the counterpart to the local-only
// `remove` command, which deletes the session without telling WhatsApp.
func (b *Bridge) Logout(ctx context.Context) error {
	if b.NeedsPairing() {
		return errors.New("log out: this install is not paired")
	}
	if err := b.wa().Logout(ctx); err != nil {
		// whatsmeow's Logout is two steps: the unlink request, then the
		// local device delete. A failure in the first means nothing
		// changed anywhere; a failure in the second means WhatsApp has
		// already unlinked this device — it is logged out, whatever the
		// local store says — so the logout must be seen through here
		// rather than reported as if it had not happened: loggedOut's own
		// purge deletes the device row the failed step did not. whatsmeow
		// exports no sentinel for either step, so the first is recognised
		// by its sentinels-before-sending and its wording, and anything
		// else is taken as "unlinked": the direction in which a wrong
		// guess costs data on this machine, never data left behind.
		if errors.Is(err, whatsmeow.ErrNotLoggedIn) || errors.Is(err, whatsmeow.ErrClientIsNil) ||
			strings.Contains(err.Error(), "sending logout request") || strings.Contains(err.Error(), "Messenger") {
			return b.waErr("log out", err)
		}
		_, _ = fmt.Fprintln(b.diag, "whatsapp: unlinked on WhatsApp's servers, but the local session delete failed — finishing the logout locally")
	}
	// whatsmeow has deleted the device store; loggedOut wipes the account
	// and rebuilds on a fresh unpaired client so the same *Bridge can pair
	// again without a restart. Reads are locked once it returns; the wipe
	// is waited for, within a bound, so the caller can report its result.
	select {
	case err := <-b.loggedOut():
		return err
	case <-ctx.Done():
		return fmt.Errorf("log out: logged out and reads locked; the wipe is still finishing in the background: %w", ctx.Err())
	case <-time.After(logoutWaitMax):
		return errors.New("log out: logged out and reads locked; the wipe is still finishing in the background")
	}
}

// errLogoutFinishing is PairQR's answer while a logout is still deleting
// the previous account's data.
var errLogoutFinishing = errors.New("start pairing: the last logout is still finishing — try again in a moment")

// logoutWaitMax bounds how long Logout waits for the wipe to finish.
const logoutWaitMax = time.Minute

// Blocklist returns the JIDs the paired account has blocked, fetched live.
func (b *Bridge) Blocklist(ctx context.Context) ([]string, error) {
	bl, err := b.wa().GetBlocklist(ctx)
	if err != nil {
		return nil, b.waErr("fetch block list", err)
	}

	jids := make([]string, len(bl.JIDs))
	for i, j := range bl.JIDs {
		jids[i] = j.String()
	}
	return jids, nil
}

// GroupInfo returns a group's subject, description (topic), owner JID, and
// the JIDs of its admins (regular and super), all fetched live.
//
// The values are returned as scalars and a slice rather than a struct so
// this package stays out of mcpserv's imports: mcpserv's Live interface is
// satisfied structurally, which a named return type would break. Member
// JIDs are deliberately not returned here — list_group_participants already
// covers those.
func (b *Bridge) GroupInfo(ctx context.Context, groupJID string) (subject, description, ownerJID string, admins []string, err error) {
	jid, err := parseRecipient(groupJID)
	if err != nil {
		return "", "", "", nil, err
	}

	info, err := b.wa().GetGroupInfo(ctx, jid)
	if err != nil {
		return "", "", "", nil, b.waErr("fetch group info", err)
	}

	for _, p := range info.Participants {
		if p.IsAdmin || p.IsSuperAdmin {
			admins = append(admins, p.JID.String())
		}
	}
	return info.Name, info.Topic, info.OwnerJID.String(), admins, nil
}

// GroupParticipants returns the member JIDs of the given group, fetched
// live from WhatsApp.
func (b *Bridge) GroupParticipants(ctx context.Context, groupJID string) ([]string, error) {
	jid, err := parseRecipient(groupJID)
	if err != nil {
		return nil, err
	}

	info, err := b.wa().GetGroupInfo(ctx, jid)
	if err != nil {
		return nil, b.waErr("fetch group participants", err)
	}

	participants := make([]string, len(info.Participants))
	for i, p := range info.Participants {
		participants[i] = p.JID.String()
	}
	return participants, nil
}

// RequestOlderMessages asks the paired phone to send up to count messages
// from before the message identified by (chatJID, msgID, fromMe, ts), which
// must be one this store already holds — the phone anchors its reply on it.
//
// This is a peer message to the user's own account, not a message to any
// contact: nothing is delivered to anyone, and no send gate applies. It
// requests our own history from our own phone.
//
// The call returns as soon as the request is accepted. Whatever the phone
// decides to send arrives later as an ordinary history-sync event and is
// ingested through the same path as pair-time sync, so a caller learns the
// result by reading the store again rather than from a return value here.
// The phone may answer with fewer messages than asked for, or none at all.
//
// The anchor is passed as separate values rather than a struct so that this
// package stays absent from mcpserv's imports: mcpserv's Live interface is
// satisfied structurally, and naming a type here would end that.
func (b *Bridge) RequestOlderMessages(
	ctx context.Context, chatJID, msgID string, fromMe bool, ts int64, count int,
) error {
	chat, err := parseRecipient(chatJID)
	if err != nil {
		return err
	}

	info := &types.MessageInfo{
		MessageSource: types.MessageSource{Chat: chat, IsFromMe: fromMe},
		ID:            msgID,
		Timestamp:     time.Unix(ts, 0),
	}
	cl := b.wa()
	if _, err := cl.SendPeerMessage(ctx, cl.BuildHistorySyncRequest(info, count)); err != nil {
		return b.waErr("request older messages", err)
	}
	return nil
}

// DownloadMedia fetches the media referenced by ref (as produced by
// decodeMessage's MediaRef, a marshaled waE2E.Message) and writes it to
// destDir/filename, returning the written path. filename is untrusted: it
// originates from the remote sender (the WhatsApp message's own file name
// field), not this program, so it is validated to a single safe path
// component — see sanitizeMediaFilename — before any network call and
// before it is ever joined onto destDir. A caller that has already
// sanitized filename (e.g. mcpserv's tool boundary) still passes through
// this same check: DownloadMedia must never trust that a caller did.
func (b *Bridge) DownloadMedia(ctx context.Context, since uint64, ref []byte, destDir, filename string) (string, error) {
	var msg waE2E.Message
	if err := proto.Unmarshal(ref, &msg); err != nil {
		return "", errors.New("invalid media reference")
	}

	safeName, err := sanitizeMediaFilename(filename)
	if err != nil {
		return "", err
	}

	// The fetch is over HTTP and does not depend on the socket, so a
	// logout can land while it runs, and its wipe can delete destDir
	// meanwhile. The file is written only if no logout has happened since
	// since, the LogoutCount the caller took before its own lock check and
	// before it chose destDir, under logoutMu, which the wipe holds: a logout
	// after the check waits for the write and then deletes the file with
	// the rest, and one before it is seen here. Otherwise the logged-out
	// account's media would be written back after the wipe reported
	// success, in a directory nothing revisits.
	download := b.download
	if download == nil {
		download = b.downloadMessage
	}
	data, err := download(ctx, &msg)
	if err != nil {
		return "", b.waErr("download media", err)
	}

	b.logoutMu.Lock()
	defer b.logoutMu.Unlock()
	if b.logoutGen.Load() != since {
		return "", store.ErrLocked
	}
	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return "", fileErr("create media directory", err)
	}

	path := filepath.Join(destDir, safeName)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", fileErr("write media file", err)
	}
	return path, nil
}

// sanitizeMediaFilename validates filename before it becomes a path
// component. filename must already be a single path component: if
// filepath.Base(filename) differs from filename at all (any directory
// prefix, "..", a trailing separator) or reduces to empty, ".", or "..",
// it is rejected outright rather than silently normalized to its base
// name — a crafted filename (e.g. "../../../../evil.txt") is a category
// error here, not a filename quietly rewritten to "evil.txt". Only a bare
// filename passes; nothing about it lets the caller address any path
// outside the directory it is joined onto.
func sanitizeMediaFilename(filename string) (string, error) {
	base := filepath.Base(filename)
	if base != filename || base == "" || base == "." || base == ".." || strings.ContainsAny(base, `/\`) {
		return "", errors.New("invalid media filename")
	}
	return base, nil
}

// downloadMessage fetches the media attachment carried by msg. Client.Download
// requires the specific attachment type rather than the whole message
// (its deprecated DownloadAny wrapper does this same dispatch internally).
func (b *Bridge) downloadMessage(ctx context.Context, msg *waE2E.Message) ([]byte, error) {
	cl := b.wa()
	switch {
	case msg.GetImageMessage() != nil:
		return cl.Download(ctx, msg.GetImageMessage())
	case msg.GetVideoMessage() != nil:
		return cl.Download(ctx, msg.GetVideoMessage())
	case msg.GetPtvMessage() != nil:
		return cl.Download(ctx, msg.GetPtvMessage())
	case msg.GetAudioMessage() != nil:
		return cl.Download(ctx, msg.GetAudioMessage())
	case msg.GetDocumentMessage() != nil:
		return cl.Download(ctx, msg.GetDocumentMessage())
	case msg.GetStickerMessage() != nil:
		return cl.Download(ctx, msg.GetStickerMessage())
	default:
		return nil, whatsmeow.ErrNothingDownloadableFound
	}
}

// parseRecipient parses s as a JID, rejecting the empty JID. The returned
// error never includes s.
func parseRecipient(s string) (types.JID, error) {
	jid, err := types.ParseJID(s)
	if err != nil || jid.User == "" {
		return types.JID{}, errInvalidRecipient
	}
	return jid, nil
}

// waErr classifies an error from a whatsmeow call into a category-only
// message. It upgrades the generic not-connected category to an explicit
// "no longer paired" one when this bridge has no device identity — the
// state a mid-run logout leaves behind, where "reconnect" is not the fix.
func (b *Bridge) waErr(op string, err error) error {
	if (errors.Is(err, whatsmeow.ErrNotConnected) || errors.Is(err, whatsmeow.ErrNotLoggedIn)) && b.NeedsPairing() {
		return fmt.Errorf("%s: this install is no longer paired — run `whatsapp-connect-mcp setup` to pair again", op)
	}
	return waErrCategory(op, err)
}

// waErrCategory classifies an error from a whatsmeow client call into a
// category-only message safe to surface through gate and MCP tool results.
// The underlying error text is never included: whatsmeow's own error
// types can embed raw protocol nodes carrying JIDs or message content.
func waErrCategory(op string, err error) error {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%s: timed out", op)
	case errors.Is(err, whatsmeow.ErrNotConnected), errors.Is(err, whatsmeow.ErrNotLoggedIn):
		return fmt.Errorf("%s: not connected to WhatsApp", op)
	case errors.Is(err, whatsmeow.ErrIQNotFound), errors.Is(err, whatsmeow.ErrIQNotAuthorized), errors.Is(err, whatsmeow.ErrIQForbidden):
		return fmt.Errorf("%s: recipient not found or not reachable", op)
	default:
		return fmt.Errorf("%s: WhatsApp request failed", op)
	}
}

// fileErr classifies a local filesystem error into a category-only message
// that never includes the path involved.
func fileErr(op string, err error) error {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("%s: file not found", op)
	case errors.Is(err, os.ErrPermission):
		return fmt.Errorf("%s: permission denied", op)
	default:
		return fmt.Errorf("%s: file error", op)
	}
}
