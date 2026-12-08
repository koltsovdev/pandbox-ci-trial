package runtime

// RuntimeIncompatibility is positive evidence from owned Docker labels or an
// authenticated handshake. Transport/permission errors never produce it.
type RuntimeIncompatibility struct {
	ReasonCode  string `json:"reason_code" bson:"reason_code"`
	Protocol    string `json:"protocol" bson:"protocol"`
	Contract    string `json:"contract" bson:"contract"`
	Requirement string `json:"requirement" bson:"requirement"`
}

func (e *RuntimeIncompatibility) Error() string { return "runtime incompatible: " + e.ReasonCode }
func (e *RuntimeIncompatibility) Unwrap() error { return ErrUnsupportedRuntime }

type CompatibilityState string

const (
	CompatibilityCompatible  CompatibilityState = "compatible"
	CompatibilityUnsupported CompatibilityState = "unsupported"
	CompatibilityUnknown     CompatibilityState = "unknown"
)

type CompatibilityObservation struct {
	State           CompatibilityState
	Incompatibility *RuntimeIncompatibility
	Cause           error
}

// Observation errors never authorize a lifecycle mutation.
func ObserveRuntimeCompatibility(role, protocol, contract string, inspectErr error) CompatibilityObservation {
	if inspectErr != nil {
		return CompatibilityObservation{State: CompatibilityUnknown, Cause: inspectErr}
	}
	reason := ""
	switch {
	case protocol == "" || contract == "":
		reason = "runtime_contract_missing"
	case protocol != AgentProtocolV1:
		reason = "unsupported_protocol"
	case contract != ContractDigestForRole(role):
		reason = "unsupported_contract"
	}
	if reason == "" {
		return CompatibilityObservation{State: CompatibilityCompatible}
	}
	return CompatibilityObservation{State: CompatibilityUnsupported, Incompatibility: &RuntimeIncompatibility{ReasonCode: reason, Protocol: protocol, Contract: contract, Requirement: ContractDigestForRole(role)}}
}
func RuntimeCompatibility(protocol, contract string) *RuntimeIncompatibility {
	return ObserveRuntimeCompatibility(RoleWorkspace, protocol, contract, nil).Incompatibility
}
func ContractIncompatibility(identity AgentIdentity) *RuntimeIncompatibility {
	if rejected := ObserveRuntimeCompatibility(identity.Role, identity.Protocol, identity.Contract, nil).Incompatibility; rejected != nil {
		return rejected
	}
	return &RuntimeIncompatibility{ReasonCode: "runtime_capabilities_incompatible", Protocol: identity.Protocol, Contract: identity.Contract, Requirement: ContractDigestForRole(identity.Role)}
}
