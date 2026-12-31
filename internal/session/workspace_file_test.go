package session

import (
	"context"
	"errors"
	"testing"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type workspaceReaderRuntime struct {
	fakeRuntime
	read func(context.Context, appRuntime.Sandbox, string, int64) ([]byte, error)
}

func (r workspaceReaderRuntime) ReadWorkspaceFile(ctx context.Context, sandbox appRuntime.Sandbox, relative string, limit int64) ([]byte, error) {
	return r.read(ctx, sandbox, relative, limit)
}

func TestReadWorkspaceFileChecksOwnerLimitAndIncarnation(t *testing.T) {
	ctx := context.Background()
	record := Record{ID: "room", OwnerID: "owner", ContainerID: "container", RuntimeIncarnation: "old", Status: StateReady}
	repo := &sessionRepo{records: map[string]Record{record.ID: record}}
	calls := 0
	change, oversized := false, false
	rt := workspaceReaderRuntime{read: func(_ context.Context, identity appRuntime.Sandbox, relative string, limit int64) ([]byte, error) {
		calls++
		if identity.RuntimeIncarnation != "old" || identity.SessionID != "room" || identity.ContainerID != "container" || relative != "repo/result.pdf" || limit != 3 {
			t.Fatalf("unexpected scoped read: %+v %q %d", identity, relative, limit)
		}
		if change {
			replacement := record
			replacement.RuntimeIncarnation = "new"
			repo.records[record.ID] = replacement
		}
		if oversized {
			return []byte("abcd"), nil
		}
		return []byte("abc"), nil
	}}
	s, err := NewService(repo, &rt, passProvisioner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		owner, incarnation, path string
		want                     error
	}{
		{"other", "old", "repo/result.pdf", ErrNotFound},
		{"owner", "new", "repo/result.pdf", appRuntime.ErrSandboxIdentityMismatch},
		{"owner", "", "repo/result.pdf", appRuntime.ErrSandboxIdentityMismatch},
		{"owner", "old", "repo/../result.pdf", ErrInvalidInput},
		{"owner", "old", "/workspace/result.pdf", ErrInvalidInput},
		{"owner", "old", "repo//result.pdf", ErrInvalidInput},
	} {
		data, err := s.ReadWorkspaceFile(ctx, check.owner, record.ID, check.incarnation, check.path, 3)
		if !errors.Is(err, check.want) || len(data) != 0 {
			t.Fatalf("invalid scoped read returned %q, %v; want %v", data, err, check.want)
		}
	}
	if calls != 0 {
		t.Fatalf("invalid calls reached bridge %d times", calls)
	}
	for _, limit := range []int64{0, MaxUploadBytes + 1} {
		if data, err := s.ReadWorkspaceFile(ctx, "owner", record.ID, "old", "repo/result.pdf", limit); !errors.Is(err, ErrInvalidInput) || len(data) != 0 {
			t.Fatalf("invalid limit %d returned %d bytes, %v", limit, len(data), err)
		}
	}
	data, err := s.ReadWorkspaceFile(ctx, "owner", record.ID, "old", "repo/result.pdf", 3)
	if err != nil || string(data) != "abc" {
		t.Fatalf("at limit returned %q, %v", data, err)
	}
	oversized = true
	data, err = s.ReadWorkspaceFile(ctx, "owner", record.ID, "old", "repo/result.pdf", 3)
	if !errors.Is(err, appRuntime.ErrFileTooLarge) || len(data) != 0 {
		t.Fatalf("over limit returned %q, %v", data, err)
	}
	oversized, change = false, true
	data, err = s.ReadWorkspaceFile(ctx, "owner", record.ID, "old", "repo/result.pdf", 3)
	if !errors.Is(err, appRuntime.ErrSandboxIdentityMismatch) || len(data) != 0 {
		t.Fatalf("incarnation replaced during read returned %q, %v", data, err)
	}
}

func TestReadWorkspaceFileDistinguishesTemporaryAndPermanentUnavailability(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   State
		recovery *RecoveryLifecycle
		want     error
	}{
		{"close check", StateCheckingClose, nil, ErrInvalidInput},
		{"recovering", StateFailed, &RecoveryLifecycle{State: RecoveryRecovering}, ErrInvalidInput},
		{"recovery may begin", StateFailed, nil, ErrInvalidInput},
		{"recovery requires operator", StateFailed, &RecoveryLifecycle{State: RecoveryRequired}, ErrWorkspaceFileUnavailable},
		{"incompatible", StateIncompatible, nil, ErrWorkspaceFileUnavailable},
		{"deleted", StateDeleted, nil, appRuntime.ErrFileNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := Record{ID: "room", OwnerID: "owner", ContainerID: "container", RuntimeIncarnation: "old", Status: tc.status,
				Lifecycle: Lifecycle{Recovery: tc.recovery}}
			repo := &sessionRepo{records: map[string]Record{record.ID: record}}
			rt := workspaceReaderRuntime{read: func(context.Context, appRuntime.Sandbox, string, int64) ([]byte, error) {
				t.Fatal("unavailable workspace reached the bridge")
				return nil, nil
			}}
			s, err := NewService(repo, &rt, passProvisioner{}, fixedImages("image"))
			if err != nil {
				t.Fatal(err)
			}
			if tc.status == StateDeleted {
				if _, err := s.ReadFile(t.Context(), "owner", record.ID, "export-copy"); !errors.Is(err, ErrNotFound) {
					t.Fatalf("deleted attachment = %v", err)
				}
			}
			data, err := s.ReadWorkspaceFile(t.Context(), "owner", record.ID, "old", "repo/report.txt", 8)
			if len(data) != 0 || !errors.Is(err, tc.want) {
				t.Fatalf("unavailable workspace read = %q, %v; want %v", data, err, tc.want)
			}
		})
	}
}
