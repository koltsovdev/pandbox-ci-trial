package execution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const capacityMessage = "Selected model is at capacity. Please try a different model."
const continuationPrompt = "Continue the interrupted turn from the current conversation state. Check completed actions before proceeding; do not repeat actions that already succeeded."

var capacityDelays = [...]time.Duration{10 * time.Second, time.Minute, 5 * time.Minute, 10 * time.Minute}

// ProviderState belongs to one logical execution. Attempts are runtime process
// identities, never executions exposed to API clients. No prompt is retained here.
type ProviderState struct {
	EvidenceInvalid     bool              `bson:"evidence_invalid,omitempty" json:"-"`
	ProviderCode        string            `bson:"provider_code,omitempty" json:"provider_code,omitempty"`
	DiagnosticAttempt   int               `bson:"diagnostic_attempt" json:"diagnostic_attempt"`
	ReasonCode          ProviderReason    `bson:"reason_code,omitempty" json:"reason_code,omitempty"`
	DiagnosticMessage   string            `bson:"diagnostic_message,omitempty" json:"diagnostic_message,omitempty"`
	DiagnosticBytes     int               `bson:"diagnostic_bytes" json:"diagnostic_bytes"`
	DiagnosticTruncated bool              `bson:"diagnostic_truncated" json:"diagnostic_truncated"`
	ThreadID            string            `bson:"thread_id,omitempty" json:"thread_id,omitempty"`
	Attempt             int               `bson:"attempt" json:"attempt"`
	MaxRetries          int               `bson:"max_retries" json:"max_retries"`
	Phase               ProviderPhase     `bson:"phase" json:"phase"`
	NextAttemptAt       *time.Time        `bson:"next_attempt_at,omitempty" json:"next_attempt_at,omitempty"`
	Attempts            []ProviderAttempt `bson:"attempts" json:"-"`
}

type ProviderAttempt struct {
	ID           string `bson:"id"`
	Offset       uint64 `bson:"offset"`
	LatestCursor uint64 `bson:"latest_cursor"`
}

func initialProvider(r Record) *ProviderState {
	// Pair processes are long-lived app-server/stream-json sessions, not one
	// codex exec turn; capacity retries do not apply to them.
	if r.Agent == nil || r.Agent.Kind != codexAgentKind || r.Agent.Launcher == PairLauncher {
		return nil
	}
	return &ProviderState{MaxRetries: len(capacityDelays), Phase: providerPhaseStarted, Attempts: []ProviderAttempt{{ID: r.ID}}}
}
func cloneProvider(p *ProviderState) *ProviderState {
	c := *p
	c.Attempts = append([]ProviderAttempt(nil), p.Attempts...)
	return &c
}
func providerProcess(r Record) Record {
	a := r.Provider.Attempts[r.Provider.Attempt]
	r.ID = a.ID
	r.Provider = nil
	return r
}

// Runtime processes include provider attempts, whose identities are never
// exposed to clients: the sandbox observation names their logical execution.
// An ordinary process is its own execution; only an attempt ID needs the scan.
func (s *Service) logicalExecutionID(ctx context.Context, sessionID, processID string) (string, error) {
	if r, err := s.repository.ExecutionByID(ctx, processID); err == nil && r.SessionID == sessionID {
		return processID, nil
	} else if err != nil && !errors.Is(err, ErrNotFound) {
		return "", err
	}
	records, err := s.repository.ListIncompleteExecutions(ctx)
	if err != nil {
		return "", err
	}
	for _, r := range records {
		if r.SessionID == sessionID && r.Provider != nil && slices.ContainsFunc(r.Provider.Attempts, func(a ProviderAttempt) bool { return a.ID == processID }) {
			return r.ID, nil
		}
	}
	return processID, nil
}
func providerFingerprint(r Record) string {
	if r.Provider.Attempt == 0 {
		return r.SpecFingerprint
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:capacity:%d:%s", r.SpecFingerprint, r.Provider.Attempt, r.Provider.ThreadID)))
	return hex.EncodeToString(sum[:])
}
func providerAttemptID(r Record, attempt int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:capacity:%d", r.ID, attempt)))
	return hex.EncodeToString(sum[:16])
}

// Only the two confirmed complete messages authorize a retry. A protocol code
// is retained as evidence only; an undocumented 429/503 cannot grant recovery.
func capacityDiagnostic(message string) bool { return CodexCapacityDiagnostic(message) }

// CodexCapacityDiagnostic requires the confirmed provider capacity text.
func CodexCapacityDiagnostic(message string) bool {
	return message == capacityMessage || message == "Error running remote compact task: "+capacityMessage
}

func capacityDecision(p *ProviderState, now time.Time, deadline *time.Time) (ProviderReason, *time.Time) {
	if p.ThreadID == "" {
		return providerReasonRecoveryRequired, nil
	}
	return NextCodexCapacityRetry(p.Attempt, now, deadline)
}

// NextCodexCapacityRetry is shared by direct executions and managed turns.
// Its caller must already have confirmed the provider refusal and thread.
func NextCodexCapacityRetry(attempt int, now time.Time, deadline *time.Time) (ProviderReason, *time.Time) {
	if attempt < 0 || attempt >= len(capacityDelays) {
		return providerReasonCapacity, nil
	}
	next := now.Add(capacityDelays[attempt])
	if deadline != nil && !deadline.After(next) {
		return providerReasonDeadlineExceeded, nil
	}
	return providerReasonCapacity, &next
}

// providerLaunch is an attempt's argv and environment. A direct Codex command
// resumes through its native argv.
func providerLaunch(r Record) ([]string, map[string]string, error) {
	argv, env := r.Argv, environmentMap(r.Environment)
	if r.Provider.Attempt == 0 {
		return argv, env, nil
	}
	argv, err := resumeCodexArgv(argv, r.Provider.ThreadID)
	return argv, env, err
}

// Resume retains launch settings and replaces only the original task and thread.
// Unsupported command shapes fail closed instead of blindly rerunning a task.
func resumeCodexArgv(argv []string, thread string) ([]string, error) {
	if len(argv) < 4 || argv[0] != "codex" || argv[1] != "exec" {
		return nil, ErrInvalidInput
	}
	out := []string{"codex", "exec", "resume"}
	i := 2
	if argv[i] == "resume" {
		i++
	}
	sawJSON := false
	for ; i < len(argv); i++ {
		arg := argv[i]
		switch arg {
		case "--":
			if !sawJSON || i+2 != len(argv) {
				return nil, ErrInvalidInput
			}
			return append(out, thread, "--", continuationPrompt), nil
		case "--color":
			i++
		case "--skip-git-repo-check":
		case "--json":
			sawJSON = true
			out = append(out, arg)
		case "-c", "--config", "-m", "--model", "--output-schema", "-o", "--output-last-message", "--enable", "--disable", "--image", "-i":
			if i+1 >= len(argv) {
				return nil, ErrInvalidInput
			}
			out = append(out, arg, argv[i+1])
			i++
		default:
			if strings.HasPrefix(arg, "-") {
				return nil, ErrInvalidInput
			}
			// A preexisting thread is the only positional argument before --.
			if i == 0 || argv[2] != "resume" || !validProviderThread.MatchString(arg) {
				return nil, ErrInvalidInput
			}
		}
	}
	return nil, ErrInvalidInput
}
