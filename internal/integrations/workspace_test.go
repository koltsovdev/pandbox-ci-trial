package integrations

import (
	"testing"
	"time"
)

func TestWorkspacePublishesCompletedLoginAfterOwnerCleanup(t *testing.T) {
	now := time.Now().UTC()
	state := &flowState{ownerID: "owner", flow: LoginFlow{ID: "new", Status: "waiting", CreatedAt: now}}
	s := &Service{flows: map[string]*flowState{"new": state, "old": {ownerID: "owner", flow: LoginFlow{ID: "old", Status: "canceled", CreatedAt: now.Add(-time.Minute)}}}}
	notifications := 0
	s.SetChangeNotifier(func(owner string) {
		notifications++
		flow, err := s.WorkspaceLoginFlow(owner)
		if err != nil || flow.Status != "connected" {
			t.Errorf("completion not observable: %+v %v", flow, err)
		}
	})
	s.adoptConnectedFlow(state)
	if notifications != 1 {
		t.Fatalf("completion notifications=%d", notifications)
	}
	s.mu.Lock()
	state.flow.Status = "canceled"
	s.mu.Unlock()
	flow, err := s.WorkspaceLoginFlow("owner")
	if err != nil || flow.ID != "new" || flow.Status != "canceled" {
		t.Fatalf("cleanup completion lost: %+v %v", flow, err)
	}
}
