package session

import (
	"github.com/koltsovdev/pandbox/internal/projectsetup"
	"testing"
)

func TestReadyForWorkRequiresConfirmedSetupAndContextButPreservesExistingSessions(t *testing.T) {
	r := Record{Status: StateReady, RuntimeReachable: true}
	if !r.IsReadyForWork() {
		t.Fatal("existing session became unmanaged")
	}
	r.Lifecycle.ProjectPreparation = &projectsetup.Preparation{State: "not_configured"}
	if r.IsReadyForWork() {
		t.Fatal("unmaterialized context published ready")
	}
	r.Lifecycle.ProjectPreparation.ContextConfirmed = true
	r.Lifecycle.ProjectPreparation.FeatureAvailable = true
	r.Lifecycle.Provision.Spec.Preparation.ResultConfirmed = true
	for _, state := range []string{"pending", "running", "failed", "canceling", "canceled"} {
		r.Lifecycle.ProjectPreparation.State = state
		if r.IsReadyForWork() {
			t.Fatal("setup admitted early automatic tab", state)
		}
	}
	for _, state := range []string{"not_configured", "not_applicable", "succeeded"} {
		r.Lifecycle.ProjectPreparation.State = state
		if !r.IsReadyForWork() {
			t.Fatal("confirmed setup did not admit tab", state)
		}
	}
	p := r.Lifecycle.ProjectPreparation
	p.ContextConfirmed, p.ContextRevision, p.APIRefreshRevision = false, 3, 3
	if !r.IsReadyForWork() {
		t.Fatal("API metadata refresh withdrew readiness")
	}
	p.ContextRevision = 4
	if r.IsReadyForWork() {
		t.Fatal("a later context reset kept refresh readiness")
	}
	p.ContextConfirmed = true
	r.Lifecycle.PendingDelete = &DeleteIntent{OperationID: "delete"}
	if r.IsReadyForWork() {
		t.Fatal("late setup admitted tab after deletion")
	}
	copy := r.Lifecycle.Clone()
	copy.ProjectPreparation.State = "failed"
	if r.Lifecycle.ProjectPreparation.State != "succeeded" {
		t.Fatal("preparation snapshot aliased")
	}
}
