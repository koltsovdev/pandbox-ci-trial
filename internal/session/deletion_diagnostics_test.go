package session

import (
	"context"
	"errors"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"io"
	"testing"
	"time"
)

type unavailableGuestRuntime struct {
	fakeRuntime
	failure error
}

func (r *unavailableGuestRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	return nil, r.failure
}

func TestUnavailableCloseCheckDoesNotMutateSandboxAndForceBypassesGuest(t *testing.T) {
	for _, cause := range []error{io.EOF, context.DeadlineExceeded, errors.New("PRIVATE_CANARY guest unavailable")} {
		record := Record{ID: "sandbox", OwnerID: "owner", Status: StateReady, ContainerID: "container", RuntimeProtocol: appRuntime.AgentProtocolV1, Lifecycle: completedTestLifecycle("sandbox")}
		repo := &sessionRepo{records: map[string]Record{record.ID: record}, byKey: map[string]string{}}
		rt := &unavailableGuestRuntime{failure: diagnostics.At("docker_exec_attach", "exec_attach_failed", time.Now(), cause)}
		service, _ := NewService(repo, rt, passProvisioner{}, fixedImages("image"))
		if _, err := service.CloseCheck(context.Background(), "owner", record.ID); !errors.Is(err, cause) {
			t.Fatalf("cause lost: %v", err)
		}
		if repo.records[record.ID].Status != StateReady || repo.records[record.ID].Lifecycle.Delete != nil || rt.deletes != 0 {
			t.Fatal("close check mutated sandbox")
		}
		if _, err := service.Delete(context.Background(), "owner", record.ID, true); err != nil || rt.deletes != 1 || repo.records[record.ID].Status != StateDeleted {
			t.Fatalf("force deletion=%v", err)
		}
	}
}
