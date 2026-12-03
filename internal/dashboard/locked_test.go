package dashboard

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/idle-sync/whatsapp-connect-mcp/internal/bridge"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/gate"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/schedule"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/store"
)

// lockedStore is a fakeStore whose reads are refused the way a guarded
// *store.Store refuses them without a confirmed WhatsApp connection.
type lockedStore struct{ fakeStore }

func (l *lockedStore) Counts() (store.Counts, error) { return store.Counts{}, store.ErrLocked }
func (l *lockedStore) Readable() error               { return store.ErrLocked }
func (l *lockedStore) Chats(string, bool, int) ([]store.ChatRow, error) {
	return nil, store.ErrLocked
}
func (l *lockedStore) SearchMessages(string, string, int) ([]store.MessageRow, error) {
	return nil, store.ErrLocked
}
func (l *lockedStore) BackupTo(string) error { return store.ErrLocked }
func (l *lockedStore) Chat(string) (store.ChatRow, bool, error) {
	return store.ChatRow{}, false, store.ErrLocked
}

func lockedHandler(t *testing.T) (*Handler, *http.Cookie) {
	t.Helper()
	return newTestHandler(t, nil, &fakeBridge{status: bridge.Status{State: "offline"}})
}

func lockedGet(t *testing.T, path string, h *Handler, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.AddCookie(cookie)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// A locked store is the status, not a failure of the status page: the
// endpoint still answers 200, flags the lock, and reports no counts.
func TestStatusReportsLockedStore(t *testing.T) {
	h, cookie := newTestHandlerWith(t, func(d *Deps) {
		d.Store = &lockedStore{}
		d.Bridge = &fakeBridge{status: bridge.Status{State: "offline"}}
	})
	w := lockedGet(t, "/api/status", h, cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("/api/status with a locked store = %d, want 200; body %s", w.Code, w.Body.String())
	}
	var got struct {
		Locked   bool   `json:"locked"`
		Messages int    `json:"messages"`
		State    string `json:"state"`
	}
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !got.Locked || got.Messages != 0 || got.State != "offline" {
		t.Fatalf("status payload = %+v, want locked with no counts", got)
	}
}

// Content reads answer 503 with the store's own explanation and a locked
// flag, so the page can show why rather than a generic failure — and never
// an empty list that reads as "no messages".
func TestContentReadsSayLockedNotEmpty(t *testing.T) {
	h, cookie := newTestHandlerWith(t, func(d *Deps) {
		d.Store = &lockedStore{}
		d.Bridge = &fakeBridge{status: bridge.Status{State: "offline"}}
	})
	for _, path := range []string{"/api/chats?limit=5", "/api/search?q=hello", "/api/avatar?jid=x@s.whatsapp.net"} {
		w := lockedGet(t, path, h, cookie)
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s with a locked store = %d, want 503; body %s", path, w.Code, w.Body.String())
			continue
		}
		var got struct {
			Error  string `json:"error"`
			Locked bool   `json:"locked"`
		}
		if err := json.NewDecoder(w.Body).Decode(&got); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		if !got.Locked || got.Error != store.ErrLocked.Error() {
			t.Errorf("%s payload = %+v, want the locked flag and ErrLocked's text", path, got)
		}
	}
}

// A backup is a read of everything at once; locked, it is refused the
// same way and writes nothing.
func TestBackupRefusedWhileLocked(t *testing.T) {
	h, cookie := newTestHandlerWith(t, func(d *Deps) {
		d.Store = &lockedStore{}
		d.Bridge = &fakeBridge{status: bridge.Status{State: "offline"}}
	})
	r := httptest.NewRequest(http.MethodPost, "/api/backup", nil)
	r.AddCookie(cookie)
	r.Header.Set("X-Requested-With", "dashboard")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("/api/backup with a locked store = %d, want 503; body %s", w.Code, w.Body.String())
	}
	// Nothing is created on the way to the refusal.
	if _, err := os.Stat(filepath.Join(h.accountFiles(), "backups")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused backup created the backups folder: %v", err)
	}
}

// The unlocked fake still answers as before — the lock is the store's
// doing, not the handler's.
func TestUnlockedStoreStillAnswers(t *testing.T) {
	h, cookie := lockedHandler(t)
	if w := lockedGet(t, "/api/chats?limit=5", h, cookie); w.Code != http.StatusOK {
		t.Fatalf("/api/chats with an ordinary store = %d, want 200", w.Code)
	}
}

// The readable-chats tab must not render every allowed chat as unknown
// while the store is locked — that invites pruning entries that are fine.
// It answers the lock instead, like every other content read.
func TestScopeListSaysLockedNotUnknown(t *testing.T) {
	ls := &lockedStore{}
	h, cookie := newTestHandlerWith(t, func(d *Deps) {
		d.Store = ls
		d.Bridge = &fakeBridge{status: bridge.Status{State: "offline"}}
	})
	// Adding is refused too: while locked the account may be the pending
	// one, and the entry would be lost at the next pairing.
	if w := mutate(t, h, cookie, http.MethodPost, "/api/scope", `{"jid":"a@s.whatsapp.net"}`); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("add while locked = %d (%s), want 503", w.Code, w.Body.String())
	}
	w := lockedGet(t, "/api/scope", h, cookie)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /api/scope with a locked store = %d, want 503; body %s", w.Code, w.Body.String())
	}
}

// Draft and schedule previews name contacts and quote text; while locked
// they are refused like every other content read.
func TestSchedulesAndDraftsLockedWithTheStore(t *testing.T) {
	sched, _, err := schedule.Load(t.TempDir(), time.Now())
	if err != nil {
		t.Fatalf("schedule.Load: %v", err)
	}
	h, cookie := newTestHandlerWith(t, func(d *Deps) {
		d.Store = &lockedStore{}
		d.Bridge = &fakeBridge{status: bridge.Status{State: "offline"}}
		d.Sched = sched
		d.Gate = gate.New(&nullDeliverer{}, func(string) bool { return false }, 3, 5, time.Now)
	})
	for _, path := range []string{"/api/schedules", "/api/drafts"} {
		if w := lockedGet(t, path, h, cookie); w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s with a locked store = %d, want 503; body %s", path, w.Code, w.Body.String())
		}
	}
}

// A pairing this run could not take up is reported in /api/status, so the
// page can say why reads are locked instead of blaming the link.
func TestStatusReportsPairError(t *testing.T) {
	h, cookie := newTestHandlerWith(t, func(d *Deps) {
		d.Store = &lockedStore{}
		d.Bridge = &fakeBridge{status: bridge.Status{State: "connected", PairError: "disk full"}}
	})
	w := lockedGet(t, "/api/status", h, cookie)
	if !strings.Contains(w.Body.String(), `"pair_error":"disk full"`) {
		t.Fatalf("/api/status = %s, want the pair error", w.Body.String())
	}
}
