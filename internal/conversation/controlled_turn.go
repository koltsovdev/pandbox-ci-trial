package conversation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/session"
)

const TurnResultLimit = 256 << 10

var (
	ErrTurnBusy              = errors.New("previous turn is not released")
	ErrTurnDeadline          = errors.New("turn deadline elapsed")
	ErrTurnResultUnavailable = errors.New("turn result is unavailable")
)

// ControlledTurnRequest is dispatched by an authorized service on a dedicated
// conversation. Previous prevents a delayed request from replacing a newer turn.
type ControlledTurnRequest struct {
	Key          string    `json:"-"`
	Previous     string    `json:"previous,omitempty"`
	Prompt       string    `json:"prompt"`
	Instructions string    `json:"instructions"`
	WorkingDir   string    `json:"working_dir"`
	ResultPath   string    `json:"result_path"`
	Deadline     time.Time `json:"deadline_at"`
	Model        string    `json:"model"`
	Effort       string    `json:"effort"`
}

// ControlledTurn is saved with the inbox admission and survives the event
// retention window. Only the current turn can be collected.
type ControlledTurn struct {
	Key           string     `bson:"key" json:"key"`
	MessageID     string     `bson:"message_id" json:"message_id"`
	Incarnation   string     `bson:"incarnation" json:"-"`
	WorkingDir    string     `bson:"working_dir" json:"-"`
	ResultPath    string     `bson:"result_path" json:"-"`
	Instructions  string     `bson:"instructions" json:"-"`
	Deadline      time.Time  `bson:"deadline" json:"deadline_at"`
	Fingerprint   string     `bson:"fingerprint" json:"-"`
	State         string     `bson:"state" json:"state"`
	Reason        string     `bson:"reason,omitempty" json:"reason,omitempty"`
	NativeID      string     `bson:"native_id,omitempty" json:"native_conversation_id,omitempty"`
	NativeTurnID  string     `bson:"native_turn_id,omitempty" json:"native_turn_id,omitempty"`
	ExecutionID   string     `bson:"execution_id,omitempty" json:"execution_id,omitempty"`
	Generation    int        `bson:"generation,omitempty" json:"generation,omitempty"`
	StartedAt     *time.Time `bson:"started_at,omitempty" json:"started_at,omitempty"`
	Outcome       *LastTurn  `bson:"outcome,omitempty" json:"outcome,omitempty"`
	StopRequested bool       `bson:"stop_requested,omitempty" json:"stop_requested,omitempty"`
	Drained       bool       `bson:"drained" json:"drained"`
	Released      bool       `bson:"released" json:"released"`
}

func (turn *ControlledTurn) clone() *ControlledTurn {
	if turn == nil {
		return nil
	}
	copy := *turn
	copy.StartedAt, copy.Outcome = cloneTime(turn.StartedAt), turn.Outcome.clone()
	return &copy
}

func (turn *ControlledTurn) finished() bool {
	return turn.State != "queued" && turn.State != "running"
}

func ValidControlledTurnKey(key string) bool {
	_, err := hex.DecodeString(key)
	return len(key) == 64 && key == strings.ToLower(key) && err == nil
}

func (in *ControlledTurnRequest) normalize() error {
	in.Deadline = in.Deadline.UTC().Truncate(time.Millisecond)
	if !ValidControlledTurnKey(in.Key) || in.Previous != "" && !ValidControlledTurnKey(in.Previous) ||
		in.Key == in.Previous || in.Deadline.IsZero() || strings.TrimSpace(in.Instructions) == "" ||
		len(in.Instructions) > 32<<10 || strings.ContainsRune(in.Instructions, 0) ||
		!session.ValidWorkspaceFilePath(in.ResultPath) ||
		!strings.HasSuffix(in.ResultPath, "-"+in.Key+".json") {
		return ErrInvalidInput
	}
	const root = "/workspace/repo"
	if in.WorkingDir != root {
		relative, ok := strings.CutPrefix(in.WorkingDir, root+"/")
		if !ok || !session.ValidWorkspaceFilePath(relative) {
			return ErrInvalidInput
		}
	}
	return nil
}

func (s *Service) StartControlledTurn(ctx context.Context, owner, id string, in ControlledTurnRequest) (ControlledTurn, error) {
	if err := in.normalize(); err != nil {
		return ControlledTurn{}, err
	}
	request := SendRequest{OwnerID: owner, ConversationID: id, IdempotencyKey: "controlled:" + in.Key, To: Primary, Text: in.Prompt}
	if err := request.normalize(); err != nil {
		return ControlledTurn{}, err
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return ControlledTurn{}, err
	}
	sum := sha256.Sum256(raw)
	fingerprint := hex.EncodeToString(sum[:])
	p, err := s.loadStoredConversation(ctx, owner, id)
	if err != nil {
		return ControlledTurn{}, err
	}
	if !p.ServiceControlled {
		return ControlledTurn{}, ErrNotFound
	}
	if current := p.ControlledTurn; current != nil && current.Key == in.Key {
		if current.Fingerprint != "" && current.Fingerprint != fingerprint {
			return ControlledTurn{}, ErrIdempotencyConflict
		}
		return *current.clone(), nil
	}
	if p.Status.Terminal() {
		return ControlledTurn{}, ErrStopped
	}
	r, err := s.liveRunner(id)
	if err != nil {
		return ControlledTurn{}, err
	}
	var result ControlledTurn
	err = r.call(ctx, func() error {
		if err := r.confirmMemory(); err != nil {
			return err
		}
		previous := r.conv.ControlledTurn
		if previous != nil && previous.Key == in.Key {
			if previous.Fingerprint != "" && previous.Fingerprint != fingerprint {
				return ErrIdempotencyConflict
			}
			result = *previous.clone()
			return nil
		}
		if (previous == nil && in.Previous != "") || (previous != nil && (!previous.Released || previous.Key != in.Previous)) {
			return ErrTurnBusy
		}
		if !r.now().Before(in.Deadline) || in.Deadline.After(r.now().Add(24*time.Hour)) {
			return ErrTurnDeadline
		}
		if r.conv.Status == StatusProvisioning {
			return ErrTurnBusy
		}
		if r.closing() || r.conv.Status != StatusActive {
			return ErrUnavailable
		}
		a := r.conv.Participant(Primary)
		selection := a.Spec.selection()
		selection.Model, selection.Effort = in.Model, in.Effort
		if err := selection.Offered(); err != nil {
			return err
		}
		if a.ResumeFailed || a.State == AgentUnavailable || previous != nil && previous.NativeID != "" && (!a.ConversationStarted || a.ConversationID != previous.NativeID) {
			return ErrUnavailable
		}
		sandbox, err := s.sandboxes.Get(ctx, owner, r.conv.SessionID)
		if err != nil {
			return err
		}
		// The previous operation is released. Its old incarnation still
		// fences its own file, while this operation can resume the same
		// native conversation in the currently ready workspace.
		if !sandbox.IsReadyForWork() || sandbox.RuntimeIncarnation == "" {
			return ErrTurnResultUnavailable
		}
		_, err = r.sendWithAdmission(request, fingerprint, func(payload MessagePayload) (Message, error) {
			return r.admitWith(payload, func() {
				if a.Spec.Model != in.Model || a.Spec.Effort != in.Effort {
					a.Spec.Model, a.Spec.Effort = in.Model, in.Effort
				}
				r.conv.ControlledTurn = &ControlledTurn{Key: in.Key, MessageID: payload.MessageID,
					Incarnation: sandbox.RuntimeIncarnation, WorkingDir: in.WorkingDir, ResultPath: in.ResultPath,
					Deadline: in.Deadline, Instructions: in.Instructions, Fingerprint: fingerprint, State: "queued",
					NativeID: a.ConversationID}
			})
		})
		if err == nil {
			result = *r.confirmed.ControlledTurn.clone()
		}
		return err
	})
	return result, err
}

func (s *Service) ControlledTurn(ctx context.Context, owner, id, key string) (ControlledTurn, error) {
	p, err := s.loadStoredConversation(ctx, owner, id)
	if err != nil {
		return ControlledTurn{}, err
	}
	turn := p.ControlledTurn
	if !p.ServiceControlled || turn == nil || turn.Key != key {
		return ControlledTurn{}, ErrNotFound
	}
	return *turn.clone(), nil
}

type StopControlledTurnRequest struct {
	Previous string    `json:"previous,omitempty"`
	Deadline time.Time `json:"deadline_at"`
}

// StopControlledTurn seals an uncertain admission without dispatching it.
// A request racing that stop either left an owned turn or sees the sealed key.
func (s *Service) StopControlledTurn(ctx context.Context, owner, id, key string, in StopControlledTurnRequest) (ControlledTurn, error) {
	if !ValidControlledTurnKey(key) || in.Previous != "" && !ValidControlledTurnKey(in.Previous) || key == in.Previous || in.Deadline.IsZero() {
		return ControlledTurn{}, ErrInvalidInput
	}
	in.Deadline = in.Deadline.UTC().Truncate(time.Millisecond)
	p, err := s.loadStoredConversation(ctx, owner, id)
	if err != nil {
		return ControlledTurn{}, err
	}
	if !p.ServiceControlled {
		return ControlledTurn{}, ErrNotFound
	}
	if p.Status.Terminal() {
		return ControlledTurn{}, ErrStopped
	}
	var turn ControlledTurn
	if current := p.ControlledTurn; current != nil && current.Key == key {
		if !current.Deadline.Equal(in.Deadline) {
			return ControlledTurn{}, ErrIdempotencyConflict
		}
		return s.changeControlledTurn(ctx, owner, id, key, false)
	}
	r, err := s.liveRunner(id)
	if err != nil {
		return ControlledTurn{}, err
	}
	err = r.call(ctx, func() error {
		if r.conv.OwnerID != owner || !r.conv.ServiceControlled {
			return ErrNotFound
		}
		if err := r.confirmMemory(); err != nil {
			return err
		}
		current := r.conv.ControlledTurn
		if current != nil && current.Key == key {
			if !current.Deadline.Equal(in.Deadline) {
				return ErrIdempotencyConflict
			}
			current.StopRequested = true
		} else {
			if (current == nil && in.Previous != "") || (current != nil && (!current.Released || current.Key != in.Previous)) {
				return ErrTurnBusy
			}
			r.conv.ControlledTurn = &ControlledTurn{Key: key, MessageID: key, Deadline: in.Deadline.UTC().Truncate(time.Millisecond),
				State: "interrupted", Reason: "controlled_turn_stopped", StopRequested: true, Drained: true}
			if current != nil {
				r.conv.ControlledTurn.Incarnation = current.Incarnation
				r.conv.ControlledTurn.NativeID = current.NativeID
			}
		}
		r.dirty = true
		if err := r.save(); err != nil {
			return err
		}
		r.controlledTick()
		turn = *r.confirmed.ControlledTurn.clone()
		return nil
	})
	return turn, err
}

func (s *Service) ReleaseControlledTurn(ctx context.Context, owner, id, key string) (ControlledTurn, error) {
	return s.changeControlledTurn(ctx, owner, id, key, true)
}

func (s *Service) changeControlledTurn(ctx context.Context, owner, id, key string, release bool) (ControlledTurn, error) {
	p, err := s.loadStoredConversation(ctx, owner, id)
	if err != nil {
		return ControlledTurn{}, err
	}
	if !p.ServiceControlled || p.ControlledTurn == nil || p.ControlledTurn.Key != key {
		return ControlledTurn{}, ErrNotFound
	}
	turn := *p.ControlledTurn.clone()
	if turn.Released || (!release && turn.Drained) {
		return turn, nil
	}
	if p.Status.Terminal() {
		return ControlledTurn{}, ErrStopped
	}
	r, err := s.liveRunner(id)
	if err != nil {
		return ControlledTurn{}, err
	}
	err = r.call(ctx, func() error {
		if err := r.confirmMemory(); err != nil {
			return err
		}
		current := r.conv.ControlledTurn
		if current == nil || current.Key != key {
			return ErrNotFound
		}
		if release {
			if !current.Drained {
				return ErrTurnBusy
			}
			current.Released, current.Instructions = true, ""
		} else {
			current.StopRequested = true
		}
		r.dirty = true
		if err := r.save(); err != nil {
			return err
		}
		r.controlledTick()
		turn = *r.confirmed.ControlledTurn.clone()
		return nil
	})
	return turn, err
}

func (s *Service) ControlledTurnResult(ctx context.Context, owner, id, key string) ([]byte, error) {
	p, err := s.Get(ctx, owner, id)
	if err != nil {
		return nil, err
	}
	if !p.ServiceControlled {
		return nil, ErrNotFound
	}
	r, err := s.liveRunner(id)
	if err != nil {
		return nil, err
	}
	reader, ok := s.sandboxes.(chatFileReader)
	if !ok {
		return nil, ErrTurnResultUnavailable
	}
	var result []byte
	err = r.call(ctx, func() error {
		if err := r.confirmMemory(); err != nil {
			return err
		}
		turn := r.confirmed.ControlledTurn
		if turn == nil || turn.Key != key {
			return ErrNotFound
		}
		if r.closing() || turn.Released || !turn.Drained || !turn.finished() {
			return ErrTurnBusy
		}
		if !r.now().Before(turn.Deadline) {
			return ErrTurnDeadline
		}
		if turn.State != "completed" || turn.ExecutionID == "" || turn.NativeTurnID == "" ||
			turn.Outcome == nil || turn.Outcome.Status != "completed" || turn.Outcome.OutputGap ||
			turn.Outcome.TurnID != turn.NativeTurnID || turn.Outcome.Generation != turn.Generation ||
			turn.Generation != r.confirmed.Participant(Primary).Generation {
			return ErrTurnResultUnavailable
		}
		readCtx, cancel := context.WithDeadline(ctx, minDeadline(turn.Deadline, r.now().Add(10*time.Second)))
		defer cancel()
		ex, err := s.executions.Lookup(readCtx, owner, turn.ExecutionID)
		if errors.Is(err, execution.ErrNotFound) {
			return ErrTurnResultUnavailable
		}
		if err != nil {
			return err
		}
		if ex.SessionID != p.SessionID || ex.RuntimeIncarnation != turn.Incarnation ||
			!ex.Status.Terminal() || ex.ResourceState != "drained" || !ex.OutputComplete || ex.OutputIncomplete ||
			ex.DeadlineAt == nil || !ex.DeadlineAt.Equal(turn.Deadline) {
			return ErrTurnResultUnavailable
		}
		contents, err := reader.ReadWorkspaceFile(readCtx, owner, p.SessionID, turn.Incarnation, turn.ResultPath, TurnResultLimit)
		if err != nil {
			return err
		}
		if !r.now().Before(turn.Deadline) {
			return ErrTurnDeadline
		}
		result = contents
		return nil
	})
	return result, err
}

func minDeadline(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (r *runner) controlledStarted(a *Participant, message, nativeTurn string) {
	turn := r.conv.ControlledTurn
	if turn == nil || turn.finished() || turn.MessageID != message || nativeTurn == "" || !a.ConversationStarted {
		return
	}
	if turn.StartedAt == nil {
		now := r.now()
		if a.TurnStartedAt != nil && a.TurnID == nativeTurn {
			now = *a.TurnStartedAt
		}
		turn.StartedAt = &now
	}
	turn.State, turn.NativeID, turn.NativeTurnID = "running", a.ConversationID, nativeTurn
	turn.Generation, turn.ExecutionID = a.Generation, a.ExecutionID
	r.dirty = true
	if a.LastTurn != nil && a.LastTurn.Generation == a.Generation && a.LastTurn.TurnID == nativeTurn {
		r.controlledEnded(a.LastTurn)
	}
}

func (r *runner) controlledEnded(outcome *LastTurn) {
	turn := r.conv.ControlledTurn
	if turn == nil || turn.finished() || turn.NativeTurnID == "" || turn.NativeTurnID != outcome.TurnID || turn.Generation != outcome.Generation {
		return
	}
	turn.State, turn.Reason, turn.Outcome = outcome.Status, outcome.Reason, outcome.clone()
	r.dirty = true
	r.afterSave(r.controlledTick)
}

func (r *runner) controlledInputEnded(id, state, reason string) {
	turn := r.conv.ControlledTurn
	if turn == nil || turn.finished() || turn.MessageID != id || state == MessageDelivered || turn.State == "running" {
		return
	}
	turn.State, turn.Reason = "failed", reason
	r.dirty = true
	r.afterSave(r.controlledTick)
}

// An ambiguous provider exit never launches another process for this turn.
func (r *runner) controlledProcessFailed(reason string) {
	turn := r.conv.ControlledTurn
	if turn == nil || turn.finished() {
		return
	}
	turn.State, turn.Reason = "interrupted", reason
	r.dirty = true
	r.afterSave(r.controlledTick)
}

func (r *runner) controlledTick() {
	turn := r.conv.ControlledTurn
	if turn == nil || r.fenced || r.closing() || r.unconfirmedMemory() || turn.Drained {
		return
	}
	expired := !r.now().Before(turn.Deadline)
	if !turn.finished() && !turn.StopRequested && !expired {
		return
	}
	if entry := r.entry(turn.MessageID); entry != nil && entry.State == MessageAccepted {
		r.failEntry(entry.ID, MessageCanceled, "controlled_turn_stopped")
	}
	a := r.conv.Participant(Primary)
	if !r.endAgent(Primary, AgentIdle, "controlled_turn_ended") || len(a.Retiring) != 0 || len(a.StartArgv) != 0 || r.halfStarts[Primary.index()] {
		return
	}
	if !turn.finished() {
		turn.State, turn.Reason = "interrupted", "controlled_turn_stopped"
		if expired {
			turn.Reason = "deadline"
		}
	}
	turn.Drained = true
	r.dirty = true
	r.save()
}

func (r *runner) controlledStartBlocked() bool {
	if !r.conv.ServiceControlled {
		return false
	}
	turn := r.conv.ControlledTurn
	return turn == nil || turn.State != "queued" || turn.StopRequested || !r.now().Before(turn.Deadline)
}
