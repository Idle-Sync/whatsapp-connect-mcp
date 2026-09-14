package accounts

import "sync/atomic"

// Binding is the account directory a running server is serving from,
// readable by everything bound to an account — the trust and readable-chat
// readers, session grants, scheduled sends, media and backups — and
// swapped by serve when a pairing names the account. It exists because
// the account is not always known at startup: an install still showing a
// QR code serves from the pending directory until the scan says whose
// files these are, and a re-pairing after a logout may name another
// number. Everything that reads it does so at the moment of use, so a
// swap is complete the instant it is made and needs no restart.
type Binding struct {
	paths atomic.Pointer[Paths]
}

// NewBinding starts a Binding at p.
func NewBinding(p Paths) *Binding {
	b := &Binding{}
	b.Set(p)
	return b
}

// Set makes p the account directory in force.
func (b *Binding) Set(p Paths) { b.paths.Store(&p) }

// Paths returns the account's paths as of now.
func (b *Binding) Paths() Paths { return *b.paths.Load() }

// Dir returns the account directory as of now — the form the readers
// bound to it take.
func (b *Binding) Dir() string { return b.Paths().Dir }
