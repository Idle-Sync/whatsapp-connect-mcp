package store

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"
)

// BackupTo writes a consistent snapshot of the open database to path,
// safely even while another process is writing (the snapshot is one read
// transaction under WAL, and the DSN's busy_timeout covers lock waits).
// The destination must not already exist: refusing to overwrite is what
// keeps a mistyped --dest from destroying a previous backup.
//
// sqlite-specific: VACUUM INTO (SQLite >= 3.27). Postgres equivalent:
// pg_dump / pg_basebackup.
func (s *Store) BackupTo(path string) error {
	// A backup is every row leaving the database at once; it is a read.
	db, err := s.readConn()
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); err == nil {
		return errBackupExists
	} else if !errors.Is(err, os.ErrNotExist) {
		return errors.New("backup destination could not be checked")
	}
	// Written under a temporary name and moved into place only if, once
	// it is complete, the same database is still attached and readable. A
	// logout that lands while the copy is being written locks reads before
	// its wipe starts, so this check sees it, and a full copy of the
	// account's messages is never left behind in a directory the wipe has
	// already cleared, or is about to miss.
	// The name is unique and this call's own (VACUUM INTO refuses an
	// existing file, so the placeholder is removed first), so a failure
	// never deletes a file something else put there.
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.partial")
	if err != nil {
		return errors.New("back up database: write failed — check free disk space and that the destination directory exists")
	}
	tmp := f.Name()
	_ = f.Close()
	if err := os.Remove(tmp); err != nil {
		return errors.New("back up database: could not prepare the copy")
	}
	if _, err := db.Exec(`VACUUM INTO ?`, tmp); err != nil {
		_ = os.Remove(tmp)
		return errors.New("back up database: write failed — check free disk space and that the destination directory exists")
	}
	if cur, err := s.readConn(); err != nil || cur != db {
		_ = os.Remove(tmp)
		if err == nil {
			err = ErrLocked
		}
		return err
	}
	err = placeNoReplace(tmp, path)
	_ = os.Remove(tmp)
	return err
}

// errBackupExists is BackupTo's answer for a destination that exists.
var errBackupExists = errors.New("backup destination already exists")

// placeNoReplace puts the finished copy at tmp in place at path, failing
// if path exists by then: the Stat at the top of BackupTo runs before the
// slow copy, and two backups started in the same second share a default
// name. A rename would replace the other file, so it is a hard link, which
// refuses an existing name, and where the volume has no hard links (FAT,
// some network shares) an exclusive create and a copy. The caller removes
// tmp.
func placeNoReplace(tmp, path string) error {
	err := os.Link(tmp, path)
	if err == nil {
		return nil
	}
	if errors.Is(err, os.ErrExist) {
		return errBackupExists
	}
	src, err := os.Open(tmp) // #nosec G304 -- tmp is the temporary file this backup created
	if err != nil {
		return errors.New("back up database: could not move the finished copy into place")
	}
	defer func() { _ = src.Close() }()
	dst, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- the backup destination the caller chose
	if errors.Is(err, os.ErrExist) {
		return errBackupExists
	}
	if err != nil {
		return errors.New("back up database: could not move the finished copy into place")
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		_ = os.Remove(path)
		return errors.New("back up database: write failed — check free disk space")
	}
	if err := dst.Close(); err != nil {
		_ = os.Remove(path)
		return errors.New("back up database: write failed — check free disk space")
	}
	return nil
}

// DefaultBackupPath is the destination the backup command and the
// dashboard's backup action share when the caller doesn't choose one:
// <dataDir>/backups/messages-<UTC timestamp>.db.
func DefaultBackupPath(dataDir string, now time.Time) string {
	return filepath.Join(dataDir, "backups",
		"messages-"+now.UTC().Format("20060102-150405")+".db")
}
