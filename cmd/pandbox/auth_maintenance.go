package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/config"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/integrations"
	dockerRuntime "github.com/koltsovdev/pandbox/internal/runtime/docker"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
)

func runAuthMaintenance(ctx context.Context, args []string, getenv config.Getenv, output io.Writer) error {
	if len(args) < 2 || len(args) > 4 {
		return errors.New("invalid offline auth maintenance command")
	}
	ctx, cancel := context.WithTimeout(ctx, 55*time.Second)
	defer cancel()
	cfg, err := config.Load(getenv)
	if err != nil {
		return err
	}
	store, err := mongodb.Connect(ctx, cfg.MongoURI)
	if err != nil {
		return err
	}
	defer store.Close(context.WithoutCancel(ctx))
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	id, err := store.ReadInstallationID(ctx)
	if err != nil || id == "" || args[1] != id {
		return errors.New("maintenance installation identity differs")
	}
	manager, err := installation.Acquire(ctx, store, logger)
	if err != nil {
		return err
	}
	defer manager.Close()
	mutation := manager.MutationContext()
	if err := store.SetMutationContext(mutation); err != nil {
		return err
	}
	vault, err := cryptoutil.NewAEAD(cfg.EncryptionKey)
	if err != nil {
		return err
	}
	svc, err := credentials.NewServiceWithMutationContext(mutation, store, vault)
	if err != nil {
		return err
	}
	runtime, err := dockerRuntime.OpenWithMutationContext(mutation, id, logger)
	if err != nil {
		return err
	}
	defer runtime.Close()
	switch args[0] {
	case "maintenance-observe":
		if len(args) != 3 || args[2] != "backup" && args[2] != "restore" {
			return errors.New("invalid auth observation mode")
		}
		observation, err := integrations.ObserveMaintenanceAuth(ctx, svc, runtime, auth.OwnerID, args[2] == "restore")
		if err != nil {
			return err
		}
		return json.NewEncoder(output).Encode(observation)
	case "maintenance-stop-codex":
		if len(args) != 3 {
			return errors.New("missing Codex generation for offline shutdown")
		}
		return integrations.StopMaintenanceCodex(ctx, svc, runtime, auth.OwnerID, args[2])
	case "restore-reconcile":
		if len(args) != 4 || args[3] != "/run/pandbox-restore-auth.json" {
			return errors.New("missing protected restore authority")
		}
		input, err := os.Open(args[3])
		if err != nil {
			return err
		}
		defer input.Close()
		var observation integrations.MaintenanceAuthObservation
		decoder := json.NewDecoder(io.LimitReader(input, 64*1024))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&observation); err != nil {
			return errors.New("invalid protected restore authority")
		}
		restart, err := integrations.ReconcileRestoredAuth(ctx, svc, runtime, auth.OwnerID, args[2], observation)
		if err != nil {
			return err
		}
		return json.NewEncoder(output).Encode(map[string]string{"codex_restart": restart})
	}
	return errors.New("invalid offline auth maintenance command")
}
