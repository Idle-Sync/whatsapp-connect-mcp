package feedback

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// logFileName is the file in the data directory recording when this
// machine last posted feedback, so the daily limit survives restarts. A
// stdio client starts a fresh serve per session; a limit kept in memory
// would reset every time one did.
const logFileName = "feedback.json"

// lockFileName is the file whose OS lock serialises the read-check-write
// of the log across processes. Every stdio client session runs its own
// serve against the same data directory, so the in-process mutex alone
// would let two sessions both read N posts and both write N+1.
const lockFileName = "feedback.lock"

// limitWindow is the rolling window the daily limit counts over.
const limitWindow = 24 * time.Hour

// DefaultDailyLimit is how many issues and comments feedback may post in
// any 24 hours. Low on purpose: this is for the odd real finding, and a
// model that loops on a failing tool must not fill the tracker.
const DefaultDailyLimit = 3

// postLog is the on-disk record: the Unix times of recent posts.
type postLog struct {
	Posted []int64 `json:"posted"`
}

// lockLog takes the data directory's feedback lock, waiting for another
// process that holds it, and returns the function that releases it.
func lockLog(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, lockFileName), os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- path is the data directory plus a constant name
	if err != nil {
		return nil, fmt.Errorf("open feedback lock: %w", err)
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("take feedback lock: %w", err)
	}
	return func() {
		_ = unlockFile(f)
		_ = f.Close()
	}, nil
}

// recentPosts reads the log and returns the posts inside the window
// ending at now. A missing file is an empty log. A corrupt one is an
// error rather than an empty log: reading garbage as "nothing posted"
// would lift the limit.
func recentPosts(dir string, now time.Time) ([]int64, error) {
	data, err := os.ReadFile(filepath.Join(dir, logFileName)) // #nosec G304 -- path is the data directory plus a constant name
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read feedback log: %w", err)
	}
	var l postLog
	if err := json.Unmarshal(data, &l); err != nil {
		return nil, fmt.Errorf("feedback log %s is not valid JSON; delete it to reset the daily limit", logFileName)
	}
	cutoff := now.Add(-limitWindow).Unix()
	kept := l.Posted[:0]
	for _, t := range l.Posted {
		if t > cutoff {
			kept = append(kept, t)
		}
	}
	return kept, nil
}

// writePosts replaces the log with posted, atomically and mode 0600.
func writePosts(dir string, posted []int64) error {
	data, err := json.Marshal(postLog{Posted: posted})
	if err != nil {
		return fmt.Errorf("encode feedback log: %w", err)
	}
	tmp, err := os.CreateTemp(dir, logFileName+".tmp-*")
	if err != nil {
		return fmt.Errorf("write feedback log: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }() // no-op once renamed away
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write feedback log: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write feedback log: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return fmt.Errorf("write feedback log: %w", err)
	}
	if err := os.Rename(tmpPath, filepath.Join(dir, logFileName)); err != nil {
		return fmt.Errorf("write feedback log: %w", err)
	}
	return nil
}

// limitError says the daily limit is used up and when the next post is
// allowed.
func limitError(posted []int64, limit int) error {
	oldest := posted[0]
	for _, t := range posted {
		oldest = min(oldest, t)
	}
	next := time.Unix(oldest, 0).Add(limitWindow).UTC()
	return fmt.Errorf("feedback limit reached: %d posts in the last 24 hours; the next one is allowed after %s",
		limit, next.Format(time.RFC3339))
}
