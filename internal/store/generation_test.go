package store

import (
	"path/filepath"
	"sync"
	"testing"
)

// Every database file gets its own generation, fixed for its lifetime: two
// opens of the same file agree, two different files do not, and a file
// created by an older schema gets one on upgrade.
func TestGenerationIdentifiesTheDatabaseFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	s1, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	g1, err := s1.Generation()
	if err != nil {
		t.Fatalf("Generation: %v", err)
	}
	if len(g1) != 16 {
		t.Fatalf("generation %q, want 16 hex characters", g1)
	}
	_ = s1.Close()

	s2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = s2.Close() }()
	if g2, _ := s2.Generation(); g2 != g1 {
		t.Fatalf("generation changed across reopen: %q then %q", g1, g2)
	}

	other, err := Open(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("Open other: %v", err)
	}
	defer func() { _ = other.Close() }()
	if g3, _ := other.Generation(); g3 == g1 {
		t.Fatalf("two databases share generation %q", g1)
	}

	// Not a content read: answers while locked.
	s2.Guard(func() bool { return false })
	if _, err := s2.Generation(); err != nil {
		t.Fatalf("Generation while locked: %v", err)
	}
}

// Two callers can learn of the same pairing at once; both attaching the
// same fresh file must not race each other's migration.
func TestAttachIsSafeFromConcurrentCallers(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "pending.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	target := filepath.Join(t.TempDir(), "messages.db")

	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = s.Attach(target)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent Attach #%d: %v", i, err)
		}
	}
	if _, err := s.Counts(); err != nil {
		t.Fatalf("store unusable after concurrent attaches: %v", err)
	}
}
