package chatintegrations

import (
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

const typingWorkTTL = 15 * time.Second

type activeTypingWork struct {
	turnID     string
	generation int
	expires    time.Time
}

// TypingWork is one room's aggregate of turns and background work. Only
// an attached observation renews the typing lease for a running process.
type TypingWork struct {
	stateSeq uint64
	turns    [2]activeTypingWork
}

func (s *TypingWork) Observe(snapshot conversation.Snapshot, now time.Time) {
	if snapshot.StateSeq < s.stateSeq {
		return
	}
	s.stateSeq = snapshot.StateSeq
	var turns [2]activeTypingWork
	if snapshot.Status == string(conversation.StatusActive) {
		for _, participant := range snapshot.Participants {
			index := 0
			switch participant.Role {
			case conversation.Primary:
			case conversation.Peer:
				index = 1
			default:
				continue
			}
			if !conversation.ParticipantWorking(participant) {
				continue
			}
			var turnID string
			if participant.Turn != nil {
				turnID = participant.Turn.ID
			}
			previous := s.turns[index]
			if participant.Stream != nil && participant.Stream.State == conversation.StreamAttached {
				turns[index] = activeTypingWork{turnID, participant.Generation, now.Add(typingWorkTTL)}
			} else if previous.generation == participant.Generation && previous.turnID == turnID {
				turns[index] = previous
			}
		}
	}
	s.turns = turns
}

func (s *TypingWork) ActiveAt(now time.Time) bool {
	return now.Before(s.turns[0].expires) || now.Before(s.turns[1].expires)
}

// StillActive checks that the latest observation still describes a turn or
// background work that was already eligible before the paced write.
func (s *TypingWork) StillActive(previous TypingWork, now time.Time) bool {
	for index, turn := range s.turns {
		old := previous.turns[index]
		if now.Before(turn.expires) && now.Before(old.expires) && turn.turnID == old.turnID && turn.generation == old.generation {
			return true
		}
	}
	return false
}
