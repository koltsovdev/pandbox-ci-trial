package diagnostics

import (
	"context"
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
