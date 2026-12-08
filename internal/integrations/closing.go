package integrations

// A never-dispatched fresh owner cannot have published a projection. The close
// inventory already proved no matching container exists before this checkpoint.
// Unknown dispatch, a predecessor, or an unconfirmed revoke keep the cleanup fence.
func codexProjectionCleanupRequired(m codexConnectionMetadata) bool {
	neverDispatched := m.ContainerDispatch == dispatchNotStarted && m.ContainerID == "" && (m.PrivateHome == nil || m.PrivateHome.AdoptedFrom.ContainerID == "") && m.Recovery == nil && m.Retry.Reason != "projection_revoke_unconfirmed"
	if neverDispatched {
		return false
	}
	return m.Retry.Reason == "projection_revoke_unconfirmed" || m.PrivateHome != nil || m.Recovery != nil
}
