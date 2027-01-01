package session

// IsReadyForWork is shared by API projections and automatic initial-tab admission.
// Absence of the additive preparation record preserves existing accepted sessions.
func (r Record) IsReadyForWork() bool {
	if r.Status != StateReady || !r.RuntimeReachable || r.Lifecycle.PendingDelete != nil || r.Lifecycle.Delete != nil {
		return false
	}
	return r.ProjectPreparationReady()
}
