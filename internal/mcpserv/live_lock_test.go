package mcpserv

import (
	"context"
	"errors"
	"testing"

	"github.com/idle-sync/whatsapp-connect-mcp/internal/store"
)

// lockedStore is a fakeStore whose reads are locked.
type lockedStore struct{ fakeStore }

func (lockedStore) Readable() error { return store.ErrLocked }

// The live calls that return account data refuse while the store is
// locked, the same as every stored read.
func TestLockedLiveRefusesAccountData(t *testing.T) {
	l := lockedLive{Live: &fakeLive{}, st: &lockedStore{}}
	ctx := context.Background()
	if _, err := l.GroupParticipants(ctx, "1@g.us"); !errors.Is(err, store.ErrLocked) {
		t.Errorf("GroupParticipants: %v", err)
	}
	if _, _, _, _, err := l.GroupInfo(ctx, "1@g.us"); !errors.Is(err, store.ErrLocked) {
		t.Errorf("GroupInfo: %v", err)
	}
	if _, err := l.Blocklist(ctx); !errors.Is(err, store.ErrLocked) {
		t.Errorf("Blocklist: %v", err)
	}

	open := lockedLive{Live: &fakeLive{}, st: &fakeStore{}}
	if _, err := open.Blocklist(ctx); err != nil {
		t.Errorf("unlocked Blocklist: %v", err)
	}
}
