package workspace

import "time"

// The unread count shares the time of the sidebar metadata read and comes
// last in it. On a cold database it often does not finish: the list is then
// sent on time with the previous count, and the count is read again by
// itself.

// unreadRetry paces the reads of an owner's counts that were not read.
type unreadRetry struct {
	pause time.Duration
	due   time.Time
}

// keepUnread carries the known counts, each with its first message, into a
// new projection, for the sessions whose count is not read with it.
func keepUnread(snapshot *Snapshot, previous Snapshot) {
	known := make(map[string]Session, len(previous.Sessions))
	for _, old := range previous.Sessions {
		known[old.ID] = old
	}
	for i := range snapshot.Sessions {
		if value := &snapshot.Sessions[i]; hasConversationMetadata(*value) {
			old := known[value.ID]
			value.unreadConversationID = old.unreadConversationID
			value.Unread, value.FirstUnreadSeq = old.Unread, old.FirstUnreadSeq
		}
	}
}

// addDueUnreadLocked adds to the activity marks the sandboxes whose count was
// not read, so that one batch answers both: sandboxes that change on every
// tick would otherwise keep the one read of the owner busy. They are due on
// the next tick at first, then after a pause that doubles up to the period of
// the full refresh.
func (m *Manager) addDueUnreadLocked(marks map[string]map[string]struct{}) map[string]map[string]struct{} {
	now := m.cfg.Now()
	for id, owner := range m.owners {
		if len(owner.clients) == 0 {
			continue
		}
		var unknown []string
		for _, value := range owner.snapshot.Sessions {
			if value.unreadUnknown && hasConversationMetadata(value) {
				unknown = append(unknown, value.ID)
			}
		}
		if len(unknown) == 0 {
			owner.unread = unreadRetry{}
			continue
		}
		if now.Before(owner.unread.due) || owner.load != nil {
			continue // a running load answers the counts too, or a later tick does
		}
		owner.unread.pause = min(max(2*owner.unread.pause, m.cfg.ActivityEvery), m.cfg.RefreshEvery)
		owner.unread.due = now.Add(owner.unread.pause)
		if marks == nil {
			marks = make(map[string]map[string]struct{})
		}
		if marks[id] == nil {
			marks[id] = make(map[string]struct{}, len(unknown))
		}
		for _, sessionID := range unknown {
			marks[id][sessionID] = struct{}{}
		}
	}
	return marks
}
