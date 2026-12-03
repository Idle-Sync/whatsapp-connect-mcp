package bridge

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/idle-sync/whatsapp-connect-mcp/internal/store"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// TestDownloadMediaRejectsTraversalFilename proves the fix for a path
// traversal: MessageMediaRef's filename comes from the remote sender (the
// WhatsApp message's own file name), so DownloadMedia must reject one that
// tries to escape destDir instead of joining it in blindly. The message
// carries no downloadable attachment, so if DownloadMedia reached
// b.downloadMessage at all it would fail there instead (with a different,
// unrelated error) — asserting the specific "invalid media filename"
// category is what proves the filename check runs, and runs first, rather
// than merely that DownloadMedia failed for some reason. Sanitization
// happens before any network call, so this never touches whatsmeow (the
// client here is never connected, same as newTestBridge's other callers).
func TestDownloadMediaRejectsTraversalFilename(t *testing.T) {
	b, _ := newTestBridge(t)

	tmp := t.TempDir()
	destDir := filepath.Join(tmp, "media", "chat@s.whatsapp.net")

	ref, err := proto.Marshal(&waE2E.Message{})
	if err != nil {
		t.Fatalf("marshal empty message: %v", err)
	}

	_, err = b.DownloadMedia(context.Background(), b.LogoutCount(), ref, destDir, "../../../../evil.txt")
	if err == nil {
		t.Fatal("DownloadMedia() error = nil, want an error for a traversal filename")
	}
	if !strings.Contains(err.Error(), "invalid media filename") {
		t.Fatalf("DownloadMedia() error = %q, want it to identify an invalid filename (proves the check ran, not some other failure)", err.Error())
	}

	if _, statErr := os.Stat(filepath.Join(tmp, "evil.txt")); !os.IsNotExist(statErr) {
		t.Fatal("DownloadMedia() wrote a file outside destDir despite rejecting the traversal filename")
	}
	if _, statErr := os.Stat(destDir); !os.IsNotExist(statErr) {
		t.Fatal("DownloadMedia() created destDir despite rejecting the filename before any write")
	}
}

func TestSanitizeMediaFilenameRejectsTraversalAndAcceptsPlainNames(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		wantErr bool
		want    string
	}{
		{"plain", "photo.jpg", false, "photo.jpg"},
		{"traversal", "../../../../evil.txt", true, ""},
		{"bare dotdot", "..", true, ""},
		{"bare dot", ".", true, ""},
		{"empty", "", true, ""},
		{"embedded slash", "sub/dir/evil.txt", true, ""},
		{"embedded backslash", `sub\dir\evil.txt`, true, ""},
		{"leading slash", "/etc/passwd", true, ""},
		{"dots but no separator", "file..txt", false, "file..txt"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := sanitizeMediaFilename(c.in)
			if c.wantErr {
				if err == nil {
					t.Fatalf("sanitizeMediaFilename(%q) error = nil, want an error", c.in)
				}
				return
			}
			if err != nil {
				t.Fatalf("sanitizeMediaFilename(%q) error = %v, want nil", c.in, err)
			}
			if got != c.want {
				t.Fatalf("sanitizeMediaFilename(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

// TestDownloadAcrossALogoutWritesNothing: a download still in flight when
// the account is logged out must not write the logged-out account's media
// back after the wipe.
func TestDownloadAcrossALogoutWritesNothing(t *testing.T) {
	b, _ := newTestBridge(t)
	release := make(chan struct{})
	b.download = func(context.Context, *waE2E.Message) ([]byte, error) { <-release; return []byte("x"), nil }
	ref, err := proto.Marshal(&waE2E.Message{ImageMessage: &waE2E.ImageMessage{}})
	if err != nil {
		t.Fatal(err)
	}
	b.remember("15551234567@s.whatsapp.net")
	dest := filepath.Join(t.TempDir(), "media", "chat")

	got := make(chan error, 1)
	since := b.LogoutCount()
	go func() { _, err := b.DownloadMedia(context.Background(), since, ref, dest, "m1.jpg"); got <- err }()
	time.Sleep(20 * time.Millisecond) // the download is under way
	b.handleEvent(&events.LoggedOut{})
	b.waitLogouts()
	close(release)

	if err := <-got; !errors.Is(err, store.ErrLocked) {
		t.Fatalf("DownloadMedia across a logout = %v, want ErrLocked", err)
	}
	if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the media directory was written back: %v", err)
	}
}

// A logout between the caller's lock check (where it took the count) and
// the start of the download is caught too: nothing is written.
func TestDownloadAfterALogoutSinceTheCountWritesNothing(t *testing.T) {
	b, _ := newTestBridge(t)
	b.download = func(context.Context, *waE2E.Message) ([]byte, error) { return []byte("x"), nil }
	ref, err := proto.Marshal(&waE2E.Message{ImageMessage: &waE2E.ImageMessage{}})
	if err != nil {
		t.Fatal(err)
	}
	b.remember("15551234567@s.whatsapp.net")
	since := b.LogoutCount()
	b.handleEvent(&events.LoggedOut{})
	b.waitLogouts()

	dest := filepath.Join(t.TempDir(), "media", "chat")
	if _, err := b.DownloadMedia(context.Background(), since, ref, dest, "m1.jpg"); !errors.Is(err, store.ErrLocked) {
		t.Fatalf("DownloadMedia = %v, want ErrLocked", err)
	}
	if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the media directory was written: %v", err)
	}
}

// By the time a logout's count moves, reads are already locked, so a
// caller that takes the new count cannot also pass the lock check.
func TestLogoutLocksBeforeItCounts(t *testing.T) {
	b, _ := newTestBridge(t)
	b.remember("15551234567@s.whatsapp.net")
	b.handleEvent(&events.Connected{})
	before := b.LogoutCount()
	stop := make(chan struct{})
	bad := make(chan struct{}, 1)
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			if b.LogoutCount() != before && b.Ready() {
				bad <- struct{}{}
				return
			}
		}
	}()
	b.handleEvent(&events.LoggedOut{})
	b.waitLogouts()
	close(stop)
	select {
	case <-bad:
		t.Fatal("the logout count moved while reads were still open")
	default:
	}
}
