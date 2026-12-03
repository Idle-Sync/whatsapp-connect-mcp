package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/idle-sync/whatsapp-connect-mcp/internal/accounts"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/sessiontrust"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/store"
)

// TestWipeAccountReleasesStoreThenDeletes: the logout wipe has to let go
// of the account's messages.db before deleting it (Windows refuses
// otherwise, and elsewhere the open handle would keep serving a deleted
// file), leave the store attached somewhere valid, and take the media and
// backups with it.
func TestWipeAccountReleasesStoreThenDeletes(t *testing.T) {
	dataDir := t.TempDir()
	const own = "918100466743@s.whatsapp.net"
	acct, err := accounts.For(dataDir, own)
	if err != nil {
		t.Fatalf("For: %v", err)
	}
	st, err := store.Open(acct.Messages())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.UpsertChat("1@s.whatsapp.net", "Alice", false, 1); err != nil {
		t.Fatalf("UpsertChat: %v", err)
	}
	for _, dir := range []string{acct.Media(), acct.Backups()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o600); err != nil {
			t.Fatalf("seed %s: %v", dir, err)
		}
	}

	var out bytes.Buffer
	if err := wipeAccount(dataDir, own, st, &out); err != nil {
		t.Fatalf("wipeAccount: %v", err)
	}

	for _, gone := range []string{acct.Messages(), acct.Media(), acct.Backups()} {
		if _, err := os.Lstat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s survives the wipe (stat err = %v)", filepath.Base(gone), err)
		}
	}
	if !strings.Contains(out.String(), "deleted this account's stored messages.db") {
		t.Errorf("output %q does not say what was deleted", out.String())
	}

	// The store now points at the pending directory: empty, and usable.
	counts, err := st.Counts()
	if err != nil {
		t.Fatalf("Counts after the wipe: %v", err)
	}
	if counts.Chats != 0 {
		t.Fatalf("store still shows %d chats after the wipe — it was not released from the deleted file", counts.Chats)
	}
	pending, err := accounts.For(dataDir, "")
	if err != nil {
		t.Fatalf("For pending: %v", err)
	}
	if _, err := os.Stat(pending.Messages()); err != nil {
		t.Fatalf("store not attached to the pending directory after the wipe: %v", err)
	}
}

// A logout signal that names no account (never paired) is a no-op, not an
// error, and must not touch the pending directory.
func TestWipeAccountWithoutAccountIsNoop(t *testing.T) {
	var out bytes.Buffer
	if err := wipeAccount(t.TempDir(), "", nil, &out); err != nil {
		t.Fatalf("wipeAccount(\"\"): %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("output %q for a no-op wipe", out.String())
	}
}

// failingAttach is a store that cannot be re-pointed.
type failingAttach struct{}

func (failingAttach) Attach(string) error { return errors.New("disk full") }
func (failingAttach) Detach()             {}

// A store that cannot be released must not stop the wipe: the media and
// the backups (full copies of the database) still go, and the attach
// failure is reported alongside whatever else could not be deleted.
func TestWipeAccountWipesEvenWhenTheStoreCannotBeReleased(t *testing.T) {
	dataDir := t.TempDir()
	const own = "918100466743@s.whatsapp.net"
	acct, err := accounts.For(dataDir, own)
	if err != nil {
		t.Fatalf("For: %v", err)
	}
	for _, dir := range []string{acct.Media(), acct.Backups()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o600); err != nil {
			t.Fatalf("seed %s: %v", dir, err)
		}
	}

	var out bytes.Buffer
	err = wipeAccount(dataDir, own, failingAttach{}, &out)
	if err == nil || !strings.Contains(err.Error(), "release the account's message store") {
		t.Fatalf("wipeAccount error = %v, want the attach failure named", err)
	}
	for _, gone := range []string{acct.Media(), acct.Backups()} {
		if _, err := os.Lstat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s survives a wipe whose store release failed (stat err = %v)", filepath.Base(gone), err)
		}
	}
}

// TestAdoptAccountClearsLeftoverSessionGrants: a grant a killed earlier
// process left in an account's directory must not go live when this run
// pairs into that account.
func TestAdoptAccountClearsLeftoverSessionGrants(t *testing.T) {
	dataDir := t.TempDir()
	const own = "15550001111@s.whatsapp.net"
	acct, err := accounts.For(dataDir, own)
	if err != nil {
		t.Fatalf("For: %v", err)
	}
	if err := os.MkdirAll(acct.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := sessiontrust.Add(acct.Dir, "2@s.whatsapp.net"); err != nil {
		t.Fatalf("Add: %v", err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "start.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	p, err := adoptAccount(dataDir, own, st, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("adoptAccount: %v", err)
	}
	if sessiontrust.Open(p.Dir).Trusted("2@s.whatsapp.net") {
		t.Fatal("a leftover session grant went live with the pairing")
	}
}

// recordingAttach records what the wipe did with the store.
type recordingAttach struct {
	attached []string
	detached int
}

func (r *recordingAttach) Attach(p string) error { r.attached = append(r.attached, p); return nil }
func (r *recordingAttach) Detach()               { r.detached++ }

// Wiping an account that resolves to the pending one (a JID with no
// account id) detaches the store instead of re-attaching the very file
// about to be deleted.
func TestWipeAccountDetachesWhenTheAccountIsPending(t *testing.T) {
	st := &recordingAttach{}
	if err := wipeAccount(t.TempDir(), "not-a-number@lid", st, &bytes.Buffer{}); err != nil {
		t.Fatalf("wipeAccount: %v", err)
	}
	if st.detached != 1 || len(st.attached) != 0 {
		t.Fatalf("detached %d, attached %v; want a detach and no attach", st.detached, st.attached)
	}
}
