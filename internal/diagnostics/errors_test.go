package diagnostics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestOperationErrorsPreserveCausesAndBoundMetadata(t *testing.T) {
	cause := &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED}
	first := At("docker_exec_create", "exec_create_failed", time.Now(), fmt.Errorf("PRIVATE_CANARY: %w", cause), slog.Int("docker_http_status", 409))
	second := At("docker_container_inspect", "container_inspect_failed", time.Now(), context.DeadlineExceeded)
	joined := fmt.Errorf("PRIVATE_CANARY: %w", errors.Join(first, second))
	var actual *os.SyscallError
	if !errors.Is(joined, syscall.ECONNREFUSED) || !errors.Is(joined, context.DeadlineExceeded) || !errors.As(joined, &actual) || actual != cause {
		t.Fatal("cause identity lost")
	}
	fields := fmt.Sprint(ErrorAttrs(joined))
	for _, want := range []string{"docker_exec_create", "docker_container_inspect", "409", fmt.Sprint("errno=", int(syscall.ECONNREFUSED)), "connect"} {
		if !strings.Contains(fields, want) {
			t.Fatalf("missing %s", want)
		}
	}
	if strings.Contains(fields, "PRIVATE_CANARY") {
		t.Fatal("exception text exported")
	}
	if At("x", "y", time.Now(), nil) != nil {
		t.Fatal("nil error wrapped")
	}
}
func TestOperationSignatureIgnoresDurationsAndAttemptIdentifiers(t *testing.T) {
	build := func(start time.Time, id string) error {
		return At("authority_claim_receive", "authority_receive_failed", start, io.EOF, slog.String("runtime_request_id", id), slog.String("exec_id", id), slog.Int("attempt", len(id)), slog.Time("next_attempt_at", start))
	}
	first := build(time.Now().Add(-time.Second), "request-1")
	next := build(time.Now(), "request-2")
	if ErrorSignature(first) != ErrorSignature(next) {
		t.Fatal("repeated failure fragmented by elapsed time or request ID")
	}
	changed := At("authority_claim_send", "authority_send_failed", time.Now(), io.EOF)
	if ErrorSignature(first) == ErrorSignature(changed) {
		t.Fatal("different boundaries coalesced")
	}
}

func TestCauseChainBoundsAndRedactsPackedFields(t *testing.T) {
	var failures []error
	for range maxCauseRows {
		failures = append(failures, At("docker_exec_create", "exec_create_failed", time.Now(), io.EOF,
			slog.String("authorization", "PRIVATE_CANARY"),
			slog.Group("request", slog.String("api_token", "PRIVATE_CANARY")),
			slog.String("description", strings.Repeat("<", 600))))
	}
	attrs := ErrorAttrs(errors.Join(failures...))
	var packed string
	for _, attr := range attrs {
		if strings.HasPrefix(attr.Key, "cause_") && attr.Key != "cause_code" && attr.Key != CauseChainField {
			t.Fatalf("unexpected cause field %q", attr.Key)
		}
		if attr.Key == CauseChainField {
			packed = attr.Value.String()
		}
	}
	var chain struct {
		Causes    []map[string]any
		Truncated bool
	}
	if err := json.Unmarshal([]byte(packed), &chain); err != nil {
		t.Fatal(err)
	}
	if len(packed) > CauseChainMaxBytes || len(chain.Causes) != maxCauseRows || !chain.Truncated ||
		strings.Contains(packed, "PRIVATE_CANARY") || chain.Causes[0]["error_type"] != "*errors.errorString" ||
		chain.Causes[0]["cause_code"] != "eof" {
		t.Fatalf("invalid packed cause chain (%d bytes): %s", len(packed), packed)
	}
}

func TestCauseChainKeepsSecondaryDetailsWhileItFits(t *testing.T) {
	detail := strings.Repeat("a", 700)
	secondary := At("inspect", "inspect_failed", time.Now(), io.EOF, slog.String("description", detail))
	for _, attr := range ErrorAttrs(errors.Join(io.ErrUnexpectedEOF, secondary)) {
		if attr.Key != CauseChainField {
			continue
		}
		var chain causeChain
		if err := json.Unmarshal([]byte(attr.Value.String()), &chain); err != nil {
			t.Fatal(err)
		}
		if chain.Truncated || len(chain.Causes) != 3 || chain.Causes[1]["description"] != detail {
			t.Fatalf("secondary detail was trimmed from a chain that fits: %s", attr.Value.String())
		}
		return
	}
	t.Fatal("missing packed cause chain")
}

func TestCauseChainTrimsDeepestDetailsFirst(t *testing.T) {
	detail := strings.Repeat("a", CauseChainMaxBytes/2)
	causes := [][]slog.Attr{
		{slog.String("failure_operation", "first"), slog.String("description", detail)},
		{slog.String("failure_operation", "second"), slog.String("description", detail)},
	}
	packed := encodeCauseChain(causes, false)
	var chain causeChain
	if err := json.Unmarshal([]byte(packed), &chain); err != nil {
		t.Fatal(err)
	}
	if len(packed) > CauseChainMaxBytes || !chain.Truncated || len(chain.Causes) != 2 ||
		chain.Causes[0]["description"] != detail || chain.Causes[1]["description"] != nil ||
		chain.Causes[1]["failure_operation"] != "second" {
		t.Fatalf("unexpected trimming of the packed chain (%d bytes)", len(packed))
	}
}
