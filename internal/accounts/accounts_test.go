package accounts

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The directory name is the number, so re-pairing the same number lands
// back on the same history — the device suffix must not leak into it.
func TestIDIsTheNumberWithoutTheDevice(t *testing.T) {
	for in, want := range map[string]string{
		"918100466743@s.whatsapp.net":    "918100466743",
		"918100466743:12@s.whatsapp.net": "918100466743",
		"918100466743":                   "918100466743",
		"":                               "",
		"../../etc/passwd":               "",
		"nonsense@lid":                   "",
		"91810046674a@s.whatsapp.net":    "",
	} {
		if got := ID(in); got != want {
			t.Errorf("ID(%q) = %q, want %q", in, got, want)
		}
	}
}

// A path can never be built out of something that did not come from a
// phone JID, however the caller got hold of it.
func TestForRefusesToBuildPathsFromJunk(t *testing.T) {
	dir := t.TempDir()
	p, err := For(dir, "../../escape")
	if err != nil {
		t.Fatalf("For: %v", err)
	}
	if !strings.HasPrefix(filepath.Clean(p.Dir), filepath.Clean(dir)) {
		t.Fatalf("escaped the data directory: %s", p.Dir)
	}
	if filepath.Base(p.Dir) != pendingID {
		t.Errorf("junk did not fall back to the pending directory: %s", p.Dir)
	}
}

// Two accounts get two directories, which is the whole mechanism: one
// account's queries cannot reach another's rows because they are not in
// the same file.
func TestSeparateAccountsSeparateFiles(t *testing.T) {
	dir := t.TempDir()
	a, err := For(dir, "111@s.whatsapp.net")
	if err != nil {
		t.Fatalf("For: %v", err)
	}
	b, err := For(dir, "222@s.whatsapp.net")
	if err != nil {
		t.Fatalf("For: %v", err)
	}
	if a.Messages() == b.Messages() {
		t.Fatal("two accounts share one message database")
	}
	for _, pair := range [][2]string{
		{a.Config(), b.Config()},
		{a.Schedules(), b.Schedules()},
		{a.SessionTrust(), b.SessionTrust()},
		{a.Media(), b.Media()},
		{a.Backups(), b.Backups()},
	} {
		if pair[0] == pair[1] {
			t.Errorf("shared path between accounts: %s", pair[0])
		}
	}
	// Re-pairing the same number must return to the same directory.
	again, err := For(dir, "111:9@s.whatsapp.net")
	if err != nil {
		t.Fatalf("For: %v", err)
	}
	if again.Dir != a.Dir {
		t.Errorf("re-pair landed elsewhere: %s vs %s", again.Dir, a.Dir)
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Adoption moves the old flat layout in, without rewriting anything.
func TestAdoptLegacyMovesEverythingOnce(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "messages.db"), "db")
	writeFile(t, filepath.Join(dir, "messages.db-wal"), "wal")
	writeFile(t, filepath.Join(dir, "schedules.json"), "[]")
	writeFile(t, filepath.Join(dir, "session-trust"), "x@s.whatsapp.net\n")
	writeFile(t, filepath.Join(dir, "media", "chat", "a.jpg"), "img")

	p, err := For(dir, "111@s.whatsapp.net")
	if err != nil {
		t.Fatalf("For: %v", err)
	}
	moved, err := AdoptLegacy(dir, p)
	if err != nil {
		t.Fatalf("AdoptLegacy: %v", err)
	}
	if len(moved) != 5 {
		t.Fatalf("moved %v, want 5 entries", moved)
	}

	// The bytes are the same bytes: this is a rename, not a rewrite.
	got, err := os.ReadFile(p.Messages())
	if err != nil || string(got) != "db" {
		t.Fatalf("messages.db = %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(p.Media(), "chat", "a.jpg")); err != nil {
		t.Errorf("media did not come across: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "messages.db")); !os.IsNotExist(err) {
		t.Error("legacy messages.db still in place")
	}

	// Running again finds nothing left to do, so start-up can call it
	// unconditionally.
	moved, err = AdoptLegacy(dir, p)
	if err != nil || len(moved) != 0 {
		t.Fatalf("second adopt = %v, %v; want nothing", moved, err)
	}
}

// Never overwrite: a populated account directory beside a legacy file is
// not a situation to resolve by guessing which copy is wanted.
func TestAdoptLegacyRefusesToOverwrite(t *testing.T) {
	dir := t.TempDir()
	p, err := For(dir, "111@s.whatsapp.net")
	if err != nil {
		t.Fatalf("For: %v", err)
	}
	writeFile(t, filepath.Join(dir, "messages.db"), "legacy")
	writeFile(t, p.Messages(), "already here")

	if _, err := AdoptLegacy(dir, p); !errors.Is(err, ErrLegacyOccupied) {
		t.Fatalf("AdoptLegacy err = %v, want ErrLegacyOccupied", err)
	}
	got, _ := os.ReadFile(p.Messages())
	if string(got) != "already here" {
		t.Error("the existing account file was overwritten")
	}
}

// An install with no session.db has simply never paired — that is not an
// error, it is every install before its first QR scan.
func TestCurrentUnpaired(t *testing.T) {
	got, err := Current(t.TempDir())
	if err != nil || got != "" {
		t.Fatalf("Current = %q, %v; want empty and no error", got, err)
	}
}

// A session.db that is not whatsmeow's (or not initialised yet) reads as
// unpaired rather than failing start-up.
func TestCurrentIgnoresAnUninitialisedSession(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "session.db"), "")
	got, err := Current(dir)
	if err != nil || got != "" {
		t.Fatalf("Current = %q, %v; want empty and no error", got, err)
	}
}

// A logout wipes what the account received — messages, media, snapshots —
// and what would act for it later — scheduled sends, session trust grants
// — and keeps the human's settings. Anything absent is skipped rather than
// failed.
func TestWipeDeletesReceivedDataAndKeepsSettings(t *testing.T) {
	dir := t.TempDir()
	p, err := For(dir, "918100466743@s.whatsapp.net")
	if err != nil {
		t.Fatalf("For: %v", err)
	}
	for _, name := range []string{"messages.db", "messages.db-wal", "messages.db-shm", "account.json", "schedules.json", "session-trust"} {
		if err := os.WriteFile(filepath.Join(p.Dir, name), []byte("x"), 0o600); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}
	for _, sub := range []string{filepath.Join("media", "1@s.whatsapp.net"), "backups"} {
		if err := os.MkdirAll(filepath.Join(p.Dir, sub), 0o700); err != nil {
			t.Fatalf("seed %s: %v", sub, err)
		}
		if err := os.WriteFile(filepath.Join(p.Dir, sub, "f"), []byte("x"), 0o600); err != nil {
			t.Fatalf("seed %s/f: %v", sub, err)
		}
	}

	removed, err := Wipe(p)
	if err != nil {
		t.Fatalf("Wipe: %v", err)
	}
	want := []string{"messages.db", "messages.db-wal", "messages.db-shm", "media", "backups", "schedules.json", "session-trust"}
	if strings.Join(removed, ",") != strings.Join(want, ",") {
		t.Fatalf("removed = %v, want %v", removed, want)
	}
	for _, gone := range want {
		if _, err := os.Lstat(filepath.Join(p.Dir, gone)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s survives the wipe (stat err = %v)", gone, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(p.Dir, "account.json")); err != nil {
		t.Errorf("account.json did not survive the wipe: %v", err)
	}

	// Nothing left to wipe is not an error.
	if removed, err := Wipe(p); err != nil || len(removed) != 0 {
		t.Fatalf("second Wipe = %v, %v; want nothing removed and no error", removed, err)
	}
}

// A path the wipe cannot delete must not stop it: the media and the
// backup snapshots (full copies of the message database) are removed even
// when messages.db is stuck, and the error names what was not.
func TestWipeKeepsGoingPastAFailure(t *testing.T) {
	prevWait, prevEvery, prevFile := removeWait, removeRetryEvery, removeFile
	removeWait, removeRetryEvery = 100*time.Millisecond, 10*time.Millisecond
	stuck := errors.New("sharing violation")
	removeFile = func(path string) error {
		if filepath.Base(path) == "messages.db" {
			return stuck // held open by a read still in flight
		}
		return os.Remove(path)
	}
	t.Cleanup(func() { removeWait, removeRetryEvery, removeFile = prevWait, prevEvery, prevFile })

	dir := t.TempDir()
	p, err := For(dir, "918100466743@s.whatsapp.net")
	if err != nil {
		t.Fatalf("For: %v", err)
	}
	if err := os.WriteFile(p.Messages(), []byte("x"), 0o600); err != nil {
		t.Fatalf("seed messages.db: %v", err)
	}
	for _, sub := range []string{"media", "backups"} {
		if err := os.MkdirAll(filepath.Join(p.Dir, sub), 0o700); err != nil {
			t.Fatalf("seed %s: %v", sub, err)
		}
		if err := os.WriteFile(filepath.Join(p.Dir, sub, "f"), []byte("x"), 0o600); err != nil {
			t.Fatalf("seed %s/f: %v", sub, err)
		}
	}

	removed, err := Wipe(p)
	if !errors.Is(err, stuck) || !strings.Contains(err.Error(), "wipe messages.db") {
		t.Fatalf("Wipe error = %v, want one naming messages.db", err)
	}
	if strings.Join(removed, ",") != "media,backups" {
		t.Fatalf("removed = %v, want media and backups despite the stuck database", removed)
	}
	for _, gone := range []string{p.Media(), p.Backups()} {
		if _, err := os.Lstat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s survives a wipe that hit a stuck messages.db (stat err = %v)", filepath.Base(gone), err)
		}
	}
}

// One deadline covers the whole wipe, and a path reached after it has
// passed still gets one attempt rather than being skipped.
func TestRemoveRetryingTriesOnceAfterTheDeadline(t *testing.T) {
	calls := 0
	err := removeRetrying(func(string) error { calls++; return nil }, "p", time.Now().Add(-time.Second))
	if err != nil || calls != 1 {
		t.Fatalf("err %v, calls %d; want one successful attempt", err, calls)
	}
	stuck := errors.New("busy")
	calls = 0
	start := time.Now()
	err = removeRetrying(func(string) error { calls++; return stuck }, "p", time.Now().Add(50*time.Millisecond))
	if !errors.Is(err, stuck) || calls < 2 || time.Since(start) > time.Second {
		t.Fatalf("err %v, calls %d after %v; want retries until the deadline, then the last error", err, calls, time.Since(start))
	}
}

// A zero or relative Paths is refused rather than resolved against the
// working directory.
func TestWipeRefusesAnEmptyOrRelativeDir(t *testing.T) {
	for _, dir := range []string{"", "accounts/1"} {
		if removed, err := Wipe(Paths{Dir: dir}); err == nil || len(removed) != 0 {
			t.Errorf("Wipe(%q) = %v, %v; want a refusal", dir, removed, err)
		}
	}
}
