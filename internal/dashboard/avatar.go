package dashboard

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/idle-sync/whatsapp-connect-mcp/internal/bridge"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/store"
)

// Avatar cache TTLs. Definitive results — a picture, or the confirmed
// absence of one — hold for a day: profile pictures change rarely and
// every refetch is live WhatsApp traffic. Transient failures hold for one
// minute so a flaky moment does not blank avatars for a day.
const (
	avatarTTL     = 24 * time.Hour
	avatarFailTTL = time.Minute
)

// avatarEntry is one cached lookup outcome: picture bytes, a definitive
// no-picture, or a transient failure.
type avatarEntry struct {
	data []byte
	none bool
	fail bool
	at   time.Time
}

// avatarCache remembers profile-picture lookups per JID and rate-caps the
// live ones — the dashboard's chat list would otherwise turn every page
// load into a burst of WhatsApp queries, which the ban-risk posture rules
// out. All state hangs off the Handler; nothing package-level.
type avatarCache struct {
	mu      sync.Mutex
	entries map[string]avatarEntry
	limiter *rate.Limiter
	now     func() time.Time
	// gen counts clears, so a lookup that was in flight across one (a
	// logout) cannot put the logged-out account's photo back.
	gen uint64
}

func newAvatarCache() *avatarCache {
	return &avatarCache{
		entries: make(map[string]avatarEntry),
		// Burst 10 covers a fresh chat list's first render; after that,
		// one live lookup per second.
		limiter: rate.NewLimiter(rate.Limit(1), 10),
		now:     time.Now,
	}
}

// clear forgets every cached avatar. Run at a logout: the photos are the
// logged-out account's contacts', fetched on its authority.
func (c *avatarCache) clear() {
	c.mu.Lock()
	c.entries = make(map[string]avatarEntry)
	c.gen++
	c.mu.Unlock()
}

// generation is the current clear count, for putIf.
func (c *avatarCache) generation() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gen
}

// get returns the cached entry for jid if it is still fresh.
func (c *avatarCache) get(jid string) (avatarEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[jid]
	if !ok {
		return avatarEntry{}, false
	}
	ttl := avatarTTL
	if e.fail {
		ttl = avatarFailTTL
	}
	if c.now().Sub(e.at) > ttl {
		delete(c.entries, jid)
		return avatarEntry{}, false
	}
	return e, true
}

// putIf caches e for jid unless the cache has been cleared since gen,
// reporting whether it did.
func (c *avatarCache) putIf(gen uint64, jid string, e avatarEntry) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != gen {
		return false
	}
	e.at = c.now()
	c.entries[jid] = e
	return true
}

// handleAvatar serves one JID's profile picture through the cache. A miss
// costs one rate-capped live lookup; an exhausted cap refuses (the UI
// keeps its letter fallback and retries on a later page load) rather than
// queueing WhatsApp traffic. Avatar bytes are WhatsApp-supplied content:
// the same sniff-and-allowlist rule as /api/media applies, except that a
// non-raster result is simply treated as having no avatar — an avatar is
// never worth an attachment download.
func (h *Handler) handleAvatar(w http.ResponseWriter, r *http.Request) {
	jid := r.URL.Query().Get("jid")
	if jid == "" {
		h.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "jid is required"})
		return
	}
	// A contact's photo is content about the account, cached or not.
	if err := h.locked(); err != nil {
		h.storeError(w, err, "")
		return
	}

	e, ok := h.avatars.get(jid)
	if !ok {
		if !h.avatars.limiter.Allow() {
			h.writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "avatar lookups are rate-capped; retry later"})
			return
		}
		gen := h.avatars.generation()
		data, err := h.deps.Bridge.ProfilePicture(r.Context(), jid)
		switch {
		case errors.Is(err, bridge.ErrNoProfilePicture):
			e = avatarEntry{none: true}
		case err != nil:
			e = avatarEntry{fail: true}
		case !rasterInline[http.DetectContentType(data)]:
			e = avatarEntry{none: true}
		default:
			e = avatarEntry{data: data}
		}
		if !h.avatars.putIf(gen, jid, e) {
			// Logged out while the lookup ran: the photo belongs to the
			// account just wiped, and is neither kept nor shown.
			h.storeError(w, store.ErrLocked, "")
			return
		}
	}

	switch {
	case e.fail:
		h.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "avatar lookup failed"})
	case e.none:
		h.writeJSON(w, http.StatusNotFound, map[string]string{"error": "no avatar"})
	default:
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Type", http.DetectContentType(e.data))
		// Revalidated on every view, not kept for an hour: a browser that
		// shows a cached photo without asking would keep showing the old
		// account's contacts after a logout. The ETag keeps a chat-list
		// refresh cheap: an unchanged photo costs a 304, after the lock
		// check above.
		sum := sha256.Sum256(e.data)
		etag := `"` + hex.EncodeToString(sum[:8]) + `"`
		w.Header().Set("Cache-Control", "private, no-cache")
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = w.Write(e.data) // #nosec G705 -- bytes sniff-verified as a raster image above; Content-Type is explicit and nosniff is set
	}
}
