package main

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/idle-sync/whatsapp-connect-mcp/internal/accounts"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/config"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/sessiontrust"
)

// prepareAccount resolves where the paired account's data lives, moving a
// pre-0.3.8 flat layout into place the first time it runs.
//
// Adoption only happens for a paired install. An install still showing a
// QR code does not know whose the legacy files are, and filing one
// person's history under another's number is not a mistake that can be
// undone afterwards — so the pending directory is used and the legacy
// files are left exactly where they are until pairing says who they
// belong to.
//
// What moved is printed rather than done silently: someone whose data
// directory changed shape between two runs should be able to read why.
func prepareAccount(dataDir, ownJID string, out io.Writer) (accounts.Paths, error) {
	acct, err := accounts.For(dataDir, ownJID)
	if err != nil {
		return accounts.Paths{}, err
	}
	if ownJID == "" {
		return acct, nil
	}

	moved, err := accounts.AdoptLegacy(dataDir, acct)
	if err != nil {
		return accounts.Paths{}, err
	}
	if len(moved) > 0 {
		_, _ = fmt.Fprintf(out, "serve: moved %s into this account's own directory — each paired number now keeps its messages, trust list, readable chats and schedules separately\n",
			strings.Join(moved, ", "))
	}

	split, err := config.SplitLegacy(dataDir, acct.Dir)
	if err != nil {
		return accounts.Paths{}, err
	}
	if split {
		_, _ = fmt.Fprintln(out, "serve: moved the trust list and readable-chat settings into this account's own settings file; rate limits and outbox roots stay shared")
	}
	return acct, nil
}

// attachAccount points the store at the account ownJID's own messages.db
// once a pairing has said which account this is — setup's use, after the
// wizard; serve does the same inside its paired hook, alongside the rest
// of what it rebinds.
func attachAccount(dataDir, ownJID string, st attachable, out io.Writer) error {
	if ownJID == "" {
		return nil
	}
	acct, err := prepareAccount(dataDir, ownJID, out)
	if err != nil {
		return err
	}
	return st.Attach(acct.Messages())
}

// wipeAccount deletes what the account ownJID received from WhatsApp,
// once WhatsApp has said this device is no longer linked to it. The store
// is pointed back at the pending directory first — that releases the
// account's messages.db so it can be deleted on every OS, and leaves the
// (locked) store somewhere valid for the next pairing to attach from.
//
// A failure here is loud and stops nothing else: the reads are already
// locked by the guard, so what could not be deleted still cannot be shown,
// and the operator is told what to run.
func wipeAccount(dataDir, ownJID string, st attachable, out io.Writer) error {
	if ownJID == "" {
		return nil
	}
	acct, err := accounts.For(dataDir, ownJID)
	if err != nil {
		return err
	}
	// The store is released first so the database can be deleted, but the
	// wipe runs whether or not that worked: an attach that fails must not
	// leave the media and the backups (full copies of the database) in
	// place — the reads are locked either way, and every failure is named.
	var failures []error
	if pending, err := accounts.For(dataDir, ""); err != nil {
		failures = append(failures, err)
		st.Detach()
	} else if pending.Dir == acct.Dir {
		// The account being wiped is the pending one (a JID with no
		// account id of its own): attaching it would be a no-op that
		// leaves the handle open on the file about to be deleted.
		st.Detach()
	} else if err := st.Attach(pending.Messages()); err != nil {
		failures = append(failures, fmt.Errorf("release the account's message store: %w", err))
		// Let go of the file some other way: a store still naming it
		// would take the re-pairing's attach of the same path for a
		// no-op and serve the deleted file through the orphaned handle.
		st.Detach()
	}
	removed, err := accounts.Wipe(acct)
	if len(removed) > 0 {
		_, _ = fmt.Fprintf(out, "logged out — deleted this account's stored %s; its settings are kept for the next pairing\n",
			strings.Join(removed, ", "))
	}
	if err != nil {
		failures = append(failures, err)
	}
	if len(failures) > 0 {
		return fmt.Errorf("%w — run `whatsapp-connect-mcp reset` to finish removing the account's data", errors.Join(failures...))
	}
	return nil
}

// adoptAccount readies the account a pairing named for this running
// server: its directory, its message store attached, and no session
// grants. Session grants are for this process only; the startup clear
// covered the directory the run started on, but an account this run
// pairs into later may hold grants a killed earlier process left, and
// they must not go live with the binding.
func adoptAccount(dataDir, ownJID string, st attachable, out io.Writer) (accounts.Paths, error) {
	p, err := prepareAccount(dataDir, ownJID, out)
	if err != nil {
		return accounts.Paths{}, err
	}
	if err := st.Attach(p.Messages()); err != nil {
		return accounts.Paths{}, err
	}
	if err := sessiontrust.Open(p.Dir).ClearAtStartup(); err != nil {
		return accounts.Paths{}, err
	}
	return p, nil
}

// attachable is the slice of *store.Store this needs, kept narrow so the
// pairing and logout paths can be tested without a database.
type attachable interface {
	Attach(path string) error
	Detach()
}

// cliAccount resolves the paired account's paths for a short-lived
// command, adopting a pre-0.3.8 layout if that has not happened yet.
//
// Adopting here as well as in serve is deliberate. serve adopts before it
// opens anything, so a running server has already done it and this finds
// nothing left to move; and a `trust --list` run after upgrading but
// before the next serve would otherwise read an account file that does not
// exist yet. Each file moves with one rename, so two processes racing can
// only mean one of them finds the file already gone.
func cliAccount(dataDir string, out io.Writer) (accounts.Paths, error) {
	ownJID, err := accounts.Current(dataDir)
	if err != nil {
		return accounts.Paths{}, err
	}
	return prepareAccount(dataDir, ownJID, out)
}
