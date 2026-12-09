package session

import "testing"

func TestStateValid(t *testing.T) {
	tests := []struct {
		name  string
		state State
		want  bool
	}{
		{name: "provisioning", state: StateProvisioning, want: true},
		{name: "ready", state: StateReady, want: true},
		{name: "running", state: StateRunning, want: true},
		{name: "checking close", state: StateCheckingClose, want: true},
		{name: "deleting", state: StateDeleting, want: true},
		{name: "deleted", state: StateDeleted, want: true},
		{name: "failed", state: StateFailed, want: true},
		{name: "unknown", state: "unknown", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.state.Valid(); got != tt.want {
				t.Errorf("Valid() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCanTransition(t *testing.T) {
	tests := []struct {
		name string
		from State
		to   State
		want bool
	}{
		{name: "provisioning becomes ready", from: StateProvisioning, to: StateReady, want: true},
		{name: "provisioning fails", from: StateProvisioning, to: StateFailed, want: true},
		{name: "provisioning force delete", from: StateProvisioning, to: StateDeleting, want: true},
		{name: "ready starts process", from: StateReady, to: StateRunning, want: true},
		{name: "running becomes ready", from: StateRunning, to: StateReady, want: true},
		{name: "ready checks close", from: StateReady, to: StateCheckingClose, want: true},
		{name: "running checks close", from: StateRunning, to: StateCheckingClose, want: true},
		{name: "close canceled", from: StateCheckingClose, to: StateRunning, want: true},
		{name: "ready close check completed", from: StateCheckingClose, to: StateReady, want: true},
		{name: "close accepted", from: StateCheckingClose, to: StateDeleting, want: true},
		{name: "close recovery fails", from: StateCheckingClose, to: StateFailed, want: true},
		{name: "deletion completes", from: StateDeleting, to: StateDeleted, want: true},
		{name: "failed session cleans up", from: StateFailed, to: StateDeleting, want: true},
		{name: "deleted is terminal", from: StateDeleted, to: StateReady, want: false},
		{name: "cannot skip close check", from: StateRunning, to: StateDeleting, want: false},
		{name: "cannot revive failure", from: StateFailed, to: StateRunning, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CanTransition(tt.from, tt.to); got != tt.want {
				t.Errorf("CanTransition(%q, %q) = %v, want %v", tt.from, tt.to, got, tt.want)
			}
		})
	}
}
