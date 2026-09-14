package accounts

import "testing"

// A binding hands out whatever was set last, and hands it out live: a
// reader that captured the Dir func sees the swap.
func TestBindingSwapsLive(t *testing.T) {
	dir := t.TempDir()
	pending, _ := For(dir, "")
	acct, _ := For(dir, "918100466743@s.whatsapp.net")
	b := NewBinding(pending)
	read := b.Dir
	if got := read(); got != pending.Dir {
		t.Fatalf("Dir = %q, want the pending directory %q", got, pending.Dir)
	}
	b.Set(acct)
	if got := read(); got != acct.Dir {
		t.Fatalf("Dir after Set = %q, want %q", got, acct.Dir)
	}
	if got := b.Paths().Messages(); got != acct.Messages() {
		t.Fatalf("Paths().Messages() = %q, want %q", got, acct.Messages())
	}
}
