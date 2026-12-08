package conversation

import (
	"slices"
	"time"
)

// The rate window is evaluated at one instant (now) per decision. A scan
// that read the clock for each message could see the window of a sender
// end between two of its messages and deliver the later one first.

// recentPeerSends are sender's partner messages handed over within the
// rate window that ends at now.
func (r *runner) recentPeerSends(sender Role, now time.Time) []time.Time {
	a := r.conv.Participant(sender)
	if a == nil {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(a.PeerSends), func(at time.Time) bool { return now.Sub(at) >= peerRateWindow })
}

// recentOutsideSends are the messages of one outside source (the sending
// sandbox's session ID) handed over within the rate window
// that ends at now.
func (r *runner) recentOutsideSends(source string, now time.Time) []time.Time {
	return slices.DeleteFunc(slices.Clone(r.conv.OutsideRate[source]), func(at time.Time) bool { return now.Sub(at) >= peerRateWindow })
}

// recentSendsOf are the sends messages_per_minute counts for an agent's
// message at now: its local sender's, or its outside source's. Each source
// has its own count.
func (r *runner) recentSendsOf(entry *InboxEntry, now time.Time) []time.Time {
	if entry.Outside != nil {
		return r.recentOutsideSends(entry.Outside.SessionID, now)
	}
	return r.recentPeerSends(entry.From, now)
}

// countSend records that an agent's message takes its place in its
// source's messages_per_minute now. The sources whose window is empty are
// forgotten, so the stored counts stay within the sources that write.
func (r *runner) countSend(entry *InboxEntry, now time.Time) {
	entry.RateCounted = true
	window := r.service.now()
	if entry.Outside == nil {
		sender := r.conv.Participant(entry.From)
		sender.PeerSends = append(r.recentPeerSends(entry.From, window), now)
		return
	}
	rate := map[string][]time.Time{}
	for source := range r.conv.OutsideRate {
		if recent := r.recentOutsideSends(source, window); len(recent) > 0 {
			rate[source] = recent
		}
	}
	rate[entry.Outside.SessionID] = append(rate[entry.Outside.SessionID], now)
	r.conv.OutsideRate = rate
}

// peerRateWindow is the period messages_per_minute counts over.
const peerRateWindow = time.Minute

// armRate runs the pump of role again when the oldest partner send in the
// window expires; housekeeping retries it as well.
func (r *runner) armRate(role Role) {
	if r.rateTimers[role.index()] != nil {
		return
	}
	var oldest time.Time
	now := r.service.now()
	recent := [][]time.Time{}
	for _, sender := range r.conv.Roles() {
		recent = append(recent, r.recentPeerSends(sender, now))
	}
	for source := range r.conv.OutsideRate {
		recent = append(recent, r.recentOutsideSends(source, now))
	}
	for _, times := range recent {
		for _, at := range times {
			if oldest.IsZero() || at.Before(oldest) {
				oldest = at
			}
		}
	}
	if oldest.IsZero() {
		return
	}
	wait := max(oldest.Add(peerRateWindow).Sub(now), 0)
	r.rateTimers[role.index()] = time.AfterFunc(wait, func() {
		r.post(r.ctx, func() {
			r.rateTimers[role.index()] = nil
			r.pump(role)
		})
	})
}

// Backoff of the probes of a turn that takes no input (inputBlocked).
const (
	blockedProbeBase = 5 * time.Second
	blockedProbeMax  = time.Minute
)

// blockedBackoff is the wait before probe number probes+1.
func blockedBackoff(probes int) time.Duration {
	return min(blockedProbeBase<<min(max(probes-1, 0), 4), blockedProbeMax)
}
