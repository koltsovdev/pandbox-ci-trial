package integrations

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"testing/synctest"
	"time"
)

func TestDisconnectObserverStopsWithItsOwnerAndRetainsCleanupIntent(t *testing.T) {
	for _, shutdown := range []bool{true, false} {
		t.Run(map[bool]string{true: "service_shutdown", false: "mutation_canceled"}[shutdown], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				service := lifecycleRegressionService(t, &fakeRuntime{}, fixedOwnerVersions(1))
				mutationCtx, cancelMutation := context.WithCancel(context.Background())
				defer cancelMutation()
				service.mutationCtx = mutationCtx
				metadata := lifecycleRegressionMetadata(connectionClosing, stepDeleteOwner)
				metadata.CloseOperationID = "pending-owner-cleanup"
				state := reserveLifecycleRegression(t, service, metadata)
				before, err := service.connections.load(context.Background(), state.ownerID)
				if err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				service.wg.Add(1)
				go func() {
					defer service.wg.Done()
					done <- service.awaitCodexDisconnected(state.ownerID, state.authGeneration)
				}()
				// The real observer has read the still-owned record and is waiting.
				synctest.Wait()
				var waitErr error
				if !shutdown {
					cancelMutation()
					synctest.Wait()
					select {
					case waitErr = <-done:
					default:
						t.Fatal("mutation cancellation did not stop observation")
					}
				}
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				if err := service.Shutdown(ctx); err != nil {
					t.Fatalf("shutdown waited for its stopped coordinator: %v", err)
				}
				if shutdown {
					waitErr = <-done
				}
				if !errors.Is(waitErr, context.Canceled) {
					t.Fatalf("unconfirmed cleanup was reported as completed: %v", waitErr)
				}
				after, err := service.connections.load(context.Background(), state.ownerID)
				if err != nil || !reflect.DeepEqual(before.Metadata, after.Metadata) {
					t.Fatalf("observer cancellation changed durable ownership: %v", err)
				}
			})
		})
	}
}
