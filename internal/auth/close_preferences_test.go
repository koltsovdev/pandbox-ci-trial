package auth

import (
	"testing"
)

func TestClosePreferenceIsDurableAndReplayedRememberCannotUndoAccountEdit(t *testing.T) {
	repository := newMemoryRepository()
	service, err := NewService(repository)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = service.Bootstrap(t.Context(), "owner"); err != nil {
		t.Fatal(err)
	}
	enabled, err := service.DeleteOnLastTab(t.Context(), OwnerID)
	if err != nil || enabled {
		t.Fatalf("default=%v %v", enabled, err)
	}
	revision, err := service.ClosePreferenceRevision(t.Context(), OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	if err = service.RememberClose(t.Context(), OwnerID, revision); err != nil {
		t.Fatal(err)
	}
	recreated, err := NewService(repository)
	if err != nil {
		t.Fatal(err)
	}
	enabled, err = recreated.DeleteOnLastTab(t.Context(), OwnerID)
	if err != nil || !enabled {
		t.Fatalf("persisted=%v %v", enabled, err)
	}
	if err = recreated.SetDeleteOnLastTab(t.Context(), OwnerID, false); err != nil {
		t.Fatal(err)
	}
	if err = recreated.RememberClose(t.Context(), OwnerID, revision); err != nil {
		t.Fatal(err)
	}
	enabled, err = recreated.DeleteOnLastTab(t.Context(), OwnerID)
	if err != nil || enabled {
		t.Fatalf("old remember overwrote later account choice: %v %v", enabled, err)
	}
}
