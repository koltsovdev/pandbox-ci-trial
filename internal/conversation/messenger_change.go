package conversation

import (
	"context"

	"github.com/koltsovdev/pandbox/internal/session"
)

type MessengerChangeResult struct {
	Mode    session.MessengerMode `json:"mode"`
	Changed bool                  `json:"changed"`
}

type sandboxMessengerWriter interface {
	ChangeMessenger(context.Context, string, string, session.MessengerMode, session.MessengerMode, int64) (bool, error)
}

const messengerChanged = "messenger_changed"

func (s *Service) ChangeMessenger(ctx context.Context, ownerID, id string, wanted, expected session.MessengerMode) (MessengerChangeResult, error) {
	if ownerID == "" || id == "" || !wanted.Known() || !expected.Known() {
		return MessengerChangeResult{}, ErrInvalidInput
	}
	var result MessengerChangeResult
	err := s.activeCommand(ctx, ownerID, id, func(r *runner) error {
		var err error
		result, err = r.changeMessenger(wanted, expected)
		return err
	})
	if err != nil {
		return MessengerChangeResult{}, err
	}
	return result, nil
}

func (r *runner) changeMessenger(wanted, expected session.MessengerMode) (MessengerChangeResult, error) {
	result := MessengerChangeResult{}
	if err := r.admitActiveCommand(); err != nil {
		return result, err
	}
	sandbox, err := r.messengerSandbox()
	if err != nil {
		return result, ErrUnconfirmed
	}
	if err := r.reconcileMessenger(&sandbox); err != nil {
		return result, err
	}
	present := sandbox.MessengerMode()
	refuse := func(code, message string) (MessengerChangeResult, error) {
		return result, &SelectionChangeRefusal{Code: code, Message: message}
	}
	switch {
	case r.conv.Messenger == MessengerUnsupported:
		return refuse("messenger_unsupported", "The sandbox runtime does not support the messenger")
	case present == wanted:
		return MessengerChangeResult{Mode: present}, nil
	case present != expected:
		return refuse("messenger_stale", "The messenger position has changed")
	case wanted == session.MessengerProject && !session.ValidMessengerCreate(false, string(wanted), sandbox.RepositoryID):
		return refuse("messenger_repository_required", "Project mode requires a repository")
	case present.Enabled() != wanted.Enabled():
		return r.switchMessenger(sandbox, wanted)
	}
	// Narrowing first withdraws All admission from the previous V1.
	// Widening keeps Project until the authoritative write is confirmed.
	r.messengerNeedsSync = true
	r.messengerAttempt = wanted
	if wanted == session.MessengerProject {
		if err := r.saveMessenger(messengerProjection{}, false); err != nil {
			return result, err
		}
	}
	if err := r.writeSandboxMessenger(sandbox, wanted); err != nil {
		return result, err
	}
	if err := r.saveMessenger(projectMessenger(wanted, true), true); err != nil {
		return result, err
	}
	r.messengerNeedsSync = false
	r.messengerAttempt = ""
	return MessengerChangeResult{Mode: wanted, Changed: true}, nil
}

// switchMessenger turns the messenger on or off. The tools and
// instructions are frozen per process, so the change works like a model
// change (selection_change.go): it waits until the primary is idle or
// ready and quiet, ends a ready process the endIdle way, and the next
// start of the same agent conversation carries the new position. The
// sandbox write stays the commit point; reconcileMessenger restores the
// stored position after a write that was not confirmed.
func (r *runner) switchMessenger(sandbox session.Record, wanted session.MessengerMode) (MessengerChangeResult, error) {
	primary := r.conv.Participant(Primary)
	if err := r.selectionChangeAdmissible(primary); err != nil {
		return MessengerChangeResult{}, err
	}
	refuse := func(code, message string) (MessengerChangeResult, error) {
		return MessengerChangeResult{}, &SelectionChangeRefusal{Code: code, Message: message}
	}
	if wanted.Enabled() {
		switch has, err := r.runtimeHasMessenger(); {
		case err != nil:
			return MessengerChangeResult{}, ErrUnconfirmed
		case !has:
			return refuse("messenger_unsupported", "The sandbox runtime does not support the messenger")
		}
	} else if len(r.conv.OutsideSends) > 0 {
		return refuse("messenger_sends_pending", "Messages to other sandboxes still wait for their answer")
	}
	// Off first withdraws the listing and the admission, as a narrowing
	// does. Either way a ready process ends before the write, so no
	// process outlives the position it was started with.
	r.messengerNeedsSync = true
	r.batch(func() {
		if !wanted.Enabled() {
			r.conv.Messenger, r.conv.MessengerScope = "", ""
			r.dirty = true
		}
		if primary.State == AgentReady {
			r.endAgent(Primary, AgentIdle, messengerChanged)
		}
	})
	if r.fenced || r.unconfirmedMemory() {
		return MessengerChangeResult{}, ErrUnconfirmed
	}
	if err := r.writeSandboxMessenger(sandbox, wanted); err != nil {
		return MessengerChangeResult{}, err
	}
	if err := r.saveMessenger(projectMessenger(wanted, true), true); err != nil {
		return MessengerChangeResult{}, err
	}
	r.messengerNeedsSync = false
	return MessengerChangeResult{Mode: wanted, Changed: true}, nil
}

type messengerProjection struct {
	legacy, scope string
}

type messengerFence struct {
	mode     session.MessengerMode
	revision int64
}

func projectMessenger(mode session.MessengerMode, supported bool) messengerProjection {
	projection := messengerProjection{}
	if mode == session.MessengerProject {
		projection.scope = string(mode)
	}
	if mode.Enabled() && !supported {
		projection.legacy = MessengerUnsupported
	} else if mode == session.MessengerAll {
		projection.legacy = MessengerOn
	}
	return projection
}

func (p messengerProjection) mode() session.MessengerMode {
	return session.MessengerPosition(p.legacy == MessengerOn || p.legacy == MessengerUnsupported, p.scope)
}

func (p messengerProjection) put(data map[string]any) {
	if p.legacy != "" {
		data["messenger"] = p.legacy
	}
	if p.scope != "" {
		data["messenger_scope"] = p.scope
	}
}

func (c Conversation) messengerProjection() messengerProjection {
	return messengerProjection{legacy: c.Messenger, scope: c.MessengerScope}
}

func (c Conversation) messengerEnabled() bool {
	return c.Messenger != MessengerUnsupported && c.messengerProjection().mode().Enabled()
}

// A live switch retains the capability that preceded it while admission
// is restricted. A recovered runner has only the stored projection.
func (r *runner) messengerCapable() bool {
	return r.messengerAttempt != "" || r.conv.messengerEnabled()
}

func (r *runner) messengerSandbox() (session.Record, error) {
	ctx, cancel := context.WithTimeout(r.ctx, lookupTimeout)
	defer cancel()
	return r.service.sandboxes.Get(ctx, r.conv.OwnerID, r.conv.SessionID)
}

func (r *runner) repairMessenger() error {
	if !r.messengerNeedsSync || r.conv.Status != StatusActive || r.closing() {
		return nil
	}
	if err := r.confirmMemory(); err != nil {
		return err
	}
	sandbox, err := r.messengerSandbox()
	if err != nil {
		return ErrUnconfirmed
	}
	return r.reconcileMessenger(&sandbox)
}

func (r *runner) messengerCapabilityUnconfirmed() bool {
	return r.messengerNeedsSync && !r.conv.messengerProjection().mode().Enabled() && r.messengerAttempt == ""
}

func (r *runner) retryMessengerStart() {
	live := r.live[Primary.index()]
	if live == nil || live.startOwed == nil {
		return
	}
	primary := r.conv.Participant(Primary)
	if live.startOwed.state == AgentStarting && (primary.State == AgentIdle || primary.State == AgentUnavailable) && !r.hasAccepted(Primary) {
		live.startOwed = nil
		return
	}
	if r.messengerCapabilityUnconfirmed() && r.repairMessenger() != nil {
		return
	}
	r.startIfOwed(Primary)
}

func (r *runner) reconcileMessenger(sandbox *session.Record) error {
	before := r.conv.messengerProjection()
	previous := before.mode()
	mode := sandbox.MessengerMode()
	after := before
	if previous != mode {
		r.messengerNeedsSync = true
		var known bool
		after, known = r.sandboxMessenger(*sandbox)
		if !known {
			return ErrUnconfirmed
		}
	}
	// A dropped acknowledgement can leave an older CAS in flight. A
	// recovered blank projection might also come from an older writer.
	// Matching Project alone cannot prove that a widening was abandoned.
	attempt := r.messengerAttempt
	fence := r.messengerFence
	fenced := fence.mode == mode && fence.revision <= sandbox.ViewRevision
	if !fenced && mode.Enabled() && (attempt != "" && attempt != mode ||
		attempt == "" && (previous == session.MessengerOff ||
			r.messengerNeedsSync && previous == session.MessengerProject && mode == session.MessengerProject)) {
		if err := r.writeSandboxMessenger(*sandbox, mode); err != nil {
			return err
		}
		sandbox.ViewRevision++
		r.messengerFence = messengerFence{mode: mode, revision: sandbox.ViewRevision}
	}
	if before != after {
		// Blank to All restores the admission removed by an aborted
		// narrowing. A transition involving Project is published.
		publish := previous == session.MessengerProject || mode == session.MessengerProject
		if err := r.saveMessenger(after, publish); err != nil {
			return err
		}
	}
	r.messengerNeedsSync = false
	r.messengerAttempt = ""
	r.messengerFence = messengerFence{}
	return nil
}

func (r *runner) writeSandboxMessenger(sandbox session.Record, wanted session.MessengerMode) error {
	writer, ok := r.service.sandboxes.(sandboxMessengerWriter)
	if !ok {
		return ErrUnconfirmed
	}
	ctx, cancel := context.WithTimeout(r.ctx, saveTimeout)
	defer cancel()
	changed, err := writer.ChangeMessenger(ctx, r.conv.OwnerID, r.conv.SessionID, sandbox.MessengerMode(), wanted, sandbox.ViewRevision)
	if err != nil || !changed {
		reason := "conditional_write_missed"
		if err != nil {
			reason = "unconfirmed_store_write"
		}
		r.service.logger.Warn("sandbox messenger write was not confirmed", "conversation_id", r.conv.ID,
			"sandbox_id", r.conv.SessionID, "view_revision", sandbox.ViewRevision, "mode", wanted, "reason", reason)
		return ErrUnconfirmed
	}
	return nil
}

func (r *runner) saveMessenger(projection messengerProjection, publish bool) error {
	r.conv.Messenger, r.conv.MessengerScope = projection.legacy, projection.scope
	if publish {
		data := map[string]any{"status": string(StatusActive), "reason": messengerChanged}
		projection.put(data)
		r.record(EventConversationStatus, "", data)
	}
	if err := r.save(); err != nil {
		return ErrUnconfirmed
	}
	return nil
}
