package workspace

import (
	"reflect"

	"github.com/koltsovdev/pandbox/internal/mobileview"
	"github.com/koltsovdev/pandbox/internal/tools"
)

func samePreparation(a, b tools.PreparationStatus) bool {
	return reflect.DeepEqual(mobileview.FromPreparation(a).WithoutReading(), mobileview.FromPreparation(b).WithoutReading())
}

// PreparationRead follows a device's read of the queue. The shared reading is
// up to a minute apart, so the device may have seen a job that came and will
// be gone between two of them: the next one is then an event, whatever it has.
func (m *Manager) PreparationRead(ownerID string, status tools.PreparationStatus) {
	m.mu.Lock()
	defer m.mu.Unlock()
	owner := m.owners[ownerID]
	if owner == nil || owner.mobile == nil {
		return
	}
	if published := owner.snapshot.Preparation; published == nil || !samePreparation(*published, status) {
		owner.mobile.preparationRead = true
	}
}

// publishPreparationSettingsLocked compares a new shared reading with the one
// it replaces.
func (m *Manager) publishPreparationSettingsLocked(owner *ownerProjection, status tools.PreparationStatus) {
	if owner.mobile == nil {
		return
	}
	before := owner.snapshot.Preparation
	if owner.mobile.preparationRead || before != nil && !samePreparation(*before, status) {
		owner.mobile.preparationRead = false
		m.notifySettingsLocked(owner, settingsPreparation)
	}
}
