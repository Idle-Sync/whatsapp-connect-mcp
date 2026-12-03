package mcpserv

import "context"

// lockedLive wraps the live WhatsApp surface so the calls that return
// account data (group members, group details, the block list) answer on
// the same terms as the store: refused with the store's lock error while
// WhatsApp has not confirmed the link or the account cannot be served.
// The other calls pass through: the ones that act on a stored message
// reach it through a store read first, which is locked already.
//
// It is applied once, in New, like the scope on the store, so a tool added
// later that uses these calls cannot forget it. A method added to Live
// passes through unlocked until it is listed here.
type lockedLive struct {
	Live
	st Store
}

func (l lockedLive) GroupParticipants(ctx context.Context, groupJID string) ([]string, error) {
	if err := l.st.Readable(); err != nil {
		return nil, err
	}
	return l.Live.GroupParticipants(ctx, groupJID)
}

func (l lockedLive) GroupInfo(ctx context.Context, groupJID string) (subject, description, ownerJID string, admins []string, err error) {
	if err := l.st.Readable(); err != nil {
		return "", "", "", nil, err
	}
	return l.Live.GroupInfo(ctx, groupJID)
}

func (l lockedLive) Blocklist(ctx context.Context) ([]string, error) {
	if err := l.st.Readable(); err != nil {
		return nil, err
	}
	return l.Live.Blocklist(ctx)
}
