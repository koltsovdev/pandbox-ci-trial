package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/koltsovdev/pandbox/internal/config"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools"
)

// brokenPinsStore holds a fresh Default and projects it like the Mongo
// store, with a broken bundle in place of this build's pins.
type brokenPinsStore struct {
	*defaultWaitStore
	configs []tools.ServiceConfig
}

func (s *brokenPinsStore) EnvironmentProfile(context.Context, string, string) (environment.Profile, error) {
	return environment.Profile{ID: environment.DefaultProfileID, Revision: 1, Definition: environment.DefaultDefinition(), Status: "preparing"}, nil
}

func (s *brokenPinsStore) ProjectEnvironmentProfiles(_ context.Context, profiles []environment.Profile, service tools.ServiceConfig, now time.Time) ([]environment.Profile, error) {
	s.configs = append(s.configs, service)
	service.DefaultPins = func() (tools.DefaultPins, error) { return tools.LoadDefaultPins(fstest.MapFS{}) }
	for i, p := range profiles {
		if _, _, err := tools.DefaultFirstTarget(p, service); err != nil {
			profiles[i] = tools.ProjectDefaultPinsFailure(p, err, now)
		}
	}
	return profiles, nil
}

func TestToolsCommandShowsBrokenDefaultPins(t *testing.T) {
	const reason = "This Pandbox build cannot prepare Default: defaultpins/pins.json cannot be read: open pins.json: file does not exist. Install another Pandbox release."
	store := &brokenPinsStore{defaultWaitStore: &defaultWaitStore{revision: 3, readsBeforeEnd: -1}}
	previous := openToolStore
	t.Cleanup(func() { openToolStore = previous })
	openToolStore = func(context.Context, config.Getenv) (toolControlStore, error) { return store, nil }
	run := func(args ...string) (string, error) {
		var stdout, stderr bytes.Buffer
		handled, err := runToolsCommand(context.Background(), args, func(string) string { return "" }, &stdout, &stderr)
		if !handled {
			t.Fatalf("%v was not handled", args)
		}
		return stdout.String(), err
	}
	status, err := run("status")
	if err != nil || !strings.Contains(status, "Default: failed (failed), attempt 0\n"+reason+"\n") {
		t.Fatalf("status = %q, %v", status, err)
	}
	started := time.Now()
	_, err = run("reconcile", "--wait", "--require-ready", "default", "--timeout", "30s")
	if err == nil || err.Error() != "default environment preparation failed: "+reason || time.Since(started) > 5*time.Second {
		t.Fatalf("the Default wait returned %v after %s", err, time.Since(started))
	}
	for _, service := range store.configs {
		if service.CatalogSources != nil || service.DefaultPins != nil {
			t.Fatalf("the CLI did not project with public sources and this build's pins: %+v", service)
		}
	}
}
