package conversation

import (
	"sync/atomic"
	"time"

	"github.com/koltsovdev/pandbox/internal/observability"
)

const messengerAuditQueueSize = 128

type messengerAudit struct {
	queue   chan observability.Event
	dropped atomic.Uint64
}

// SetAuditRecorder starts the metadata-only audit worker before recovery.
func (s *Service) SetAuditRecorder(recorder *observability.Recorder) {
	if recorder == nil || s.audit != nil {
		return
	}
	audit := &messengerAudit{queue: make(chan observability.Event, messengerAuditQueueSize)}
	s.audit = audit
	s.wg.Add(1)
	go s.runMessengerAudit(audit, recorder)
}

func (s *Service) runMessengerAudit(audit *messengerAudit, recorder *observability.Recorder) {
	defer s.wg.Done()
	for s.ctx.Err() == nil {
		select {
		case <-s.ctx.Done():
			return
		case event := <-audit.queue:
			recorder.Record(event)
			if len(audit.queue) == 0 && s.ctx.Err() == nil {
				if dropped := audit.dropped.Swap(0); dropped != 0 {
					s.logger.Warn("Messenger audit queue overflowed", "event", "messenger_audit_dropped", "reason_code", "queue_full", "dropped", dropped)
				}
			}
		}
	}
}

// auditSandboxMessageOutcome observes the sender's stored result. The same
// event can be replayed from the outbox after a restart with the same ID.
func (r *runner) auditSandboxMessageOutcome(event Event) {
	audit := r.service.audit
	if audit == nil || r.service.ctx.Err() != nil {
		return
	}
	var outcome string
	switch event.Type {
	case EventSandboxMessage:
		if event.Data["direction"] != "sent" {
			return
		}
		switch event.Data["admission"] {
		case "admitted":
			outcome = "admitted"
		case codeUnconfirmed:
			outcome = codeUnconfirmed
		default:
			return
		}
	case EventSandboxMessageRefused:
		outcome = "refused"
	default:
		return
	}
	id, _ := event.Data["message_id"].(string)
	if id == "" || event.At.IsZero() {
		return
	}
	entry := observability.Event{
		Action: "sandbox_message_outcome", ResourceType: "messenger_message", ResourceID: id, Outcome: outcome,
		Sequence: event.Seq, OccurredAt: event.At.UTC().Truncate(time.Millisecond),
	}
	select {
	case audit.queue <- entry:
	default:
		audit.dropped.Add(1)
	}
}
