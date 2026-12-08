package conversation

import (
	"slices"
)

// recover re-adopts the pair after a Manager restart.
func (r *runner) recover() {
	if r.conv.EventsOrder == eventsStateFirst {
		// The stored state lists the events it reflects that may not be
		// stored yet; their sequences are final.
		r.eventsAligned = true
		r.unsent = slices.Clone(r.conv.Outbox)
		for _, event := range r.unsent {
			r.sizeOutbox(eventSize(event))
		}
	}
	if r.conv.Status.Terminal() {
		// Ended: only its events are left to store, then its outbox emptied
		// and its message outcomes archived.
		r.publish()
		if r.outboxStale && len(r.unsent) == 0 {
			r.writeState()
		}
		r.archive()
		return
	}
	if r.conv.Status == StatusActive && !r.closing() {
		r.messengerNeedsSync = true
		_ = r.repairMessenger() // a read or a messenger command can retry
	}
	if r.conv.LegacyPaused {
		// An older V1 release saved the pause. The conversation resumes and
		// older clients clear the pause prompt. The
		// cleared pause and the agents' notices are saved together; the
		// notices are handed over below, once the processes are attached.
		r.conv.LegacyPaused = false
		r.record(EventConversationResumed, "", map[string]any{"reason": "pause_removed"})
		r.oweMessagingResumed()
		r.save()
	}
	// Messages a release before the durable inbox kept in memory are gone;
	// the drop is saved with its events, and their senders learn it below,
	// once the processes are attached again.
	var lost [2]int
	if len(r.conv.Pending) > 0 {
		for _, role := range r.conv.Roles() {
			var ids []string
			for _, pending := range r.conv.Pending {
				if pending.To == role {
					ids = append(ids, pending.ID)
				}
			}
			lost[role.index()] = r.discardPending(role, ids, "manager_restart")
		}
		r.conv.Pending = nil
		r.save()
	}
	defer func() {
		for _, role := range r.conv.Roles() {
			r.noticeDropped(role.Other(), lost[role.index()], "manager_restart")
		}
		// Notices the previous Manager owed and that no confirmation reached.
		for _, role := range r.conv.Roles() {
			r.sendNotices(role)
		}
	}()
	for _, role := range r.conv.Roles() {
		a := r.conv.Participant(role)
		// A start the previous Manager did not finish may own a process; a
		// restart owed after an ended process (ProcessEnded) waits there for
		// what that process left.
		if (a.State == AgentStarting || a.State == AgentRestarting || len(a.StartArgv) > 0) && a.Ending == nil {
			r.halfStarts[role.index()] = true
			continue
		}
		// Every process that may still owe output is read again, to its
		// terminal frame even when it has ended meanwhile: its
		// end is known only once its output is read.
		if a.ExecutionID != "" && !a.ProcessEnded && (a.Ending != nil || a.State == AgentReady || a.State == AgentWorking) {
			live := newLiveAgent(a.Generation)
			live.skipSeq, live.skip = a.Cursor+1, a.CursorSkip
			r.live[role.index()] = live
			if entry := r.sending(role); entry != nil && entry.Send != nil && entry.Send.Generation == a.Generation {
				// Whether the previous Manager wrote it is unknown: it is
				// written again (at most once) after the backlog is read.
				live.unresolvedID = entry.ID
			}
			r.attach(role, live, a.ExecutionID, a.Cursor)
		}
	}
	if r.conv.StopStatus != "" {
		r.continueStop() // a stop the previous Manager did not finish
		return
	}
	if r.conv.Status != StatusActive {
		return
	}
	for _, role := range r.conv.Roles() {
		if r.halfStarts[role.index()] {
			r.finishHalfStart(role)
		}
		// Older saves could mark the conversation active before its participants'
		// first state. Recovery must supply the missing first state.
		if a := r.conv.Participant(role); a.State == AgentPending && a.Generation == 0 && !r.halfStarts[role.index()] {
			r.activate(role)
		}
	}
	// Accepted messages whose wake the previous Manager may not have run.
	r.wakeOwed()
}
