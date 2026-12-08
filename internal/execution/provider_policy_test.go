package execution

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestCodexProviderProtocolClassification(t *testing.T) {
	for _, kind := range []string{"error", "turn.failed"} {
		for _, prefix := range []string{"", "Error running remote compact task: "} {
			event := map[string]any{"type": kind, "message": prefix + capacityMessage}
			if kind == "turn.failed" {
				event["error"] = map[string]string{"message": prefix + capacityMessage}
			}
			raw, _ := json.Marshal(event)
			raw = append(raw, '\n')
			p := &codexProviderParser{}
			count := 0
			emit := func(thread string, d *providerDiagnostic) error {
				if d != nil && capacityDiagnostic(d.message) {
					count++
				}
				return nil
			}
			for _, b := range raw {
				if err := p.feed([]byte{b}, false, emit); err != nil {
					t.Fatal(err)
				}
			}
			if count != 1 {
				t.Fatalf("%s %s: count=%d", kind, prefix, count)
			}
		}
	}
}
func TestCodexProviderRejectsNonProtocolCapacity(t *testing.T) {
	lines := []string{
		`{"type":"item.completed","item":{"type":"agent_message","text":"` + capacityMessage + `"}}`,
		`{"type":"item.completed","item":{"type":"command_execution","aggregated_output":"` + capacityMessage + `"}}`,
		`{"type":"user","message":"` + capacityMessage + `"}`,
		`{"type":"error","message":42}`, `{"type":"turn.failed","error":"bad"}`, `{"type":"error"`,
	}
	for _, line := range lines {
		count := 0
		err := parseCodexProviderLine(line, func(_ string, d *providerDiagnostic) error {
			if d != nil {
				count++
			}
			return nil
		})
		if err != nil || count != 0 {
			t.Fatal(line, count, err)
		}
	}
	for _, text := range []string{"quota exceeded", "usage limit reached", "authentication failed", "unknown model", "spawn EAGAIN", "OOM", "PID limit", "canceled", "429", "503", "quoted: " + capacityMessage, capacityMessage + " quota exceeded"} {
		if capacityDiagnostic(text) {
			t.Fatal(text)
		}
	}
}
func TestCapacityBudgetAndDeadline(t *testing.T) {
	now := time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC)
	p := &ProviderState{ThreadID: "thread"}
	for attempt, delay := range []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute, 10 * time.Minute} {
		p.Attempt = attempt
		reason, next := capacityDecision(p, now, nil)
		if reason != "provider_capacity" || next == nil || next.Sub(now) != delay {
			t.Fatal(attempt, reason, next)
		}
	}
	p.Attempt = 4
	reason, next := capacityDecision(p, now, nil)
	if reason != "provider_capacity" || next != nil {
		t.Fatal(reason, next)
	}
	p.Attempt = 0
	deadline := now.Add(10 * time.Second)
	reason, next = capacityDecision(p, now, &deadline)
	if reason != "deadline_exceeded" || next != nil {
		t.Fatal(reason, next)
	}
	p.ThreadID = ""
	reason, next = capacityDecision(p, now, nil)
	if reason != "recovery_required" || next != nil {
		t.Fatal(reason, next)
	}
}
func TestProviderDiagnosticBoundsAndSecrets(t *testing.T) {
	canary := "do-not-leak-this-value"
	input := "Authorization: Bearer secret\nhttps://user:password@example.test/?token=" + canary + "\nPRIVATE_REQUEST_TOKEN=" + canary + "\n" + strings.Repeat("猫", 1000)
	safe, truncated := cleanProviderDiagnostic(input, []string{"PRIVATE_REQUEST_TOKEN=" + canary})
	if !truncated || !utf8.ValidString(safe) || len(safe) > providerDiagnosticLimit || strings.Contains(safe, canary) || strings.Contains(safe, "user:password") || strings.Contains(safe, "Bearer secret") {
		t.Fatal(safe, truncated)
	}
}
func TestCodexProviderOversizedAndFinalLine(t *testing.T) {
	p := &codexProviderParser{}
	count := 0
	emit := func(_ string, d *providerDiagnostic) error {
		if d != nil {
			count++
		}
		return nil
	}
	_ = p.feed([]byte(strings.Repeat("x", providerLineLimit+1)+"\n"), false, emit)
	raw, _ := json.Marshal(map[string]string{"type": "error", "message": capacityMessage})
	_ = p.feed(raw, true, emit)
	if count != 1 || len(p.pending) != 0 {
		t.Fatal(count, len(p.pending))
	}
}
func TestResumeNeverReplaysTask(t *testing.T) {
	original := []string{"codex", "exec", "--json", "--color", "never", "--skip-git-repo-check", "-m", "gpt-6.1-sol", "-c", "model_reasoning_effort=high", "--", "Create a payment"}
	resumed, err := resumeCodexArgv(original, "same-thread")
	joined := strings.Join(resumed, " ")
	if err != nil || strings.Contains(joined, "Create a payment") || !strings.Contains(joined, "exec resume --json -m gpt-6.1-sol") || resumed[len(resumed)-1] != continuationPrompt || resumed[len(resumed)-3] != "same-thread" {
		t.Fatal(resumed, err)
	}
	if _, err = resumeCodexArgv([]string{"sh", "-c", "codex exec"}, "same-thread"); err == nil {
		t.Fatal("unknown launch shape accepted")
	}
}

func TestProviderForwardedMetadataDoesNotInventStatus(t *testing.T) {
	line := `{"type":"turn.failed","error":{"message":"sanitized provider failure","code":"remote_error","message_bytes":8192,"message_truncated":true}}`
	var got *providerDiagnostic
	if err := parseCodexProviderLine(line, func(_ string, d *providerDiagnostic) error { got = d; return nil }); err != nil {
		t.Fatal(err)
	}
	if got == nil || got.code != "remote_error" || got.bytes != 8192 || !got.truncated || capacityDiagnostic(got.message) {
		t.Fatal(got)
	}
}
