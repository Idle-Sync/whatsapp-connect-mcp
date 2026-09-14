package bridge

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types/events"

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
		"Disconnected":     &events.Disconnected{},
		"KeepAliveTimeout": &events.KeepAliveTimeout{},
		"StreamReplaced":   &events.StreamReplaced{},
		"ConnectFailure":   &events.ConnectFailure{},
		"TemporaryBan":     &events.TemporaryBan{},
		"ClientOutdated":   &events.ClientOutdated{},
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
