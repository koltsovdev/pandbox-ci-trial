package projectsetup

import "testing"

func TestPreparationCompletionAndCacheOwnership(t *testing.T) {
	for _, state := range []string{"not_configured", "not_applicable", "succeeded"} {
		if !(Preparation{State: state}).Complete() {
			t.Fatal(state)
		}
	}
	if (Preparation{State: "failed"}).Complete() {
		t.Fatal("failed preparation became ready")
	}
	if CacheOwnerID("first") == CacheOwnerID("second") {
		t.Fatal("cache ownership collided")
	}
}
