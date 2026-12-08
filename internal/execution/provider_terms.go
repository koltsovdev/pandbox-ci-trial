package execution

import (
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
)

// ProviderPhase is the client-visible stage of one logical execution's
// capacity recovery (the OpenAPI ProviderExecutionState.phase enum).
type ProviderPhase string

const (
	providerPhaseStarted   ProviderPhase = "started"
	providerPhaseScheduled ProviderPhase = "scheduled"
	providerPhaseRecovered ProviderPhase = "recovered"
	providerPhaseExhausted ProviderPhase = "exhausted"
	providerPhaseCanceled  ProviderPhase = "canceled"
	// Runtime loss is not a cancellation; clients and provider events report it
	// with their own phase.
	providerPhaseLost ProviderPhase = "lost"
)

// ProviderReason is why a provider execution ended or waits. It is persisted
// as the execution reason, and provider_capacity also as the classified
// provider reason code.
type ProviderReason string

const (
	providerReasonCapacity               ProviderReason = "provider_capacity"
	providerReasonRecoveryRequired       ProviderReason = "recovery_required"
	providerReasonSessionClosed          ProviderReason = "session_closed"
	providerReasonStartRejected          ProviderReason = "start_rejected"
	providerReasonDeadlineExceeded       ProviderReason = "deadline_exceeded"
	providerReasonUserRequested          ProviderReason = "user_requested"
	providerReasonRuntimeLost            ProviderReason = "runtime_lost"
	providerReasonContainerStopped       ProviderReason = "container_stopped"
	providerReasonProcessFailed          ProviderReason = "process_failed"
	providerReasonCanceledBeforeDispatch ProviderReason = "canceled_before_dispatch"
)

const codexAgentKind = agents.Codex

const (
	// providerActivityRefreshTimeout bounds the Sandbox activity refresh after a
	// provider monitor ends.
	providerActivityRefreshTimeout = 10 * time.Second
	// providerResourceRefreshTimeout bounds a read's drain-metadata refresh.
	providerResourceRefreshTimeout = 2 * time.Second
)
