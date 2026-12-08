package integrations

import (
	"context"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func (*fakeRuntime) EnsureCodexOwnerHome(_ context.Context, generation string) (appRuntime.CodexOwnerHome, error) {
	return appRuntime.CodexOwnerHome{EngineID: "engine", Volume: "private-" + generation, InstallationID: "installation", Generation: generation, CreatedAt: "2026-10-16T00:00:00Z"}, nil
}
func (*fakeRuntime) AdoptCodexOwnerHome(_ context.Context, expected appRuntime.Sandbox, generation string) (appRuntime.CodexOwnerHome, error) {
	return appRuntime.CodexOwnerHome{EngineID: "engine", Volume: "adopted-private", InstallationID: "installation", Generation: generation, CreatedAt: "2026-10-16T00:00:00Z", AdoptedFrom: expected}, nil
}
func (*fakeRuntime) VerifyCodexOwnerHome(context.Context, appRuntime.CodexOwnerHome) error {
	return nil
}
func (*fakeRuntime) StopCodexOwner(context.Context, appRuntime.Sandbox) error { return nil }
func (*fakeRuntime) DisposeCodexOwnerHome(context.Context, appRuntime.CodexOwnerHome) error {
	return nil
}
