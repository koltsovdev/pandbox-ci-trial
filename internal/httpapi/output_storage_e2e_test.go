//go:build e2e

package httpapi

import (
	"context"
	"log/slog"
	"testing"

	"github.com/koltsovdev/pandbox/internal/installation"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
)

func outputBudgetE2E(t *testing.T, ctx context.Context, store *mongodb.Store, sessions *session.Service, runtime appRuntime.AgentRuntime) (*installation.Manager, *installation.OutputBudget) {
	t.Helper()
	manager, err := installation.Acquire(ctx, store, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if fenced, ok := runtime.(interface {
		SetManagerAuthorityProvider(func() appRuntime.ManagerAuthority)
	}); ok {
		fenced.SetManagerAuthorityProvider(manager.Authority)
	}
	budget, err := manager.OutputBudget(store, sessions, runtime, installation.DefaultExecutionOutputStorageLimit)
	if err != nil {
		t.Fatal(err)
	}
	return manager, budget
}
