package session

// IsReadyForWork is shared by API projections and automatic initial-tab admission.
// Absence of the additive preparation record preserves existing accepted sessions.
func (r Record) IsReadyForWork() bool {
	if r.Status != StateReady || !r.RuntimeReachable || r.Lifecycle.PendingDelete != nil || r.Lifecycle.Delete != nil {
		return false
	}
	p := r.Lifecycle.ProjectPreparation
	if p == nil {
		return true
	}
	// An API metadata refresh keeps a prepared Sandbox ready while it republishes.
	return r.Lifecycle.Provision.Spec.Preparation.ResultConfirmed && (p.ContextConfirmed || p.RefreshingAPIContext()) && p.FeatureAvailable && p.Complete()
}
