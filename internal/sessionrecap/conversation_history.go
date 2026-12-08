package sessionrecap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
)

func (w *Worker) readSources(ctx context.Context, s session.Record, bindings sourceBindings, inspection *historyReadReport) ([]recap.Source, error) {
	sources, err := w.read(ctx, s, bindings.threads, bindings.cadenceMarkers(s), inspection)
	if err != nil {
		return nil, err
	}
	if bindings.conversation == nil || bindings.conversation.ID == "" {
		out := make([]recap.Source, 0, len(sources))
		for _, source := range sources {
			if source.Native == nil {
				out = append(out, source)
			} else if compiled, ok := compileEvidence([]recap.Source{source}, nil); ok {
				out = append(out, compiled)
			}
		}
		return out, nil
	}
	primary, primaryFound := recapHistory(sources, bindings.threads[0])
	if !primaryFound {
		return nil, nil
	}
	if len(bindings.threads) < 2 {
		if primary.Native != nil {
			if compiled, ok := compileEvidence([]recap.Source{primary}, bindings.conversation); ok {
				return []recap.Source{compiled}, nil
			}
			return nil, nil
		}
		return []recap.Source{primary}, nil
	}
	peer, peerFound := recapHistory(sources, bindings.threads[1])
	if !peerFound {
		return nil, nil
	}
	if primary.Native != nil || peer.Native != nil {
		if compiled, ok := compileEvidence([]recap.Source{primary, peer}, bindings.conversation); ok {
			return []recap.Source{compiled}, nil
		}
		return nil, nil
	}
	if peer.History != "" && primary.History != "" {
		primary.History = "Primary:\n" + tailHistory(primary.History) + "\n\nPeer:\n" + tailHistory(peer.History)
	}
	revision := sha256.Sum256([]byte(primary.Revision + "\x00" + peer.ThreadID + "\x00" + peer.Revision))
	primary.Revision = hex.EncodeToString(revision[:])
	if peer.LastEvent.After(primary.LastEvent) {
		primary.LastEvent = peer.LastEvent
	}
	primary.Busy = primary.Busy || peer.Busy
	return []recap.Source{primary}, nil
}

func recapHistory(sources []recap.Source, thread string) (recap.Source, bool) {
	for _, source := range sources {
		if source.ThreadID == thread {
			return source, true
		}
	}
	return recap.Source{}, false
}

func tailHistory(history string) string {
	const maxParticipantBytes = 12 << 10
	if len(history) <= maxParticipantBytes {
		return history
	}
	start := len(history) - maxParticipantBytes
	for !utf8.RuneStart(history[start]) {
		start++
	}
	return strings.TrimSpace(history[start:])
}
