package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"golang.org/x/term"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/buildinfo"
	"github.com/koltsovdev/pandbox/internal/config"
	"github.com/koltsovdev/pandbox/internal/environmentprobe"
	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
)

func runCommand(ctx context.Context, args []string, getenv config.Getenv, stdin *os.File, stdout, stderr io.Writer) (bool, error) {
	if len(args) == 2 && args[0] == "environment-probe" && args[1] == "smoke" {
		// The update smoke of this release. Sandboxes of an earlier release
		// cannot join the shared sandbox pool, so only an updater that first
		// requires every room to be closed passes this marker.
		if getenv("PANDBOX_UPDATE_ROOM_CHECK") != "1" {
			return true, errors.New("this release runs sandboxes in a shared resource pool; update with an updater that checks for open rooms")
		}
		// The first pool updater understood only cgroupfs. On systemd it
		// would start both services without the installation's slice.
		if getenv("PANDBOX_UPDATE_SLICE_CHECK") != "1" {
			return true, errors.New("this release requires an updater that supports the systemd sandbox slice")
		}
		smokeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		return true, environmentprobe.Smoke(smokeCtx, environmentprobe.SocketPath(getenv))
	}
	if len(args) > 0 && args[0] == "runtime" {
		return true, runRuntimeVerification(ctx, args[1:], getenv, stdout)
	}
	if len(args) > 0 && args[0] == "version" && ((len(args) == 2 && args[1] == "--output=json") || (len(args) == 3 && args[1] == "--output" && args[2] == "json")) {
		return true, json.NewEncoder(stdout).Encode(buildinfo.Current())
	}
	if len(args) >= 2 && args[0] == "tools" {
		return runToolsCommand(ctx, args[1:], getenv, stdout, stderr)
	}
	if len(args) < 2 || args[0] != "auth" {
		return false, nil
	}
	switch args[1] {
	case "maintenance-observe", "maintenance-stop-codex", "restore-reconcile":
		return true, runAuthMaintenance(ctx, args[1:], getenv, stdout)
	case "reset-password":
		if len(args) != 2 {
			return true, errors.New("usage: pandbox auth reset-password")
		}
		if stdin == nil || stderr == nil {
			return true, errors.New("terminal input and error output are required")
		}
		if !term.IsTerminal(int(stdin.Fd())) {
			return true, errors.New("password reset requires an interactive terminal")
		}
		return true, resetPassword(ctx, getenv, stderr, func() ([]byte, error) { return term.ReadPassword(int(stdin.Fd())) })
	case "bootstrap":
		options, err := parseBootstrapFlags(args[2:], stderr, true)
		if err != nil {
			return true, err
		}
		return true, bootstrapOwner(ctx, getenv, stdout, options, false)
	case "bootstrap-reissue":
		options, err := parseBootstrapFlags(args[2:], stderr, false)
		if err != nil {
			return true, err
		}
		return true, bootstrapOwner(ctx, getenv, stdout, options, true)
	case "bootstrap-status":
		options, err := parseBootstrapFlags(args[2:], stderr, false)
		if err != nil {
			return true, err
		}
		return true, bootstrapStatus(ctx, getenv, stdout, options.output)
	default:
		return false, nil
	}
}

func connectOfflineAuthMongo(ctx context.Context, uri string, timeout time.Duration) (*mongodb.Store, error) {
	connectCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return mongodb.Connect(connectCtx, uri)
}

func closeOfflineAuthMongo(store *mongodb.Store) {
	closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = store.Close(closeCtx)
}

func bootstrapStatus(ctx context.Context, getenv config.Getenv, output io.Writer, format string) error {
	uri, timeout, err := config.LoadMongo(getenv)
	if err != nil {
		return err
	}
	store, err := connectOfflineAuthMongo(ctx, uri, timeout)
	if err != nil {
		return err
	}
	defer closeOfflineAuthMongo(store)
	service, _ := auth.NewService(store)
	state, err := service.SetupStatus(ctx)
	if err != nil {
		return err
	}
	owner, ownerErr := store.OwnerByID(ctx, auth.OwnerID)
	if state == "" {
		owner = auth.Owner{}
	} else if ownerErr != nil {
		return ownerErr
	}
	installationID, _ := store.ReadInstallationID(ctx)
	result := map[string]any{"initialized": state != "", "setup_state": state, "username": owner.Username, "installation_id": installationID, "bootstrap_generation": owner.BootstrapGeneration}
	if format == "json" {
		return json.NewEncoder(output).Encode(result)
	}
	_, err = fmt.Fprintf(output, "Initialized: %t\nSetup state: %s\nUsername: %s\n", state != "", state, owner.Username)
	return err
}

type bootstrapOptions struct {
	username           string
	output             string
	expectedGeneration int64
}

func parseBootstrapFlags(args []string, stderr io.Writer, requireUsername bool) (bootstrapOptions, error) {
	set := flag.NewFlagSet("pandbox auth bootstrap", flag.ContinueOnError)
	set.SetOutput(stderr)
	username := set.String("username", "", "owner username")
	output := set.String("output", "human", "human or json")
	expectedGeneration := set.Int64("expected-generation", 0, "expected bootstrap handoff generation")
	if err := set.Parse(args); err != nil {
		return bootstrapOptions{}, err
	}
	if set.NArg() != 0 {
		return bootstrapOptions{}, errors.New("bootstrap accepts flags only")
	}
	if requireUsername && *username == "" {
		return bootstrapOptions{}, errors.New("--username is required")
	}
	if *output != "human" && *output != "json" {
		return bootstrapOptions{}, errors.New("--output must be human or json")
	}
	if *expectedGeneration < 0 || (requireUsername && *expectedGeneration != 0) {
		return bootstrapOptions{}, errors.New("--expected-generation is valid only for bootstrap-reissue")
	}
	return bootstrapOptions{username: *username, output: *output, expectedGeneration: *expectedGeneration}, nil
}

func bootstrapOwner(ctx context.Context, getenv config.Getenv, output io.Writer, options bootstrapOptions, reissue bool) error {
	if output == nil {
		return errors.New("standard output is required")
	}
	uri, timeout, err := config.LoadMongo(getenv)
	if err != nil {
		return err
	}
	store, err := connectOfflineAuthMongo(ctx, uri, timeout)
	if err != nil {
		return fmt.Errorf("open MongoDB store: %w", err)
	}
	defer closeOfflineAuthMongo(store)
	if !reissue {
		manager, acquireErr := installation.Acquire(ctx, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if acquireErr != nil {
			return fmt.Errorf("acquire installation initialization: %w", acquireErr)
		}
		defer manager.Close()
		if err := store.SetMutationContext(manager.MutationContext()); err != nil {
			return err
		}
		initCtx, initCancel := context.WithTimeout(manager.MutationContext(), timeout)
		err = store.Initialize(initCtx)
		initCancel()
		if err != nil {
			return fmt.Errorf("initialize MongoDB schema: %w", err)
		}
	}
	service, err := auth.NewService(store)
	if err != nil {
		return err
	}
	if installationID, idErr := store.InstallationID(ctx); idErr == nil {
		audit := observability.NewRecorder(slog.Default(), installationID)
		service.SetAuditRecorder(func(event auth.AuditEvent) {
			audit.Record(observability.Event{Action: event.Action, ResourceType: "authentication", ResourceID: auth.OwnerID, ActorID: event.ActorID, Reason: event.Reason, Outcome: event.Outcome})
		})
	}
	var result auth.BootstrapResult
	if reissue {
		result, err = service.ReissueBootstrapExpected(ctx, options.expectedGeneration)
	} else {
		result, err = service.Bootstrap(ctx, options.username)
	}
	if err != nil {
		return err
	}
	if options.output == "json" {
		encoder := json.NewEncoder(output)
		encoder.SetEscapeHTML(false)
		return encoder.Encode(result)
	}
	_, err = fmt.Fprintf(output, "Username: %s\nTemporary password: %s\nExpires at: %s\nBootstrap generation: %d\nSet your password in the Pandbox web interface.\n", result.Username, result.TemporaryPassword, result.ExpiresAt.Format(time.RFC3339), result.Generation)
	return err
}

func resetPassword(ctx context.Context, getenv config.Getenv, output io.Writer, readPassword func() ([]byte, error)) error {
	if readPassword == nil {
		return errors.New("password reader is required")
	}
	password, err := promptPassword(output, "New password: ", readPassword)
	if err != nil {
		return err
	}
	confirmation, err := promptPassword(output, "Confirm new password: ", readPassword)
	if err != nil {
		return err
	}
	if !bytes.Equal(password, confirmation) {
		return errors.New("passwords do not match")
	}
	uri, timeout, err := config.LoadMongo(getenv)
	if err != nil {
		return fmt.Errorf("load MongoDB config: %w", err)
	}
	store, err := connectOfflineAuthMongo(ctx, uri, timeout)
	if err != nil {
		return fmt.Errorf("open MongoDB store: %w", err)
	}
	defer closeOfflineAuthMongo(store)
	service, err := auth.NewService(store)
	if err != nil {
		return err
	}
	if err := service.ResetPassword(ctx, string(password)); err != nil {
		return err
	}
	_, err = fmt.Fprintln(output, "Password reset. All browser sessions were signed out.")
	return err
}

func promptPassword(output io.Writer, prompt string, readPassword func() ([]byte, error)) ([]byte, error) {
	if _, err := fmt.Fprint(output, prompt); err != nil {
		return nil, err
	}
	password, err := readPassword()
	if _, writeErr := fmt.Fprintln(output); err == nil {
		err = writeErr
	}
	return password, err
}
