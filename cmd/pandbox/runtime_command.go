package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/config"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	dockerRuntime "github.com/koltsovdev/pandbox/internal/runtime/docker"
)

func runRuntimeVerification(parent context.Context, args []string, getenv config.Getenv, stdout io.Writer) error {
	if len(args) != 3 || args[0] != "verify" || args[1] != "--installation-id" || args[2] == "" {
		return errors.New("usage: pandbox runtime verify --installation-id ID")
	}
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	runtime, err := dockerRuntime.OpenWithMutationContext(ctx, args[2], slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if err != nil {
		return err
	}
	defer runtime.Close()
	base, err := runtime.ResolveImage(ctx, getenv("PANDBOX_SANDBOX_BASE_IMAGE"))
	if err != nil {
		return err
	}
	identity := artifact.LocalImage{EngineID: getenv("PANDBOX_ENGINE_ID"), ImageID: base, Platform: getenv("PANDBOX_TOOL_PLATFORM")}
	if err := runtime.VerifyLocalImage(ctx, identity); err != nil {
		return err
	}
	if err := runtime.VerifyCapabilities(ctx, base); err != nil {
		return fmt.Errorf("manager Docker capabilities unavailable (%s): %w", appRuntime.ProvisioningReason(err), err)
	}
	return json.NewEncoder(stdout).Encode(struct {
		Status         string              `json:"status"`
		InstallationID string              `json:"installation_id"`
		LocalImage     artifact.LocalImage `json:"local_image"`
	}{Status: "ready", InstallationID: args[2], LocalImage: identity})
}
