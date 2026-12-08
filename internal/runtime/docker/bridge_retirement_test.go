package docker

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/containerd/errdefs"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func TestBridgeLeaseRetiresWithConfirmedContainerDeletion(t *testing.T) {
	for _, automatic := range []bool{false, true} {
		t.Run(map[bool]string{false: "explicit", true: "automatic"}[automatic], func(t *testing.T) {
			engine := &failureEngine{removeMakesMissing: true, execInspectErr: errdefs.ErrNotFound}
			r := &Runtime{engine: engine, installationID: "test-installation", deletedFiles: &deletedFilesStore{}}
			release, err := r.acquireBridgeSlot(t.Context(), "container:control", 1, true)
			if err != nil {
				t.Fatal(err)
			}
			r.retainBridgeSlot("uncertain", "container", release)
			owned := appRuntime.Sandbox{ContainerID: "container", SessionID: "session", Role: appRuntime.RoleWorkspace}
			if automatic {
				err = r.removeOwnedContainer(t.Context(), owned, "failed_prepare")
			} else {
				err = r.Delete(t.Context(), owned)
			}
			if err != nil {
				t.Fatal(err)
			}
			r.reconcileBridgeSlots(t.Context())
			if !engine.removed || len(r.bridgeUnconfirmed) != 0 || len(r.bridgeCounts) != 0 {
				t.Fatalf("removed=%v pending=%d counts=%v", engine.removed, len(r.bridgeUnconfirmed), r.bridgeCounts)
			}
		})
	}
}

func TestMissingBridgeRequiresConfirmedAbsenceOfItsContainer(t *testing.T) {
	engine := &failureEngine{execInspectErr: errdefs.ErrNotFound}
	r := &Runtime{engine: engine}
	var releases atomic.Int32
	r.retainBridgeSlot("uncertain", "container", func() { releases.Add(1) })
	r.reconcileBridgeSlots(t.Context())
	if releases.Load() != 0 {
		t.Fatal("missing exec does not establish container removal")
	}
	engine.containerInspectErr = errors.New("inspection response lost")
	r.reconcileBridgeSlots(t.Context())
	if releases.Load() != 0 {
		t.Fatal("unknown container state released a live reservation")
	}
	// The lease may be recorded by Close after Delete has already returned.
	engine.removed = true
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() { defer wg.Done(); r.reconcileBridgeSlots(t.Context()) }()
	}
	wg.Wait()
	if releases.Load() != 1 || len(r.bridgeUnconfirmed) != 0 {
		t.Fatalf("confirmed removal must retire once: releases=%d pending=%d", releases.Load(), len(r.bridgeUnconfirmed))
	}
}

func TestContainerBridgeRetirementPreservesNeighborsAndAmbiguousRemoval(t *testing.T) {
	engine := &failureEngine{removeErr: errors.New("remove acknowledgment lost")}
	r := &Runtime{engine: engine, installationID: "test-installation", deletedFiles: &deletedFilesStore{}}
	var owned, neighbor int
	r.retainBridgeSlot("owned", "container", func() { owned++ })
	r.retainBridgeSlot("neighbor", "other-container", func() { neighbor++ })
	sandbox := appRuntime.Sandbox{ContainerID: "container", SessionID: "session", Role: appRuntime.RoleWorkspace}
	if err := r.Delete(t.Context(), sandbox); err == nil {
		t.Fatal("expected uncertain deletion")
	}
	if owned != 0 || neighbor != 0 {
		t.Fatal("uncertain deletion released capacity")
	}
	engine.removeErr = errdefs.ErrNotFound
	if err := r.Delete(t.Context(), sandbox); err != nil {
		t.Fatal(err)
	}
	if owned != 1 || neighbor != 0 || len(r.bridgeUnconfirmed) != 1 {
		t.Fatal("retirement crossed container ownership")
	}
	engine.removed = true
	if err := r.Delete(t.Context(), sandbox); err != nil {
		t.Fatal(err)
	}
	if owned != 1 || neighbor != 0 {
		t.Fatal("repeated deletion changed another owner's reservation")
	}
}
