package openai

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestAdmissionEnforcesTheOwnerAndGlobalLimits(t *testing.T) {
	slots := NewAdmission(2)
	if !slots.TryAcquire("a") || slots.TryAcquire("a") || !slots.TryAcquire("b") || slots.TryAcquire("c") {
		t.Fatal("per-owner or global limit not enforced")
	}
	slots.Release("a")
	if !slots.TryAcquire("c") {
		t.Fatal("released slot not reusable")
	}
}

func TestAdmissionAcquireWaitsForARelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slots := NewAdmission(1)
		slots.TryAcquire("web")
		admitted := make(chan error, 1)
		go func() { admitted <- slots.Acquire(context.Background(), "chat") }()
		synctest.Wait()
		select {
		case err := <-admitted:
			t.Fatalf("admitted over the global limit: %v", err)
		default:
		}
		time.Sleep(time.Second)
		slots.Release("web")
		if err := <-admitted; err != nil || slots.TryAcquire("web") {
			t.Fatalf("waiting owner was not admitted after the release: %v", err)
		}
	})
}

func TestAdmissionAcquireGivesUpWithErrBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slots := NewAdmission(4)
		slots.TryAcquire("owner")
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := slots.Acquire(ctx, "owner"); !errors.Is(err, ErrBusy) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err=%v", err)
		}
		if !slots.TryAcquire("other") {
			t.Fatal("a give-up took a slot")
		}
	})
}
