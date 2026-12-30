package session

// ProjectPreparationReady is the part of IsReadyForWork after status,
// runtime reachability and deletion: the project preparation is done, or
// the session has none. An API metadata refresh keeps a prepared Sandbox
// ready while it republishes.
func (r Record) ProjectPreparationReady() bool {
	p := r.Lifecycle.ProjectPreparation
	if p == nil {
		return true
	}
	return r.Lifecycle.Provision.Spec.Preparation.ResultConfirmed && (p.ContextConfirmed || p.RefreshingAPIContext()) && p.FeatureAvailable && p.Complete()
}
