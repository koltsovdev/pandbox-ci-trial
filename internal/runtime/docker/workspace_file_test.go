package docker

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func TestReadWorkspaceFileUsesStrictBridgeErrors(t *testing.T) {
	for _, tc := range []struct {
		code string
		want error
	}{
		{"file_not_found", appRuntime.ErrFileNotFound},
		{"file_too_large", appRuntime.ErrFileTooLarge},
		{"file_changed", appRuntime.ErrFileChanged},
	} {
		t.Run(tc.code, func(t *testing.T) {
			r, engine, expected := sharedRecoveryRuntime(t, nil)
			expected.RuntimeIncarnation = "incarnation"
			engine.channelReply = func(request map[string]any) map[string]any {
				if request["type"] != "file.read.begin" || request["root"] != "/workspace" ||
					request["name"] != "repo/result.txt" || request["limit"] != float64(8) ||
					request["runtime_incarnation"] != expected.RuntimeIncarnation || request["read_error_codes"] != true {
					t.Errorf("unexpected strict file request: %v", request)
				}
				return map[string]any{"type": "error", "request_id": request["request_id"], "code": tc.code}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			if data, err := r.ReadWorkspaceFile(ctx, expected, "repo/result.txt", 8); len(data) != 0 || !errors.Is(err, tc.want) {
				t.Fatalf("strict workspace read = %q, %v; want %v", data, err, tc.want)
			}
		})
	}
}

func TestReadFileReportsChangedAttachment(t *testing.T) {
	r, engine, expected := sharedRecoveryRuntime(t, nil)
	engine.channelReply = func(request map[string]any) map[string]any {
		if request["read_error_codes"] != true {
			t.Error("attachment read did not request file error codes")
		}
		return map[string]any{"type": "error", "request_id": request["request_id"], "code": "file_changed"}
	}
	if _, err := r.ReadFile(t.Context(), expected, "/workspace/attachments/export-copy", 8); !errors.Is(err, appRuntime.ErrFileChanged) {
		t.Fatalf("changed attachment = %v", err)
	}
}

func TestReadWorkspaceFileNeverSendsRequestToReplacementIncarnation(t *testing.T) {
	r, engine, expected := sharedRecoveryRuntime(t, newIncarnation)
	expected.RuntimeIncarnation = "incarnation"
	var reads atomic.Int32
	engine.channelReply = func(request map[string]any) map[string]any {
		reads.Add(1)
		return request
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := r.ReadWorkspaceFile(ctx, expected, "repo/result.txt", 8); !errors.Is(err, appRuntime.ErrSandboxIdentityMismatch) {
		t.Fatalf("read from replacement incarnation = %v", err)
	}
	if n := reads.Load(); n != 0 {
		t.Fatalf("replacement incarnation received %d workspace requests", n)
	}
}
