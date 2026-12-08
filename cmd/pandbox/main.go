package main

import (
	"context"
	"fmt"
	"github.com/koltsovdev/pandbox/internal/observability"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() { os.Exit(mainExit()) }

func mainExit() int {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if len(os.Args) > 1 {
		handled, err := runCommand(context.Background(), os.Args[1:], os.Getenv, os.Stdin, os.Stdout, os.Stderr)
		if handled {
			if err != nil {
				logger.Error("command failed", "error", err)
				return 1
			}
			return 0
		}
	}
	if len(os.Args) == 2 && os.Args[1] == "healthcheck" {
		if err := healthcheck("http://127.0.0.1:8080/ready"); err != nil {
			logger.Error("healthcheck failed", "error", err)
			return 1
		}
		return 0
	}
	cfg := observability.LoggingConfigFromEnv(os.Getenv, "manager")
	logger, exporter, err := observability.NewLogging(cfg, os.Stdout)
	if err != nil {
		slog.Error("invalid logging configuration")
		return 1
	}
	defer exporter.Close()
	slog.SetDefault(logger)
	observability.DiagnosticsReady(logger, cfg)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Getenv, logger); err != nil {
		logger.Error("pandbox stopped", "event", "process_stopped", "outcome", "failed", "stage", "manager_run", "reason_code", "manager_run_failed", "error", err)
		return 1
	}
	return 0
}

func healthcheck(url string) error {
	client := &http.Client{Timeout: 2 * time.Second}
	response, err := client.Get(url)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %s", response.Status)
	}
	return nil
}
