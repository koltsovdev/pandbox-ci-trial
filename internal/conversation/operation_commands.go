package conversation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
)

// Operation command errors.
var (
	// ErrOperationInProgress: a cancel is open for the participant; the
	// refusal names it.
	ErrOperationInProgress = errors.New("an operation of the participant is in progress")
	// ErrTurnChanged: expected_turn_id is not the running turn.
	ErrTurnChanged = errors.New("the running turn is not the expected one")
	// ErrTurnNotCancelable: nothing names the running turn for an interrupt:
	// a turn the Claude CLI started on its own in a process that has run no
	// turn for a message of V1's.
	ErrTurnNotCancelable = errors.New("the running turn cannot be canceled alone")
	// ErrTurnUnknown: V1 cannot determine the running turn from what it
	// knows; repeating the request may not resolve it.
	ErrTurnUnknown = errors.New("the running turn is not known yet")
)

// OperationRequestInput is a cancel command (step 3).
type OperationRequestInput struct {
	OwnerID        string
	ConversationID string
	Role           Role
	Kind           string
	IdempotencyKey string
	// ExpectedTurnID (cancel): refuse unless this turn is the running one.
	ExpectedTurnID string
}

func (in *OperationRequestInput) normalize() error {
	in.ExpectedTurnID = strings.TrimSpace(in.ExpectedTurnID)
	switch {
	case in.OwnerID == "" || in.ConversationID == "" || !in.Role.Valid():
		return ErrInvalidInput
	case in.Kind != OperationCancel:
		return ErrInvalidInput
	case in.IdempotencyKey == "" || len(in.IdempotencyKey) > maxKeyLength:
		return ErrInvalidInput
	case len(in.ExpectedTurnID) > idLimit:
		return ErrInvalidInput
	}
	return nil
}

// operationFingerprint is the canonical fingerprint of an operation
// command: its kind, participant and requested arguments, never what V1
// binds at acceptance (the target, the time).
func operationFingerprint(in OperationRequestInput) string {
	h := sha256.New()
	for _, value := range []string{"operation", in.Kind, string(in.Role), in.ExpectedTurnID} {
		var size [8]byte
		for i, n := 0, len(value); i < 8; i, n = i+1, n>>8 {
			size[i] = byte(n)
		}
		h.Write(size[:])
		h.Write([]byte(value))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// RequestOperation accepts a cancel once: a repeat of its key
// answers the same operation in its current state, also after the
// conversation ended; a different request with the key is
// ErrIdempotencyConflict.
func (s *Service) RequestOperation(ctx context.Context, in OperationRequestInput) (Operation, error) {
	if err := in.normalize(); err != nil {
		return Operation{}, err
	}
	fingerprint := operationFingerprint(in)
	p, err := s.load(ctx, in.OwnerID, in.ConversationID)
	if err != nil {
		return Operation{}, err
	}
	if p.ServiceControlled {
		return Operation{}, ErrUnavailable
	}
	if p.Status.Terminal() {
		if o, found, err := s.replayStoredOperation(ctx, p, in.IdempotencyKey, fingerprint); err != nil || found {
			return o, err
		}
		return Operation{}, ErrStopped
	}
	r, err := s.liveRunner(p.ID)
	if err != nil {
		return Operation{}, err
	}
	var o Operation
	err = r.call(ctx, func() error {
		var requestErr error
		o, requestErr = r.requestOperation(in, fingerprint)
		return requestErr
	})
	return o, err
}

// replayStoredOperation answers a repeated key of an ended conversation.
// An orphan command (its accepting save never stored) is no operation.
func (s *Service) replayStoredOperation(ctx context.Context, p Conversation, key, fingerprint string) (Operation, bool, error) {
	if s.messagesRemoved(ctx, p, false) {
		return Operation{}, false, nil // removed with the message set
	}
	command, err := s.repository.CommandByKey(ctx, p.ID, key)
	switch {
	case errors.Is(err, ErrNotFound):
		return Operation{}, false, nil
	case err != nil && s.messagesRemoved(ctx, p, true):
		return Operation{}, false, nil
	case err != nil:
		return Operation{}, false, ErrUnconfirmed
	case command.Operation == nil || command.Operation.Fingerprint != fingerprint:
		return Operation{}, false, ErrIdempotencyConflict
	}
	return s.storedOperation(ctx, p, command.Operation.OperationID)
}

// storedOperation reads an operation of a stored conversation: open, not
// archived yet, or archived.
func (s *Service) storedOperation(ctx context.Context, p Conversation, id string) (Operation, bool, error) {
	if s.messagesRemoved(ctx, p, false) {
		return Operation{}, false, nil // removed with the message set
	}
	if o, found := p.operationView(id); found {
		return o, true, nil
	}
	o, err := s.repository.OperationOutcome(ctx, p.ID, id)
	switch {
	case errors.Is(err, ErrNotFound):
		return Operation{}, false, nil
	case err != nil && s.messagesRemoved(ctx, p, true):
		return Operation{}, false, nil
	case err != nil:
		return Operation{}, false, ErrUnconfirmed
	}
	return o, true, nil
}

// operationView finds an operation in the conversation document.
func (p Conversation) operationView(id string) (Operation, bool) {
	for _, list := range [][]Operation{p.Operations, p.FinishedOperations} {
		if index := slices.IndexFunc(list, func(o Operation) bool { return o.ID == id }); index >= 0 {
			return cloneOperations(list[index : index+1])[0], true
		}
	}
	return Operation{}, false
}

// requestOperation admits one operation on the runner: its command is
// stored first (the key's reservation), then the operation with its
// operation.state event in one save, which binds its target. A key is
// looked up before any check, so a repeat answers its operation.
func (r *runner) requestOperation(in OperationRequestInput, fingerprint string) (Operation, error) {
	if err := r.confirmMemory(); err != nil {
		return Operation{}, err
	}
	ctx, cancel := context.WithTimeout(r.ctx, saveTimeout)
	defer cancel()
	for attempt := 0; attempt < 2; attempt++ {
		if o, replayed, err := r.replayOperationKey(ctx, in.IdempotencyKey, fingerprint); replayed {
			return o, err
		}
		if err := r.operationAdmissible(in.Role, in.Kind, in.ExpectedTurnID); err != nil {
			return Operation{}, err
		}
		command := OperationCommand{ConversationID: r.conv.ID, OperationID: newMessageID(), Kind: in.Kind, Role: in.Role, ExpectedTurnID: in.ExpectedTurnID,
			IdempotencyKey: in.IdempotencyKey, Fingerprint: fingerprint, CreatedAt: r.now()}
		inserted, err := r.service.repository.InsertOperationCommand(ctx, command)
		if err != nil {
			return Operation{}, ErrUnconfirmed
		}
		if inserted {
			return r.acceptOperation(command)
		}
		// The key was reserved meanwhile (an attempt whose answer was
		// lost): the next round answers what it names.
	}
	return Operation{}, ErrUnconfirmed
}

// replayOperationKey answers a key that names something: its operation in
// its current state, ErrIdempotencyConflict for another request (a
// message's key too), or a command whose accepting save was never stored,
// accepted now with the checks and the target of now. replayed is false
// when the key names nothing yet.
func (r *runner) replayOperationKey(ctx context.Context, key, fingerprint string) (Operation, bool, error) {
	command, err := r.service.repository.CommandByKey(ctx, r.conv.ID, key)
	switch {
	case errors.Is(err, ErrNotFound):
		return Operation{}, false, nil
	case err != nil:
		return Operation{}, true, ErrUnconfirmed
	case command.Operation == nil || command.Operation.Fingerprint != fingerprint:
		return Operation{}, true, ErrIdempotencyConflict
	}
	if o, found := r.conv.operationView(command.Operation.OperationID); found {
		return o, true, nil
	}
	o, err := r.service.repository.OperationOutcome(ctx, r.conv.ID, command.Operation.OperationID)
	switch {
	case err == nil:
		return o, true, nil
	case !errors.Is(err, ErrNotFound):
		return Operation{}, true, ErrUnconfirmed
	}
	o, err = r.acceptOperation(*command.Operation)
	return o, true, err
}

// operationAdmissible applies the checks of a new operation.
func (r *runner) operationAdmissible(role Role, kind, expectedTurn string) error {
	a := r.conv.Participant(role)
	switch {
	case a == nil:
		return ErrInvalidInput
	case r.closing() || a.State == AgentStopped:
		return ErrStopped
	case r.conv.Status != StatusActive:
		return ErrUnavailable
	case r.backlogged.Load() || r.finishedCount() >= finishedAdmission:
		return ErrBacklog
	}
	for _, o := range r.conv.Operations {
		if o.Role == role && o.Kind == kind {
			return ErrOperationInProgress
		}
	}
	return r.cancelAdmissible(role, expectedTurn)
}

// finishedCount is the outcomes not archived yet: messages and operations
// share the bound of new admissions (finishedAdmission).
func (r *runner) finishedCount() int { return r.conv.finishedCount() }

func (c *Conversation) finishedCount() int { return len(c.Finished) + len(c.FinishedOperations) }

// acceptOperation saves an admitted operation with its target and its
// operation.state event; one that has nothing to act on finishes in the
// same save (noop). Its dispatch runs once that save is stored.
func (r *runner) acceptOperation(command OperationCommand) (Operation, error) {
	if err := r.operationAdmissible(command.Role, command.Kind, command.ExpectedTurnID); err != nil {
		return Operation{}, err
	}
	o := Operation{ConversationID: r.conv.ID, ID: command.OperationID, Kind: command.Kind, Role: command.Role, State: OperationRequested, RequestedAt: r.now()}
	r.bindCancel(&o)
	if o.Finished() {
		r.conv.FinishedOperations = append(r.conv.FinishedOperations, o)
	} else {
		r.conv.Operations = append(r.conv.Operations, o)
	}
	r.touch()
	r.record(EventOperationState, o.Role, operationEventData(o))
	role := o.Role
	r.afterSave(func() { r.dispatchOperations(role) })
	if err := r.save(); err != nil {
		if errors.Is(err, ErrConflict) {
			return Operation{}, err
		}
		return Operation{}, ErrUnconfirmed // a repeat with the key tells
	}
	return cloneOperations([]Operation{o})[0], nil
}

// operation is the open operation id, nil when none is.
func (r *runner) operation(id string) *Operation {
	for index := range r.conv.Operations {
		if r.conv.Operations[index].ID == id {
			return &r.conv.Operations[index]
		}
	}
	return nil
}

// operationEventData is the data of an operation.state event.
func operationEventData(o Operation) map[string]any {
	data := map[string]any{"operation_id": o.ID, "kind": o.Kind, "state": o.State, "state_reason": nil, "target_turn_id": nil}
	if o.StateReason != nil {
		data["state_reason"] = *o.StateReason
	}
	if o.TargetTurnID != nil {
		data["target_turn_id"] = *o.TargetTurnID
	}
	if o.MessageID != "" {
		data["message_id"] = o.MessageID
	}
	if o.Answer != nil {
		data["answer"] = o.Answer.Outcome
	}
	if o.TargetEnd != nil {
		data["target_end"] = map[string]any{"status": o.TargetEnd.Status, "native": o.TargetEnd.Native}
	}
	return data
}

// setOperationState moves an open operation to state, with its event; a
// final state moves it to FinishedOperations and lets the input it held go.
func (r *runner) setOperationState(id, state, reason string) {
	o := r.operation(id)
	if o == nil {
		return
	}
	o.State = state
	if reason != "" {
		o.StateReason = &reason
	}
	now := r.now()
	switch state {
	case OperationSent:
		o.SentAt = &now
	case OperationCompleted, OperationFailed, OperationUnknown, OperationNoop:
		o.CompletedAt = &now
	}
	r.dirty = true
	r.record(EventOperationState, o.Role, operationEventData(*o))
	if !o.Finished() {
		return
	}
	finished, role := *o, o.Role
	index := slices.IndexFunc(r.conv.Operations, func(open Operation) bool { return open.ID == id })
	r.conv.Operations = slices.Delete(r.conv.Operations, index, index+1)
	r.conv.FinishedOperations = append(r.conv.FinishedOperations, finished)
	// What it held goes now: the inbox, due notices, an unresolved write.
	r.pump(role)
	r.sendNotices(role)
	r.dispatchOperations(role)
}

// operationsOpen reports an open operation of role: the participant is
// busy (operation), and it is not stopped as idle.
func (r *runner) operationsOpen(role Role) bool {
	return slices.ContainsFunc(r.conv.Operations, func(o Operation) bool { return o.Role == role })
}

// dispatchOperations writes role's operations that may be written now: a
// requested cancel (dispatchCancel), or a sent one whose write this Manager
// held back (writeCancel).
func (r *runner) dispatchOperations(role Role) {
	live := r.live[role.index()]
	for _, o := range slices.Clone(r.conv.Operations) {
		switch {
		case o.Role != role || o.Kind != OperationCancel:
		case o.State == OperationRequested:
			r.dispatchCancel(o.ID)
		case o.State == OperationSent && live != nil && live.unwrittenOps[o.ID]:
			r.writeCancel(role, o.ID)
		}
	}
}

// settleOperations gives role's open operations of generation an outcome
// once that process ended: one never written is settled without it (its
// target ended with the process), one written settles by its evidence.
func (r *runner) settleOperations(role Role, generation int) {
	for _, o := range slices.Clone(r.conv.Operations) {
		if o.Role != role || o.Generation != generation {
			continue
		}
		if o.State == OperationRequested {
			r.setOperationState(o.ID, OperationNoop, "process_ended")
			continue
		}
		r.settleCancel(o.ID, true)
	}
}

// settleAllOperations ends every open operation of a stopping conversation.
func (r *runner) settleAllOperations() {
	for _, o := range slices.Clone(r.conv.Operations) {
		switch {
		case o.State == OperationRequested:
			r.setOperationState(o.ID, OperationNoop, "conversation_stopped")
		default:
			r.settleCancel(o.ID, true)
		}
	}
}
