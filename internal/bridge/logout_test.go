package bridge

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/idle-sync/whatsapp-connect-mcp/internal/mediapath"
)

// TestReadyOnlyWhileConnected: Ready is the store guard's condition, so it
// must be true in exactly one lifecycle state — connected — and fall back
// to false the instant anything else happens to the connection. A dropped
// socket that whatsmeow is quietly reconnecting is not "confirmed".
func TestReadyOnlyWhileConnected(t *testing.T) {
	b, _ := newTestBridge(t)

	if b.Ready() {
		t.Fatal("fresh unpaired bridge reports Ready")
	}
	b.setState(stOffline)
	if b.Ready() {
		t.Fatal("paired-but-offline bridge reports Ready")
	}
	b.setState(stConnecting)
	if b.Ready() {
		t.Fatal("connecting bridge reports Ready")
	}

	b.handleEvent(&events.Connected{})
	if !b.Ready() {
		t.Fatal("bridge is not Ready after the Connected event")
	}

	for name, evt := range map[string]any{
		"Disconnected":   &events.Disconnected{},
		"StreamReplaced": &events.StreamReplaced{},
		"ConnectFailure": &events.ConnectFailure{},
		"TemporaryBan":   &events.TemporaryBan{},
		"ClientOutdated": &events.ClientOutdated{},
	} {
		b.handleEvent(&events.Connected{})
		b.handleEvent(evt)
		if b.Ready() {
			t.Errorf("bridge still Ready after %s", name)
		}
	}
}

// sessionDB opens b's session.db directly, for seeding and inspecting the
// rows a logout must clear.
func sessionDB(t *testing.T, b *Bridge) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(b.dataDir, "session.db"))+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatalf("open session.db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func countRows(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

// TestLoggedOutWipesAccountAndSessionLeftovers: the server-side logout
// must (1) hand the logout hook the account that was paired — by then
// whatsmeow has blanked the device, so it has to have been remembered —
// (2) empty the session tables whatsmeow's own cascade misses, and (3) run
// the hook exactly once even if the signal repeats.
func TestLoggedOutWipesAccountAndSessionLeftovers(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	b, err := Open(ctx, t.TempDir(), &fakeIngest{}, mediapath.Roots{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	b.pairPoll = 10 * time.Millisecond

	pairContainer(t, b)
	device, err := b.container.GetFirstDevice(ctx)
	if err != nil {
		t.Fatalf("GetFirstDevice: %v", err)
	}
	b.setClient(device)

	// A privacy-token row: one of the tables whatsmeow's device delete
	// does not cascade into, and one that names a contact.
	db := sessionDB(t, b)
	if _, err := db.Exec(`INSERT INTO whatsmeow_privacy_tokens (our_jid, their_jid, token, timestamp) VALUES (?, ?, ?, ?)`,
		device.ID.String(), "15559876543@s.whatsapp.net", []byte{1, 2, 3}, 1); err != nil {
		t.Fatalf("seed privacy token: %v", err)
	}

	var hookCalls []string
	b.OnLoggedOut(func(own string) { hookCalls = append(hookCalls, own) })

	// whatsmeow deletes the device before dispatching LoggedOut.
	if err := b.container.DeleteDevice(ctx, device); err != nil {
		t.Fatalf("DeleteDevice: %v", err)
	}
	b.handleEvent(&events.LoggedOut{})
	b.waitLogouts() // the wipe runs off the event dispatch

	if want := []string{"15551234567@s.whatsapp.net"}; len(hookCalls) != 1 || hookCalls[0] != want[0] {
		t.Fatalf("logout hook calls = %v, want %v", hookCalls, want)
	}
	if n := countRows(t, db, "whatsmeow_privacy_tokens"); n != 0 {
		t.Fatalf("%d privacy-token rows survive the logout, want 0", n)
	}
	if !b.NeedsPairing() {
		t.Fatal("bridge still reports paired after LoggedOut")
	}
	if b.Ready() {
		t.Fatal("bridge reports Ready after LoggedOut")
	}

	b.handleEvent(&events.LoggedOut{})
	b.waitLogouts() // the wipe runs off the event dispatch
	if len(hookCalls) != 1 {
		t.Fatalf("a repeated LoggedOut ran the hook again: %v", hookCalls)
	}
}

// TestLoggedOutWithoutAccountSkipsHook: a logout signal on a bridge that
// never knew an account has nothing to wipe and must not call the hook
// with an empty JID (which would resolve to the pending directory).
func TestLoggedOutWithoutAccountSkipsHook(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b, err := Open(ctx, t.TempDir(), &fakeIngest{}, mediapath.Roots{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	b.pairPoll = time.Hour

	called := false
	b.OnLoggedOut(func(string) { called = true })
	b.handleEvent(&events.LoggedOut{})
	b.waitLogouts() // the wipe runs off the event dispatch
	if called {
		t.Fatal("logout hook ran for a bridge that was never paired")
	}
}

// TestConnectedRemembersInProcessPairing: pairing through PairQR fills the
// device identity in on a client built while unpaired, so the account has
// to be picked up at connect time, not only when a client is built.
func TestConnectedRemembersInProcessPairing(t *testing.T) {
	b, _ := newTestBridge(t)
	if got := b.pairedJID; got != "" {
		t.Fatalf("unpaired bridge remembers %q", got)
	}
	pairContainer(t, b)
	device, err := b.container.GetFirstDevice(context.Background())
	if err != nil {
		t.Fatalf("GetFirstDevice: %v", err)
	}
	// Mimic PairQR: the existing client's store gains an identity in place.
	b.wa().Store.ID = device.ID

	b.handleEvent(&events.Connected{})
	if got, want := b.pairedJID, "15551234567@s.whatsapp.net"; got != want {
		t.Fatalf("pairedJID after Connected = %q, want %q", got, want)
	}
}

// loggedOutBridge is newTestBridge for tests that log the bridge out and
// then emulate an in-process re-pairing by writing the client's identity
// the way whatsmeow does. A logout starts the pairing-recovery goroutine,
// which polls that same identity; settle cancels the bridge's context and
// waits for it, so the test's write is not a data race against it.
func loggedOutBridge(t *testing.T) (*Bridge, *fakeIngest, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	fake := &fakeIngest{}
	b, err := Open(ctx, t.TempDir(), fake, mediapath.Roots{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { cancel(); _ = b.Close() })
	b.pairPoll = time.Hour
	return b, fake, func() { cancel(); b.recovering.Wait() }
}

// TestKeepAliveMissesLockAfterTwo: one unanswered ping is a blip and must
// not lock reads; two in a row is a link nothing has confirmed — and the
// only signal for a socket that died quietly, since whatsmeow's forced
// reconnect after three minutes dispatches no Disconnected. A ping that
// answers again unlocks, since no Connected will follow on the same
// socket; a real disconnect or a logout is not undone by it.
func TestKeepAliveMissesLockAfterTwo(t *testing.T) {
	b, _ := newTestBridge(t)
	b.handleEvent(&events.Connected{})
	b.handleEvent(&events.KeepAliveTimeout{ErrorCount: 1})
	if !b.Ready() {
		t.Fatal("a single missed keepalive locked reads")
	}
	// LastSuccess after the connect: a timeout from the current socket.
	b.handleEvent(&events.KeepAliveTimeout{ErrorCount: 2, LastSuccess: time.Now().Add(time.Second)})
	if b.Ready() {
		t.Fatal("two missed keepalives left reads open")
	}
	b.handleEvent(&events.KeepAliveRestored{})
	if !b.Ready() {
		t.Fatal("reads still locked after the keepalive was restored")
	}

	b.handleEvent(&events.Disconnected{})
	b.handleEvent(&events.KeepAliveRestored{})
	if b.Ready() {
		t.Fatal("KeepAliveRestored overrode a real disconnect")
	}
}

// TestPairedHookRefusalPausesIngestAndLocksReads: when the paired hook
// cannot serve the account (serve stops for a restart), nothing may be
// written — the store is still pointed at the pending file — and nothing
// may be read from that file either, connected or not. A run that started
// unpaired was never paused before, so the refusal must pause it itself.
func TestPairedHookRefusalPausesIngestAndLocksReads(t *testing.T) {
	b, fake := newTestBridge(t) // started unpaired: ingest never paused
	b.OnPaired(func(string) error { return errors.New("restart required") })

	jid := types.JID{User: "15551234567", Server: types.DefaultUserServer}
	b.wa().Store.ID = &jid
	b.handleEvent(&events.PairSuccess{ID: jid})
	b.handleEvent(messageEvent(dmSource(false), "Alice", &waE2E.Message{Conversation: proto.String("hi")}))
	b.handleEvent(&events.Connected{})
	b.handleEvent(messageEvent(dmSource(false), "Alice", &waE2E.Message{Conversation: proto.String("again")}))
	if len(fake.messages) != 0 {
		t.Fatalf("%d messages stored after the paired hook refused the account, want 0", len(fake.messages))
	}
	if b.Ready() {
		t.Fatal("Ready while the paired account cannot be served — reads would answer from the pending store")
	}
}

// TestReplacedClientCannotReachTheBridge: a client swapped out by a logout
// re-init must lose its handler, or a late event from its own goroutines
// (a duplicate LoggedOut from the old stream) would act on the new
// pairing. Proven through whatsmeow's own registration count.
func TestReplacedClientCannotReachTheBridge(t *testing.T) {
	b, _, settle := loggedOutBridge(t)
	pairContainer(t, b)
	if err := b.ReloadDevice(context.Background()); err != nil {
		t.Fatalf("ReloadDevice: %v", err)
	}
	old, oldID := b.wa(), b.handlerID

	b.handleEvent(&events.LoggedOut{})
	b.waitLogouts() // the wipe runs off the event dispatch
	settle()
	if b.wa() == old {
		t.Fatal("precondition: the logout did not replace the client")
	}
	// The removal is asynchronous (whatsmeow's handler lock is held for
	// the dispatch setClient runs inside), so give it a moment; the
	// handler's own is-this-still-my-client check covers the gap.
	// RemoveEventHandler reports whether a registration was found — false
	// means the bridge's handler is already off the old client.
	time.Sleep(100 * time.Millisecond)
	if old.RemoveEventHandler(oldID) {
		t.Fatal("the replaced client still had the bridge's handler registered")
	}
}

// TestPairSuccessUnpausesIngestBeforeConnected: after a logout the ingest
// pause must end at the pairing itself, not at the Connected event —
// whatsmeow dispatches Connected from a goroutine after further
// round-trips, by which time the link-time history sync is already being
// handled, and every row of it would otherwise be dropped. The paired
// hook (serve's store attach) fires at the same moment, before any write.
func TestPairSuccessUnpausesIngestBeforeConnected(t *testing.T) {
	b, fake, settle := loggedOutBridge(t)
	var paired []string
	b.OnPaired(func(own string) error { paired = append(paired, own); return nil })
	msg := func() *events.Message {
		return messageEvent(dmSource(false), "Alice", &waE2E.Message{Conversation: proto.String("hi")})
	}

	b.handleEvent(&events.LoggedOut{})
	b.waitLogouts() // the wipe runs off the event dispatch
	b.handleEvent(msg())
	if len(fake.messages) != 0 {
		t.Fatalf("a write after the logout was stored: %d messages, want 0", len(fake.messages))
	}

	// In-process pairing: whatsmeow fills the identity in on the existing
	// client and dispatches PairSuccess, then reconnects.
	settle()
	jid := types.JID{User: "15551234567", Server: types.DefaultUserServer}
	b.wa().Store.ID = &jid
	b.handleEvent(&events.PairSuccess{ID: jid})
	if want := []string{"15551234567@s.whatsapp.net"}; len(paired) != 1 || paired[0] != want[0] {
		t.Fatalf("paired hook calls at PairSuccess = %v, want %v", paired, want)
	}
	b.handleEvent(msg()) // history-sync traffic, before Connected
	if len(fake.messages) != 1 {
		t.Fatalf("a write between PairSuccess and Connected was dropped: %d messages, want 1", len(fake.messages))
	}

	b.handleEvent(&events.Connected{})
	if len(paired) != 1 {
		t.Fatalf("Connected re-fired the paired hook for the same pairing: %v", paired)
	}
}

// TestIngestPausedAfterLogoutUntilRepaired: writes arriving after a logout
// (a history-sync batch still mid-flight on another goroutine) must be
// dropped rather than land in whatever store the bridge is pointed at
// next; a new pairing lets writes through again. A plain disconnect
// pauses nothing.
func TestIngestPausedAfterLogoutUntilRepaired(t *testing.T) {
	b, fake := newTestBridge(t)
	msg := func() *events.Message {
		return messageEvent(dmSource(false), "Alice", &waE2E.Message{Conversation: proto.String("hi")})
	}

	b.handleEvent(&events.Disconnected{})
	b.handleEvent(msg())
	if len(fake.messages) != 1 {
		t.Fatalf("a disconnect dropped a write: %d messages stored, want 1", len(fake.messages))
	}

	b.handleEvent(&events.LoggedOut{})
	b.waitLogouts() // the wipe runs off the event dispatch
	b.handleEvent(msg())
	if len(fake.messages) != 1 {
		t.Fatalf("a write after the logout was stored: %d messages, want still 1", len(fake.messages))
	}

	pairContainer(t, b)
	if err := b.ReloadDevice(context.Background()); err != nil {
		t.Fatalf("ReloadDevice: %v", err)
	}
	b.handleEvent(msg())
	if len(fake.messages) != 2 {
		t.Fatalf("a write after re-pairing was dropped: %d messages, want 2", len(fake.messages))
	}
}

// TestOnPairedFiresOnceForEachNewPairing: the paired hook is what points
// the store back at the account after a wipe, so it must fire for a
// pairing noticed from the device store (setup in another process), for
// one completed in this process (identity filled in, then Connected), and
// again after a logout — but not for every Connected on the same pairing.
func TestOnPairedFiresOnceForEachNewPairing(t *testing.T) {
	b, _, settle := loggedOutBridge(t)
	var paired []string
	b.OnPaired(func(own string) error { paired = append(paired, own); return nil })

	pairContainer(t, b)
	if err := b.ReloadDevice(context.Background()); err != nil {
		t.Fatalf("ReloadDevice: %v", err)
	}
	b.handleEvent(&events.Connected{})
	b.handleEvent(&events.Connected{}) // a reconnect on the same pairing
	if want := []string{"15551234567@s.whatsapp.net"}; len(paired) != 1 || paired[0] != want[0] {
		t.Fatalf("paired hook calls = %v, want exactly %v", paired, want)
	}

	b.handleEvent(&events.LoggedOut{})
	b.waitLogouts() // the wipe runs off the event dispatch
	settle()
	b.wa().Store.ID = &types.JID{User: "15551234567", Server: types.DefaultUserServer} // in-process re-pair
	b.handleEvent(&events.Connected{})
	if len(paired) != 2 {
		t.Fatalf("paired hook calls after a logout and re-pair = %v, want two", paired)
	}
}

// TestPairedHookIsRetriedUntilItSucceeds: a hook that failed once (a file
// still held open, a disk momentarily full) is asked again at the next
// connect; while it keeps failing, Status names the failure and nothing
// is stored or readable, and the first success lifts all of that.
func TestPairedHookIsRetriedUntilItSucceeds(t *testing.T) {
	b, fake := newTestBridge(t)
	failures := 2
	calls := 0
	b.OnPaired(func(string) error {
		calls++
		if calls <= failures {
			return errors.New("disk full")
		}
		return nil
	})
	msg := func(text string) *events.Message {
		return messageEvent(dmSource(false), "Alice", &waE2E.Message{Conversation: proto.String(text)})
	}

	jid := types.JID{User: "15551234567", Server: types.DefaultUserServer}
	b.wa().Store.ID = &jid
	b.handleEvent(&events.PairSuccess{ID: jid}) // attempt 1: fails
	b.handleEvent(&events.Connected{})          // attempt 2: fails
	b.handleEvent(msg("dropped"))
	if len(fake.messages) != 0 || b.Ready() {
		t.Fatalf("stored %d / Ready %v while the hook keeps failing, want 0 / false", len(fake.messages), b.Ready())
	}
	if got := b.Status().PairError; got != "disk full" {
		t.Fatalf("Status.PairError = %q, want the hook's failure", got)
	}

	b.handleEvent(&events.Connected{}) // attempt 3: succeeds
	b.handleEvent(msg("kept"))
	if calls != 3 {
		t.Fatalf("hook called %d times, want 3 (retried at each connect until it succeeded)", calls)
	}
	if len(fake.messages) != 1 || !b.Ready() {
		t.Fatalf("stored %d / Ready %v after the hook succeeded, want 1 / true", len(fake.messages), b.Ready())
	}
	if got := b.Status().PairError; got != "" {
		t.Fatalf("Status.PairError = %q after success, want empty", got)
	}
}

// TestLoggedOutWithoutAccountStillRebuildsTheClient: a logout on a bridge
// that never remembered an account (a QR pairing WhatsApp refused) wipes
// nothing — but still rebuilds the client, so a later pairing is picked
// up without a restart.
func TestLoggedOutWithoutAccountStillRebuildsTheClient(t *testing.T) {
	b, _, settle := loggedOutBridge(t)
	old, regs := b.wa(), b.handlerRegistrations
	b.handleEvent(&events.LoggedOut{})
	b.waitLogouts() // the wipe runs off the event dispatch
	settle()
	if b.wa() == old || b.handlerRegistrations != regs+1 {
		t.Fatal("a logout with no remembered account left the old client in place")
	}
}

// TestLogoutWordingPinnedToWhatsmeow: Logout tells a failed unlink request
// ("nothing changed") from a failed local delete ("WhatsApp already
// unlinked us") by the wording of whatsmeow's send-step error, which
// whatsmeow does not export as a sentinel. This pins that wording to the
// vendored copy, so a whatsmeow bump that rewords it fails here rather
// than turning a failed unlink into a local wipe.
func TestLogoutWordingPinnedToWhatsmeow(t *testing.T) {
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "go.mau.fi/whatsmeow").Output()
	if err != nil {
		t.Skipf("go list: %v", err)
	}
	src, err := os.ReadFile(filepath.Join(strings.TrimSpace(string(out)), "client.go"))
	if err != nil {
		t.Fatalf("read whatsmeow client.go: %v", err)
	}
	for _, want := range []string{`"error sending logout request: %w"`, `"can't logout with Messenger credentials"`} {
		if !strings.Contains(string(src), want) {
			t.Fatalf("whatsmeow's Logout no longer contains %s — update Bridge.Logout's classifier", want)
		}
	}
}

// TestStaleKeepAliveTimeoutIsUndoneByTheCurrentSocket: a timeout from a
// socket that has since been replaced locks, but the current socket
// answering confirmLink's request lifts that lock; no restored event
// would ever come for it.
func TestStaleKeepAliveTimeoutIsUndoneByTheCurrentSocket(t *testing.T) {
	b, _ := newTestBridge(t)
	b.probe = func(context.Context, *whatsmeow.Client) error { return nil }
	b.handleEvent(&events.Connected{})
	b.handleEvent(&events.KeepAliveTimeout{ErrorCount: 5, LastSuccess: time.Now().Add(-time.Minute)})
	eventually(t, "the current socket's answer to lift the lock", b.Ready)
}

// TestKeepAliveLocksSocketWithNoAnsweredPing: whatsmeow seeds a socket's
// LastSuccess when its keepalive loop starts, after the handshake but
// before Connected. A socket that dies before its first ping is answered
// reports that seed, slightly older than the connect, and must still lock.
func TestKeepAliveLocksSocketWithNoAnsweredPing(t *testing.T) {
	b, _ := newTestBridge(t)
	b.probe = func(context.Context, *whatsmeow.Client) error { return errors.New("no answer") }
	b.handleEvent(&events.Connected{})
	// The loop started well before Connected: a login that took minutes.
	b.handleEvent(&events.KeepAliveTimeout{ErrorCount: 2, LastSuccess: time.Now().Add(-3 * time.Minute)})
	time.Sleep(50 * time.Millisecond)
	if b.Ready() {
		t.Fatal("a socket that never answered a ping kept reads open")
	}
}

// TestDisconnectedLeavesUnpairedAlone: a logout leaves the bridge
// unpaired; a Disconnected from the socket the logout closed, landing
// afterwards, must not turn that into "connecting", which nothing would
// ever change again.
func TestDisconnectedLeavesUnpairedAlone(t *testing.T) {
	b, _ := newTestBridge(t)
	b.setState(stUnpaired)
	b.handleEvent(&events.Disconnected{})
	if got := connState(b.state.Load()); got != stUnpaired {
		t.Fatalf("state after a late Disconnected = %v, want unpaired", got)
	}
}

// TestDisconnectedLocksWithNoSocketToConfirm: whatsmeow's IsLoggedIn
// stays true across a drop, so it must not keep reads open; with no socket
// to confirm, the lock holds.
func TestDisconnectedLocksWithNoSocketToConfirm(t *testing.T) {
	b, _ := newTestBridge(t)
	b.handleEvent(&events.Connected{})
	b.handleEvent(&events.Disconnected{})
	if b.Ready() {
		t.Fatal("reads open after a Disconnected")
	}
}

// TestHookRetryStopsAtALogout: a retry queued for a pairing must not run
// once a logout has happened, even if the same account has paired again
// since; the retry belongs to the pairing that was logged out.
func TestHookRetryStopsAtALogout(t *testing.T) {
	b, _ := newTestBridge(t)
	calls := 0
	b.OnPaired(func(string) error { calls++; return errors.New("disk full") })
	const own = "15551234567@s.whatsapp.net"
	b.remember(own)
	gen := b.logoutGen.Load()

	if err := <-b.loggedOut(); err != nil {
		t.Fatalf("loggedOut: %v", err)
	}
	if b.rememberIfStill(own, gen) {
		t.Fatal("a retry ran after the logout")
	}
	b.remember(own) // the same number pairs again
	before := calls
	if b.rememberIfStill(own, gen) || calls != before {
		t.Fatal("a retry from before the logout re-ran the hook for the new pairing")
	}
}

// TestLoggedOutLocksBeforeTheWipe: reads lock the moment loggedOut
// returns, while the wipe, which can take seconds, runs on its own and
// does not hold the caller (whatsmeow's event dispatch).
func TestLoggedOutLocksBeforeTheWipe(t *testing.T) {
	b, _ := newTestBridge(t)
	release := make(chan struct{})
	b.OnLoggedOut(func(string) { <-release })
	b.remember("15551234567@s.whatsapp.net")
	b.handleEvent(&events.Connected{})

	returned := make(chan struct{})
	go func() { b.handleEvent(&events.LoggedOut{}); close(returned) }()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("the LoggedOut handler waited for the wipe")
	}
	if b.Ready() {
		t.Fatal("reads open while the wipe was still running")
	}
	close(release)
	b.waitLogouts()
}

// eventually waits up to two seconds for cond.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestConfirmLinkLiftsALateDisconnected: a Disconnected that lands after
// the new socket's Connected locks, and the new socket's answer lifts it.
func TestConfirmLinkLiftsALateDisconnected(t *testing.T) {
	b, _ := newTestBridge(t)
	b.probe = func(context.Context, *whatsmeow.Client) error { return nil }
	b.handleEvent(&events.Connected{})
	b.handleEvent(&events.Disconnected{})
	eventually(t, "the answer to lift the lock", b.Ready)
}

// TestConfirmLinkKeepsTheLockWithoutAnAnswer: no answer, no unlock, and
// it keeps asking.
func TestConfirmLinkKeepsTheLockWithoutAnAnswer(t *testing.T) {
	prev := confirmRetryFirst
	confirmRetryFirst = time.Millisecond
	t.Cleanup(func() { confirmRetryFirst = prev })
	b, _ := newTestBridge(t)
	var asked atomic.Int32
	b.probe = func(context.Context, *whatsmeow.Client) error { asked.Add(1); return errors.New("timeout") }
	b.handleEvent(&events.Connected{})
	b.handleEvent(&events.Disconnected{})
	eventually(t, "a second request", func() bool { return asked.Load() >= 2 })
	if b.Ready() {
		t.Fatal("reads opened with no answer")
	}
	b.handleEvent(&events.Connected{}) // ends the asking
}

// TestConfirmLinkYieldsToALaterLock: an answer for a lock that a later
// one has superseded lifts nothing, and neither does one for a client
// that has been replaced.
func TestConfirmLinkYieldsToALaterLock(t *testing.T) {
	b, _ := newTestBridge(t)
	release := make(chan struct{})
	var calls atomic.Int32
	b.probe = func(context.Context, *whatsmeow.Client) error {
		if calls.Add(1) == 1 {
			<-release // the first lock's answer, held back
			return nil
		}
		return errors.New("no answer") // the later lock's requests
	}
	b.handleEvent(&events.Connected{})
	b.handleEvent(&events.Disconnected{})
	eventually(t, "the first request", func() bool { return calls.Load() >= 1 })
	b.handleEvent(&events.Disconnected{})
	close(release)
	time.Sleep(50 * time.Millisecond)
	if b.Ready() {
		t.Fatal("an answer for a superseded lock lifted the later one")
	}

	b2, _ := newTestBridge(t)
	held := make(chan struct{})
	b2.probe = func(context.Context, *whatsmeow.Client) error { <-held; return nil }
	b2.handleEvent(&events.Connected{})
	old := b2.wa()
	b2.handleEvent(&events.Disconnected{})
	b2.setClient(b2.container.NewDevice())
	close(held)
	time.Sleep(50 * time.Millisecond)
	if b2.wa() != old && b2.Ready() {
		t.Fatal("an answer from a replaced client lifted the lock")
	}
}

// TestPairRefusedWhileALogoutFinishes: until the wipe and the client
// rebuild are done, a pairing would run on the logged-out client and be
// overwritten by them, so it is refused.
func TestPairRefusedWhileALogoutFinishes(t *testing.T) {
	b, _ := newTestBridge(t)
	release := make(chan struct{})
	b.OnLoggedOut(func(string) { <-release })
	b.remember("15551234567@s.whatsapp.net")
	b.handleEvent(&events.LoggedOut{})
	err := b.PairQR(context.Background(), func(string) {})
	close(release)
	b.waitLogouts()
	if !errors.Is(err, errLogoutFinishing) {
		t.Fatalf("PairQR during the wipe = %v, want errLogoutFinishing", err)
	}
}

// TestKeepAliveRestoredCannotUndoADisconnected: whatsmeow dispatches
// KeepAliveRestored and Disconnected concurrently. Whatever order they
// run in, a Disconnected that has been handled leaves reads locked (its
// confirmation is made to fail here).
func TestKeepAliveRestoredCannotUndoADisconnected(t *testing.T) {
	b, _ := newTestBridge(t)
	b.probe = func(context.Context, *whatsmeow.Client) error { return errors.New("no socket") }
	for i := 0; i < 10000; i++ {
		b.setState(stConnected)
		b.lockLink("keepalive_timeout", true)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); b.handleEvent(&events.KeepAliveRestored{}) }()
		go func() { defer wg.Done(); b.handleEvent(&events.Disconnected{}) }()
		wg.Wait()
		if b.Ready() {
			t.Fatalf("iteration %d: reads open after a Disconnected", i)
		}
	}
}
