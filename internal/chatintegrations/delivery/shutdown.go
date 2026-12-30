package delivery

import (
	"context"
	"errors"
	"time"
)

const shutdownDrainBudget = 4 * time.Second

var errServiceShutdown = errors.New("chat service is shutting down")

type shutdownDrainKey struct{}
type admittedDeliveryKey struct{}

// WithShutdownDrain stops admitting new events when the returned function is
// called and gives a previously admitted event time to settle its checkpoint.
func WithShutdownDrain(mutationFence context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(context.WithValue(mutationFence, shutdownDrainKey{}, mutationFence))
	return ctx, func() { cancel(errServiceShutdown) }
}

// FinishingAcceptedOutput permits the current delivery to recheck the binding
// during planned shutdown. The sink must still verify the owner and exact link.
func FinishingAcceptedOutput(ctx, worker context.Context) bool {
	return ctx.Value(admittedDeliveryKey{}) != nil && CheckMutation(ctx) == nil &&
		errors.Is(context.Cause(worker), errServiceShutdown)
}

// CheckMutation checks the lease at provider dispatch. Manager's lease has an
// independent expiry, so check it directly even before cancellation propagates.
func CheckMutation(ctx context.Context) error {
	if fence, ok := ctx.Value(shutdownDrainKey{}).(context.Context); ok {
		if err := fence.Err(); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func admittedDelivery(parent context.Context) (context.Context, context.CancelFunc) {
	fence, ok := parent.Value(shutdownDrainKey{}).(context.Context)
	if !ok || parent.Err() != nil {
		return parent, func() {}
	}
	// Worker replacement, link changes and ordinary cancellation still stop
	// immediately. Only the Manager's planned shutdown gets a drain budget.
	// Parent cancellation can already have the shutdown cause when the lease
	// expires. Use the lease itself as the cancellation parent for this event.
	fenced := context.WithValue(fence, shutdownDrainKey{}, fence)
	ctx, cancel := context.WithCancel(context.WithValue(fenced, admittedDeliveryKey{}, true))
	stop := context.AfterFunc(parent, func() {
		if !errors.Is(context.Cause(parent), errServiceShutdown) {
			cancel()
			return
		}
		timer := time.AfterFunc(shutdownDrainBudget, cancel)
		context.AfterFunc(ctx, func() { timer.Stop() })
	})
	return ctx, func() {
		stop()
		cancel()
	}
}
