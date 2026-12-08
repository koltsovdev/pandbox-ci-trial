package docker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/containerd/errdefs"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

func runtimeCompatibilityError(actual appRuntime.Sandbox) error {
	if rejected := appRuntime.ObserveRuntimeCompatibility(actual.Role, actual.RuntimeProtocol, actual.RuntimeContract, nil).Incompatibility; rejected != nil {
		return rejected
	}
	return fmt.Errorf("%w: runtime labels incomplete", appRuntime.ErrUnsupportedRuntime)
}
func (r *Runtime) Stop(ctx context.Context, expected appRuntime.Sandbox) (appRuntime.Sandbox, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if expected.ContainerID == "" || expected.SessionID == "" || expected.Role == "" || expected.OperationID == "" || expected.SpecFingerprint == "" || expected.ImageID == "" {
		return appRuntime.Sandbox{}, errors.New("complete frozen identity is required for retention")
	}
	err := r.stopRetained(ctx, expected.ContainerID, func(inspected client.ContainerInspectResult) error {
		actual, e := r.Inspect(ctx, expected.ContainerID)
		if e != nil {
			return e
		}
		if actual.ContainerID != expected.ContainerID || !sandboxIdentityMatches(actual, expected) {
			return appRuntime.ErrSandboxIdentityMismatch
		}
		return nil
	})
	if err != nil {
		return appRuntime.Sandbox{}, err
	}
	actual, err := r.Inspect(ctx, expected.ContainerID)
	if err == nil && (actual.Running || !sandboxIdentityMatches(actual, expected)) {
		err = appRuntime.ErrTerminationUnconfirmed
	}
	return actual, err
}
func (r *Runtime) StopServiceContainer(ctx context.Context, spec appRuntime.ServiceResourceSpec) error {
	if spec.ContainerID == "" {
		return errors.New("frozen service container ID is required for retention")
	}
	return r.stopRetained(ctx, spec.ContainerID, func(observed client.ContainerInspectResult) error {
		return r.verifyServiceContainerImage(ctx, observed, spec)
	})
}
func (r *Runtime) stopRetained(ctx context.Context, id string, verify func(client.ContainerInspectResult) error) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := r.checkMutation(ctx); err != nil {
		return err
	}
	observed, err := r.engine.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return retainedContainerMissing(err)
	}
	if observed.Container.ID != id {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	if err = verify(observed); err != nil {
		return err
	}
	host := observed.Container.HostConfig
	if host == nil || host.AutoRemove || (host.RestartPolicy.Name != "" && host.RestartPolicy.Name != containertypes.RestartPolicyDisabled && host.RestartPolicy.Name != containertypes.RestartPolicyUnlessStopped) {
		return errors.New("container retention policy is unsafe")
	}
	if observed.Container.State == nil {
		return appRuntime.ErrTerminationUnconfirmed
	}
	if observed.Container.State.Running {
		stopper, ok := r.engine.(interface {
			ContainerStop(context.Context, string, client.ContainerStopOptions) (client.ContainerStopResult, error)
		})
		if !ok {
			return errors.New("docker stop API unavailable")
		}
		if err = r.checkMutation(ctx); err != nil {
			return err
		}
		grace := 5
		stopCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, stopErr := stopper.ContainerStop(stopCtx, id, client.ContainerStopOptions{Timeout: &grace})
		cancel()
		// A lost Stop response is resolved by bounded read-back; no second mutation.
		observed, err = r.engine.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err != nil {
			return errors.Join(stopErr, retainedContainerMissing(err))
		}
		if observed.Container.ID != id {
			return appRuntime.ErrSandboxIdentityMismatch
		}
		if err = verify(observed); err != nil {
			return err
		}
		if observed.Container.State == nil || observed.Container.State.Running {
			return errors.Join(stopErr, appRuntime.ErrTerminationUnconfirmed)
		}
	}
	return r.checkMutation(ctx)
}

// retainedContainerMissing names Docker's answer that the requested container
// itself does not exist: that it is gone is a fact, not a failure to observe
// it. Any other error stays as it is.
func retainedContainerMissing(err error) error {
	if errdefs.IsNotFound(err) {
		return errors.Join(appRuntime.ErrSandboxContainerMissing, err)
	}
	return err
}
