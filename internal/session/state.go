package session

type State string

const (
	StateProvisioning  State = "provisioning"
	StateReady         State = "ready"
	StateRunning       State = "running"
	StateCheckingClose State = "checking_close"
	StateDeleting      State = "deleting"
	StateDeleted       State = "deleted"
	StateFailed        State = "failed"
	StateIncompatible  State = "incompatible"
)

func (s State) Valid() bool {
	switch s {
	case StateProvisioning, StateReady, StateRunning, StateCheckingClose, StateDeleting, StateDeleted, StateFailed, StateIncompatible:
		return true
	default:
		return false
	}
}

func CanTransition(from, to State) bool {
	if to == StateIncompatible {
		return from == StateReady || from == StateRunning || from == StateFailed || from == StateProvisioning
	}
	switch from {
	case StateIncompatible:
		return to == StateDeleting
	case StateProvisioning:
		return to == StateReady || to == StateFailed || to == StateDeleting
	case StateReady:
		return to == StateRunning || to == StateCheckingClose || to == StateFailed
	case StateRunning:
		return to == StateReady || to == StateCheckingClose || to == StateFailed
	case StateCheckingClose:
		return to == StateReady || to == StateRunning || to == StateDeleting || to == StateFailed
	case StateDeleting:
		return to == StateDeleted || to == StateFailed
	case StateFailed:
		return to == StateDeleting
	default:
		return false
	}
}
