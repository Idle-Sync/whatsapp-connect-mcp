package store

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// guardedStore opens a store with one chat and one message in it and a
// guard wired to the returned flag, so a test can flip readiness and watch
// what each read does.
func guardedStore(t *testing.T) (*Store, *bool) {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.UpsertChat("1@s.whatsapp.net", "Alice", false, 100); err != nil {
		t.Fatalf("UpsertChat: %v", err)
	}
	// Carries a media ref so MessageMediaRef has something to answer with.
	if err := s.UpsertMessage(Message{ChatJID: "1@s.whatsapp.net", ID: "m1", SenderJID: "1@s.whatsapp.net", TS: 100, Kind: "image", Text: "hello", MediaRef: []byte{1}, MediaFilename: "a.jpg"}); err != nil {
		t.Fatalf("UpsertMessage: %v", err)
	}
	ready := false
	s.Guard(func() bool { return ready })
	return s, &ready
}

// Every read that returns content must refuse with ErrLocked while the
// guard's condition is false, and answer once it is true. The table names
// each read so a method added later without the check shows up here as a
// missing row rather than as a silent hole.
func TestGuardLocksEveryContentRead(t *testing.T) {
	s, ready := guardedStore(t)
	const chat = "1@s.whatsapp.net"

	reads := map[string]func() error{
		"Chats":                  func() error { _, err := s.Chats("", true, 10); return err },
		"Chat":                   func() error { _, _, err := s.Chat(chat); return err },
		"Messages":               func() error { _, err := s.Messages(chat, 0, 0, 10); return err },
		"RecentMessages":         func() error { _, err := s.RecentMessages(chat, 10); return err },
		"MessagesSince":          func() error { _, err := s.MessagesSince(chat, 0, "", 10); return err },
		"MessagesBefore":         func() error { _, err := s.MessagesBefore(chat, 200, "", 10); return err },
		"SearchMessages":         func() error { _, err := s.SearchMessages("hello", "", 10); return err },
		"MessageContext":         func() error { _, err := s.MessageContext(chat, "m1", 1, 1); return err },
		"SearchContacts":         func() error { _, err := s.SearchContacts("", 10); return err },
		"LastInteraction":        func() error { _, _, err := s.LastInteraction(chat); return err },
		"OldestMessage":          func() error { _, _, err := s.OldestMessage(chat); return err },
		"TailRowID":              func() error { _, err := s.TailRowID(chat, true, 1); return err },
		"CountMessagesOlderThan": func() error { _, err := s.CountMessagesOlderThan(chat, 200); return err },
		"Calls":                  func() error { _, err := s.Calls("", 0, 0, 10); return err },
		"LatestRowID":            func() error { _, err := s.LatestRowID(); return err },
		"MessagesAfterRowID":     func() error { _, _, err := s.MessagesAfterRowID("", 0, true, 10); return err },
		"MediaMessageIDs":        func() error { _, err := s.MediaMessageIDs(chat, 0, 0, "", 10); return err },
		"Counts":                 func() error { _, err := s.Counts(); return err },
		"MessageMediaRef":        func() error { _, _, _, err := s.MessageMediaRef(chat, "m1"); return err },
		"BackupTo":               func() error { return s.BackupTo(filepath.Join(t.TempDir(), "b.db")) },
		"KnownNames":             func() error { _, err := s.KnownNames(); return err },
	}
	checkEveryMethodClassified(t, reads)

	*ready = false
	for name, read := range reads {
		if err := read(); !errors.Is(err, ErrLocked) {
			t.Errorf("locked %s: err = %v, want ErrLocked", name, err)
		}
	}

	*ready = true
	for name, read := range reads {
		if err := read(); err != nil {
			t.Errorf("unlocked %s: err = %v, want nil", name, err)
		}
	}
}

// The lock must not hide a backup file that never got written: a locked
// BackupTo leaves nothing behind at the destination.
func TestGuardedBackupWritesNothingWhileLocked(t *testing.T) {
	s, _ := guardedStore(t)
	dest := filepath.Join(t.TempDir(), "b.db")
	if err := s.BackupTo(dest); !errors.Is(err, ErrLocked) {
		t.Fatalf("BackupTo while locked: %v, want ErrLocked", err)
	}
	if _, err := s.Chats("", true, 1); !errors.Is(err, ErrLocked) {
		t.Fatalf("still locked afterwards? err = %v", err)
	}
	if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("backup destination after a locked BackupTo: stat err = %v, want not-exist", err)
	}
}

// Writes are not gated: the events that produce them only arrive over a
// confirmed connection, and refusing them would lose messages during the
// instant between WhatsApp confirming the link and the flag flipping.
func TestGuardLeavesWritesAndIntegrityCheckAlone(t *testing.T) {
	s, ready := guardedStore(t)
	*ready = false

	if err := s.UpsertChat("2@s.whatsapp.net", "Bob", false, 200); err != nil {
		t.Fatalf("UpsertChat while locked: %v", err)
	}
	if err := s.UpsertMessage(Message{ChatJID: "2@s.whatsapp.net", ID: "m2", SenderJID: "2@s.whatsapp.net", TS: 200, Kind: "text", Text: "hi"}); err != nil {
		t.Fatalf("UpsertMessage while locked: %v", err)
	}
	if err := s.QuickCheck(); err != nil {
		t.Fatalf("QuickCheck while locked: %v", err)
	}

	*ready = true
	chats, err := s.Chats("", true, 10)
	if err != nil {
		t.Fatalf("Chats: %v", err)
	}
	if len(chats) != 2 {
		t.Fatalf("got %d chats after unlocking, want 2 (the write while locked must have landed)", len(chats))
	}
}

// The condition is asked on every read, so a connection that dropped
// between two reads locks the second one — no cached answer.
func TestGuardAnswersLivePerRead(t *testing.T) {
	s, ready := guardedStore(t)
	*ready = true
	if _, err := s.Counts(); err != nil {
		t.Fatalf("Counts while ready: %v", err)
	}
	*ready = false
	if _, err := s.Counts(); !errors.Is(err, ErrLocked) {
		t.Fatalf("Counts after readiness dropped: %v, want ErrLocked", err)
	}
}

// An unguarded store (the short-lived CLI commands, and every existing
// test) reads exactly as before.
func TestUnguardedStoreReads(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.Counts(); err != nil {
		t.Fatalf("Counts on an unguarded store: %v", err)
	}
}

// notReads are the exported methods of *Store that return no stored
// content, so the guard leaves them alone: writes, lifecycle, the
// integrity check, and the generation (see Generation).
var notReads = map[string]bool{
	"UpsertChat": true, "UpsertMessage": true, "UpsertContact": true, "UpsertLIDMapping": true,
	"MarkRead": true, "InsertCall": true, "FoldLIDs": true, "PruneStubMessages": true,
	"Guard": true, "Readable": true, "Attach": true, "Detach": true, "Close": true,
	"QuickCheck": true, "Generation": true,
}

// checkEveryMethodClassified fails for an exported method of *Store that is
// neither in reads nor in notReads: a new method must be put on one side,
// and a read put in reads is then checked against the lock.
func checkEveryMethodClassified(t *testing.T, reads map[string]func() error) {
	t.Helper()
	typ := reflect.TypeOf(&Store{})
	for i := 0; i < typ.NumMethod(); i++ {
		name := typ.Method(i).Name
		if _, ok := reads[name]; !ok && !notReads[name] {
			t.Errorf("*Store.%s is neither a guarded read nor listed in notReads", name)
		}
	}
}

// Detached (between a wipe and the next pairing), reads answer ErrLocked
// and so does Generation, rather than a raw "database is closed".
func TestDetachedStoreAnswersLocked(t *testing.T) {
	s, ready := guardedStore(t)
	*ready = true
	s.Detach()
	if _, err := s.Chats("", true, 10); !errors.Is(err, ErrLocked) {
		t.Errorf("Chats after Detach: %v, want ErrLocked", err)
	}
	if _, err := s.Generation(); !errors.Is(err, ErrLocked) {
		t.Errorf("Generation after Detach: %v, want ErrLocked", err)
	}
}

// A backup whose store locks while it is being written (a logout landing
// mid-copy) leaves no copy behind, finished or partial.
func TestBackupLockedMidCopyLeavesNothing(t *testing.T) {
	s, _ := guardedStore(t)
	calls := 0
	s.Guard(func() bool { calls++; return calls == 1 }) // readable at the start only
	dest := filepath.Join(t.TempDir(), "b.db")
	if err := s.BackupTo(dest); !errors.Is(err, ErrLocked) {
		t.Fatalf("BackupTo = %v, want ErrLocked", err)
	}
	for _, p := range []string{dest, dest + ".partial"} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s left behind: %v", filepath.Base(p), err)
		}
	}
}
