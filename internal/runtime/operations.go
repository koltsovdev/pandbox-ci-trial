package runtime

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
)

const (
	AgentAcceptanceAccepted                 = "accepted"
	AgentAcceptanceRejectedBeforeAcceptance = "rejected_before_acceptance"
)

// AgentMessage is the common envelope used by the private runtime protocol.
// Payloads remain generic here; domain packages own their projections.
type AgentMessage struct {
	Type       string `json:"type"`
	RequestID  string `json:"request_id,omitempty"`
	Code       string `json:"code,omitempty"`
	Message    string `json:"message,omitempty"`
	Retryable  bool   `json:"retryable,omitempty"`
	Acceptance string `json:"acceptance,omitempty"`
}

type agentCommand struct {
	ID                 string     `json:"id"`
	Status             string     `json:"status"`
	OutputComplete     bool       `json:"output_complete"`
	ExitCode           *int       `json:"exit_code"`
	Failure            string     `json:"failure"`
	Reason             string     `json:"reason"`
	FinishedAt         *time.Time `json:"finished_at"`
	RuntimeIncarnation string     `json:"runtime_incarnation"`
	SupervisorPID      int        `json:"supervisor_pid"`
	PayloadPID         int        `json:"payload_pid"`
}

type ManagedExecution struct {
	ID                 string
	Status             string
	ExitCode           *int
	Failure            string
	Reason             string
	FinishedAt         *time.Time
	RuntimeIncarnation string
	SupervisorPID      int
	PayloadPID         int
}

// EnsureManagedExecution durably dispatches one caller-identified command. A
// transport timeout means unknown delivery and must be followed by Inspect;
// it never cancels the accepted process.
func EnsureManagedExecution(ctx context.Context, runtime AgentRuntime, sandbox Sandbox, id, fingerprint string, request RunRequest) (ManagedExecution, error) {
	if _, err := ProcessIdentity(ctx, runtime, sandbox); err != nil {
		return ManagedExecution{}, err
	}
	environment := map[string]string{}
	for _, entry := range request.Environment {
		key, value, ok := strings.Cut(entry, "=")
		if ok && key != "" {
			environment[key] = value
		}
	}
	message := map[string]any{"type": "execution.start", "output_scope": "operation", "request_id": NewRequestID("managed-start"), "runtime_incarnation": sandbox.RuntimeIncarnation, "execution_id": id, "spec_fingerprint": fingerprint, "argv": request.Argv, "working_dir": request.WorkingDir, "environment": environment}
	if request.ProcessMode == "initializer" {
		message["process_mode"] = "initializer"
	}
	if request.Timeout > 0 {
		message["timeout_seconds"] = int64((request.Timeout + time.Second - 1) / time.Second)
	}
	var response agentCommandResponse
	if err := CallAgent(ctx, runtime, sandbox, message, &response); err != nil {
		return ManagedExecution{ID: id, RuntimeIncarnation: sandbox.RuntimeIncarnation}, err
	}
	return ManagedExecution{ID: response.Execution.ID, Status: response.Execution.Status, ExitCode: response.Execution.ExitCode, Failure: response.Execution.Failure, Reason: response.Execution.Reason, FinishedAt: response.Execution.FinishedAt, RuntimeIncarnation: sandbox.RuntimeIncarnation, SupervisorPID: response.Execution.SupervisorPID, PayloadPID: response.Execution.PayloadPID}, nil
}

func InspectManagedExecution(ctx context.Context, runtime AgentRuntime, sandbox Sandbox, id string) (ManagedExecution, error) {
	var response agentCommandResponse
	message := map[string]any{"type": "execution.subscribe", "request_id": NewRequestID("managed-inspect"), "runtime_incarnation": sandbox.RuntimeIncarnation, "execution_id": id, "after_cursor": uint64(0)}
	if err := CallAgent(ctx, runtime, sandbox, message, &response); err != nil {
		return ManagedExecution{ID: id, RuntimeIncarnation: sandbox.RuntimeIncarnation}, err
	}
	return ManagedExecution{ID: response.Execution.ID, Status: response.Execution.Status, ExitCode: response.Execution.ExitCode, Failure: response.Execution.Failure, Reason: response.Execution.Reason, FinishedAt: response.Execution.FinishedAt, RuntimeIncarnation: sandbox.RuntimeIncarnation, SupervisorPID: response.Execution.SupervisorPID, PayloadPID: response.Execution.PayloadPID}, nil
}

type agentCommandResponse struct {
	AgentMessage
	Execution agentCommand `json:"execution"`
	Cursor    uint64       `json:"cursor"`
	Stream    string       `json:"stream"`
	Data      string       `json:"data"`
	Output    struct {
		Chunks     []agentCommandChunk `json:"chunks"`
		NextCursor uint64              `json:"next_cursor"`
		HasMore    bool                `json:"has_more"`
	} `json:"output"`
}

type agentCommandChunk struct {
	Cursor uint64 `json:"cursor"`
	Stream string `json:"stream"`
	Data   string `json:"data"`
}

func (r *agentCommandResponse) AgentEnvelope() AgentMessage { return r.AgentMessage }

// IsAgentReply distinguishes solicited replies from unsolicited runtime
// events. Live events intentionally omit request_id, so an empty outstanding
// request must never match another empty request_id.
func IsAgentReply(requestID string, message AgentMessage) bool {
	return requestID != "" && message.RequestID == requestID
}

// RunManaged executes a bounded internal command through the same durable agent
// lifecycle as public executions. It is used for provisioning and read-only
// close inspection; transport loss never causes an automatic second spawn.
func RunManaged(ctx context.Context, runtime AgentRuntime, sandbox Sandbox, request RunRequest) (RunResult, error) {
	return runManaged(ctx, runtime, sandbox, "", request)
}

// RunLifecycleManaged executes a controller-owned inspection after ordered
// admission has closed. The runtime accepts it only when operationID matches
// the durable admission owner, so public executions cannot bypass the gate.
func RunLifecycleManaged(ctx context.Context, runtime AgentRuntime, sandbox Sandbox, operationID string, request RunRequest) (RunResult, error) {
	if strings.TrimSpace(operationID) == "" {
		return RunResult{}, errors.New("lifecycle operation ID is required")
	}
	return runManaged(ctx, runtime, sandbox, operationID, request)
}

func runManaged(ctx context.Context, runtime AgentRuntime, sandbox Sandbox, admissionOperationID string, request RunRequest) (RunResult, error) {
	var stdout, stderr strings.Builder
	result, err := runManagedStream(ctx, runtime, sandbox, admissionOperationID, "", "", request, &stdout, &stderr, true)
	result.Stdout = []byte(stdout.String())
	result.Stderr = []byte(stderr.String())
	return result, err
}

// RunManagedStream runs an internal command without binding its lifetime to a
// Docker exec transport. Output is streamed from the agent's durable journal.
func RunManagedStream(ctx context.Context, runtime AgentRuntime, sandbox Sandbox, request RunRequest, stdout, stderr io.Writer) (RunResult, error) {
	return runManagedStream(ctx, runtime, sandbox, "", "", "", request, stdout, stderr, true)
}

// RunManagedStreamIdentified ensures and follows one stable durable execution.
// Repeating it with the same id and fingerprint observes the already accepted
// process instead of launching a second command.
func RunManagedStreamIdentified(ctx context.Context, runtime AgentRuntime, sandbox Sandbox, id, fingerprint string, request RunRequest, stdout, stderr io.Writer) (RunResult, error) {
	if strings.TrimSpace(id) == "" || strings.TrimSpace(fingerprint) == "" {
		return RunResult{}, errors.New("managed execution identity is required")
	}
	return runManagedStream(ctx, runtime, sandbox, "", id, fingerprint, request, stdout, stderr, true)
}

// ObserveManagedStreamIdentified ensures and follows a durable execution while
// treating caller cancellation as transport detach. The accepted execution is
// canceled only by its durable lifecycle owner, never merely because the
// observing backend is shutting down or losing authority.
func ObserveManagedStreamIdentified(ctx context.Context, runtime AgentRuntime, sandbox Sandbox, id, fingerprint string, request RunRequest, stdout, stderr io.Writer) (RunResult, error) {
	if strings.TrimSpace(id) == "" || strings.TrimSpace(fingerprint) == "" {
		return RunResult{}, errors.New("managed execution identity is required")
	}
	return runManagedStream(ctx, runtime, sandbox, "", id, fingerprint, request, stdout, stderr, false)
}

// CancelManagedExecution explicitly terminates a durable execution. It is a
// lifecycle mutation and must only be called after the durable owner has
// decided to cancel (for example when its persisted deadline expires).
func CancelManagedExecution(runtime AgentRuntime, sandbox Sandbox, id string) {
	if strings.TrimSpace(id) == "" {
		return
	}
	cancelManagedExecution(runtime, sandbox, id)
}

func runManagedStream(ctx context.Context, runtime AgentRuntime, sandbox Sandbox, admissionOperationID, stableID, stableFingerprint string, request RunRequest, stdout, stderr io.Writer, cancelOnContext bool) (resultValue RunResult, failure error) {
	var lastFailure error
	attempts := 0
	started := time.Now()
	defer func() {
		if failure != nil && lastFailure != nil && !errors.Is(failure, lastFailure) {
			failure = errors.Join(lastFailure, failure)
		}
		if failure != nil {
			var origin *diagnostics.OperationError
			op, reason := "managed_execution", "managed_execution_failed"
			attrs := []slog.Attr{}
			if errors.As(failure, &origin) {
				op, reason = origin.Operation, origin.Reason
				attrs = append(attrs, origin.Attrs...)
			}
			failure = diagnostics.At(op, reason, started, failure, append(attrs, slog.Int("runtime_attempts", attempts))...)
		}
	}()
	if _, err := ProcessIdentity(ctx, runtime, sandbox); err != nil {
		return RunResult{}, err
	}
	if request.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, request.Timeout+15*time.Second)
		defer cancel()
	}
	id := stableID
	if id == "" {
		id = NewRequestID("internal-execution")
	}
	payload := struct {
		Argv        []string `json:"argv"`
		WorkingDir  string   `json:"working_dir"`
		Environment []string `json:"environment"`
		Timeout     int64    `json:"timeout_ns"`
	}{request.Argv, request.WorkingDir, request.Environment, int64(request.Timeout)}
	encoded, _ := json.Marshal(payload)
	digest := sha256.Sum256(encoded)
	fingerprint := stableFingerprint
	if fingerprint == "" {
		fingerprint = hex.EncodeToString(digest[:])
	}
	environment := map[string]string{}
	for _, entry := range request.Environment {
		key, value, ok := strings.Cut(entry, "=")
		if ok && key != "" {
			environment[key] = value
		}
	}
	message := map[string]any{"type": "execution.start", "output_scope": "operation", "request_id": NewRequestID("internal-start"), "runtime_incarnation": sandbox.RuntimeIncarnation, "execution_id": id, "spec_fingerprint": fingerprint, "argv": request.Argv, "working_dir": request.WorkingDir, "environment": environment}
	if request.ProcessMode == "initializer" {
		message["process_mode"] = "initializer"
	}
	if admissionOperationID != "" {
		message["admission_operation_id"] = admissionOperationID
	}
	if request.Timeout > 0 {
		message["timeout_seconds"] = int64((request.Timeout + time.Second - 1) / time.Second)
	}
	var response agentCommandResponse
	for {
		attempts++
		err := CallAgent(ctx, runtime, sandbox, message, &response)
		if err == nil {
			lastFailure = nil
			break
		}
		lastFailure = err
		var agentErr *AgentError
		if errors.As(err, &agentErr) && !agentErr.Retryable {
			return RunResult{}, err
		}
		if !waitAgentRetry(ctx) {
			if cancelOnContext {
				cancelManagedExecution(runtime, sandbox, id)
			}
			return RunResult{}, ctx.Err()
		}
	}
	var cursor uint64
	result := RunResult{}
	for {
		if ctx.Err() != nil {
			if cancelOnContext {
				cancelManagedExecution(runtime, sandbox, id)
			}
			return RunResult{}, ctx.Err()
		}
		attempts++
		bridge, err := runtime.OpenAgent(ctx, sandbox)
		if err != nil {
			lastFailure = err
			if !waitAgentRetry(ctx) {
				if cancelOnContext {
					cancelManagedExecution(runtime, sandbox, id)
				}
				return RunResult{}, ctx.Err()
			}
			continue
		}
		lastFailure = nil
		requestID := NewRequestID("internal-output")
		if err := bridge.Send(ctx, map[string]any{"type": "execution.subscribe", "request_id": requestID, "runtime_incarnation": sandbox.RuntimeIncarnation, "execution_id": id, "after_cursor": cursor}); err != nil {
			lastFailure = diagnostics.At("execution_subscribe_send", "runtime_send_failed", time.Now(), err)
			bridge.Close()
			if !waitAgentRetry(ctx) {
				if cancelOnContext {
					cancelManagedExecution(runtime, sandbox, id)
				}
				return RunResult{}, ctx.Err()
			}
			continue
		}
		transportLost := false
		pending := map[uint64]agentCommandChunk{}
		pendingBytes := 0
		pendingTerminal := false
		for {
			response = agentCommandResponse{}
			if err := bridge.Receive(ctx, &response); err != nil {
				lastFailure = diagnostics.At("execution_subscribe_receive", "runtime_receive_failed", time.Now(), err)
				transportLost = true
				break
			}
			if response.Type == "error" && IsAgentReply(requestID, response.AgentMessage) {
				bridge.Close()
				return RunResult{}, &AgentError{Code: response.Code, Message: response.Message, Retryable: response.Retryable, Acceptance: response.Acceptance}
			}
			if IsAgentReply(requestID, response.AgentMessage) {
				result.Status = response.Execution.Status
				result.Reason = response.Execution.Reason
				for _, chunk := range response.Output.Chunks {
					if err := writeManagedChunk(chunk.Cursor, chunk.Stream, chunk.Data, &cursor, stdout, stderr); err != nil {
						bridge.Close()
						return RunResult{}, err
					}
				}
				if response.Execution.ExitCode != nil {
					result.ExitCode = *response.Execution.ExitCode
				}
				if response.Output.HasMore {
					if response.Output.NextCursor > cursor {
						cursor = response.Output.NextCursor
					}
					requestID = NewRequestID("internal-output")
					if err := bridge.Send(ctx, map[string]any{"type": "execution.subscribe", "request_id": requestID, "runtime_incarnation": sandbox.RuntimeIncarnation, "execution_id": id, "after_cursor": cursor}); err != nil {
						lastFailure = diagnostics.At("execution_subscribe_send", "runtime_send_failed", time.Now(), err)
						transportLost = true
						break
					}
					continue
				}
				cursors := make([]uint64, 0, len(pending))
				for pendingCursor := range pending {
					cursors = append(cursors, pendingCursor)
				}
				sort.Slice(cursors, func(i, j int) bool { return cursors[i] < cursors[j] })
				for _, pendingCursor := range cursors {
					chunk := pending[pendingCursor]
					if err := writeManagedChunk(chunk.Cursor, chunk.Stream, chunk.Data, &cursor, stdout, stderr); err != nil {
						bridge.Close()
						return RunResult{}, err
					}
				}
				clear(pending)
				pendingBytes = 0
				if pendingTerminal || (response.Execution.ID == id && terminalCommandState(response.Execution.Status) && response.Execution.OutputComplete) {
					bridge.Close()
					return managedCompletion(result)
				}
				requestID = ""
				continue
			}
			if response.Type == "execution.output" {
				if requestID != "" {
					decodedBytes := base64.StdEncoding.DecodedLen(len(response.Data))
					if len(pending) < 8192 && pendingBytes+decodedBytes <= 4<<20 {
						if _, exists := pending[response.Cursor]; !exists {
							pending[response.Cursor] = agentCommandChunk{Cursor: response.Cursor, Stream: response.Stream, Data: response.Data}
							pendingBytes += decodedBytes
						}
					} else {
						// Reconnect from the last contiguous cursor and use the durable
						// journal rather than retaining unbounded live output.
						transportLost = true
						break
					}
					continue
				}
				if err := writeManagedChunk(response.Cursor, response.Stream, response.Data, &cursor, stdout, stderr); err != nil {
					bridge.Close()
					return RunResult{}, err
				}
			}
			if response.Execution.ExitCode != nil {
				result.ExitCode = *response.Execution.ExitCode
			}
			result.Status = response.Execution.Status
			result.Reason = response.Execution.Reason
			if response.Execution.ID == id && terminalCommandState(response.Execution.Status) && response.Execution.OutputComplete {
				if requestID != "" {
					pendingTerminal = true
					continue
				}
				bridge.Close()
				return managedCompletion(result)
			}
		}
		bridge.Close()
		if transportLost && !waitAgentRetry(ctx) {
			if cancelOnContext {
				cancelManagedExecution(runtime, sandbox, id)
			}
			return RunResult{}, ctx.Err()
		}
	}
}

func waitAgentRetry(ctx context.Context) bool {
	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func writeManagedChunk(chunkCursor uint64, stream, encoded string, cursor *uint64, stdout, stderr io.Writer) error {
	if chunkCursor <= *cursor {
		return nil
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return err
	}
	// Only process output reaches the caller; V1 metadata streams (claude,
	// peer) advance the cursor without mixing into stdout.
	var writer io.Writer
	switch stream {
	case "stdout":
		writer = stdout
	case "stderr":
		writer = stderr
	}
	if writer != nil {
		if _, err := writer.Write(data); err != nil {
			return err
		}
	}
	*cursor = chunkCursor
	return nil
}

func cancelManagedExecution(runtime AgentRuntime, sandbox Sandbox, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var response agentCommandResponse
	_ = CallAgent(ctx, runtime, sandbox, map[string]any{"type": "execution.cancel", "request_id": NewRequestID("internal-cancel"), "runtime_incarnation": sandbox.RuntimeIncarnation, "execution_id": id}, &response)
	for ctx.Err() == nil && !terminalCommandState(response.Execution.Status) {
		if !waitAgentRetry(ctx) {
			return
		}
		response = agentCommandResponse{}
		_ = CallAgent(ctx, runtime, sandbox, map[string]any{"type": "execution.inspect", "request_id": NewRequestID("internal-cancel-wait"), "runtime_incarnation": sandbox.RuntimeIncarnation, "execution_id": id}, &response)
	}
}

func terminalCommandState(state string) bool {
	return state == "succeeded" || state == "failed" || state == "canceled" || state == "lost"
}

type AgentError struct {
	Code       string
	Message    string
	Retryable  bool
	Acceptance string
}

// DiagnosticCode exports only known protocol metadata, never response text.
func (e *AgentError) DiagnosticCode() string {
	switch e.Code {
	case "terminal_start_failed", "execution_start_failed", "runtime_stopping", "runtime_identity_mismatch", "runtime_incompatible", "invalid_authority", "stale_manager", "stale_generation", "stale_runtime", "stale_runtime_incarnation", "invalid_request", "unauthorized", "internal_error", "operation_not_succeeded", "execution_not_found", "admission_closed", "sandbox_busy", "execution_capacity", "runtime_error", "permission_denied", "timeout", "unsupported_operation", "frame_too_large", "diagnostics_page_too_small", "file_operation_failed":
		return e.Code
	default:
		return "unrecognized_runtime_error"
	}
}
func (e *AgentError) DiagnosticParameter() string { return "runtime_response" }

func managedCompletion(result RunResult) (RunResult, error) {
	// A canceled initializer can have a successful root receipt while required
	// descendants were stopped. Preserve that exit code, but do not let internal
	// zero-code consumers interpret cancellation/loss as successful preparation.
	if result.ExitCode == 0 && result.Status != "succeeded" {
		return result, &AgentError{Code: "operation_not_succeeded", Message: "managed operation ended as " + result.Status + ": " + result.Reason, Acceptance: AgentAcceptanceAccepted}
	}
	return result, nil
}

func (e *AgentError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return e.Code
}

func NewRequestID(prefix string) string {
	return prefix + "-" + strings.ToLower(rand.Text())
}

// CallAgent owns one finite logical attachment for a request/reply operation.
// Capable runtimes reuse their sandbox transport; closing the attachment never
// cancels accepted payload work.
// ErrAgentRequestNotSent marks a CallAgent error that happened before the
// request was sent (the runtime bridge did not open), so the runtime cannot
// have acted on it. Errors from Send onward may hide a request it received.
var ErrAgentRequestNotSent = errors.New("runtime agent request was not sent")

// requestNotSent keeps the cause's message and matches both it and
// ErrAgentRequestNotSent.
type requestNotSent struct{ err error }

func (e requestNotSent) Error() string   { return e.err.Error() }
func (e requestNotSent) Unwrap() []error { return []error{ErrAgentRequestNotSent, e.err} }

func CallAgent(ctx context.Context, runtime AgentRuntime, sandbox Sandbox, request any, response any) (failure error) {
	if ctx == nil {
		return errors.New("context is required")
	}
	ctx = ControlContext(ctx)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	started := time.Now()
	step := "runtime_bridge_open"
	if message, ok := request.(map[string]any); ok && message["type"] == "terminal.inspect" {
		diagnostics.CountTraffic("runtime_bridge_stats", "terminal_inspect_calls", 1)
	} else {
		diagnostics.CountTraffic("runtime_bridge_stats", "calls", 1)
	}
	defer func() {
		var origin *diagnostics.OperationError
		if failure != nil && !errors.As(failure, &origin) {
			failure = diagnostics.At(step, step+"_failed", started, failure)
		}
	}()
	bridge, err := runtime.OpenAgent(ctx, sandbox)
	if err != nil {
		return requestNotSent{err}
	}
	defer bridge.Close()
	step = "runtime_request_send"
	started = time.Now()
	if err := bridge.Send(ctx, request); err != nil {
		return err
	}
	step = "runtime_response_receive"
	started = time.Now()
	if err := bridge.Receive(ctx, response); err != nil {
		return err
	}
	if envelope, ok := response.(interface{ AgentEnvelope() AgentMessage }); ok {
		message := envelope.AgentEnvelope()
		if message.Type == "error" {
			step = "runtime_response_rejected"
			return &AgentError{Code: message.Code, Message: message.Message, Retryable: message.Retryable, Acceptance: message.Acceptance}
		}
	}
	return nil
}

func IsAgentError(err error, code string) bool {
	var target *AgentError
	return errors.As(err, &target) && target.Code == code
}
