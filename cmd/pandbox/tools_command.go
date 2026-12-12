package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/config"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
	"github.com/koltsovdev/pandbox/internal/tools"
)

type toolControlStore interface {
	WorkerState(context.Context) (tools.WorkerState, error)
	RequestToolsReconcile(context.Context) (int64, error)
	RetryArtifact(context.Context, string, int64, string, int) (tools.Artifact, error)
	Artifact(context.Context, string) (tools.Artifact, error)
	EnvironmentProfile(context.Context, string, string) (environment.Profile, error)
	ProjectEnvironmentProfiles(context.Context, []environment.Profile, tools.ServiceConfig, time.Time) ([]environment.Profile, error)
	Close(context.Context) error
}

// openToolStore is replaced by tests with an in-memory store.
var openToolStore = openToolControlStore

// expired reports a step that ran out of time: its own timeout can end
// before the wait's, and the driver reports a deadline it cannot meet before
// the context ends.
func expired(stepCtx context.Context, err error) bool {
	return stepCtx.Err() != nil || errors.Is(err, context.DeadlineExceeded)
}

func defaultServiceConfig(getenv config.Getenv) tools.ServiceConfig {
	return tools.ServiceConfig{Platform: getenv("PANDBOX_TOOL_PLATFORM"), CatalogSources: tools.CatalogSourcesForEndpoints(getenv("PANDBOX_CODEX_CATALOG_URL"), getenv("PANDBOX_GITLAB_CLI_CATALOG_URL"))}
}

// reconcileCloseReserve is kept from a reconcile --timeout for closing the
// store, so the whole invocation ends by the caller's deadline. A short
// timeout keeps at most a quarter of itself.
const reconcileCloseReserve = 2 * time.Second

func runToolsCommand(ctx context.Context, args []string, getenv config.Getenv, stdout, stderr io.Writer) (bool, error) {
	started := time.Now()
	if len(args) == 0 {
		return true, errors.New("usage: pandbox tools status|reconcile|wait|retry")
	}
	// Each subcommand opens the store after parsing its flags, so a reconcile
	// --timeout also bounds the connection.
	var store toolControlStore
	var closeBy time.Time
	open := func(ctx context.Context) error {
		opened, err := openToolStore(ctx, getenv)
		if err == nil {
			store = opened
		}
		return err
	}
	defer func() {
		if store == nil {
			return
		}
		limit := 10 * time.Second
		if !closeBy.IsZero() {
			limit = max(min(limit, time.Until(closeBy)), 0)
		}
		closeCtx, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		_ = store.Close(closeCtx)
	}()
	// bound makes --timeout cover the whole invocation: opening the store, the
	// request, the wait and closing the store. The installer passes what is
	// left of its own window, so the answer a wait prints is the one it reports.
	bound := func(timeout time.Duration) (context.Context, context.CancelFunc) {
		deadline := started.Add(timeout)
		closeBy = deadline
		return context.WithDeadline(ctx, deadline.Add(-min(reconcileCloseReserve, timeout/4)))
	}
	// openWithin opens the store inside the wait; a Default wait says when
	// the database was not reached in time.
	openWithin := func(runCtx context.Context, observeDefault bool) error {
		err := open(runCtx)
		if err != nil && observeDefault && expired(runCtx, err) {
			printDefaultObservation(stderr, "Default could not be checked: Pandbox could not reach its database in time.", "the store was not reached")
		}
		return err
	}
	switch args[0] {
	case "status":
		set := flag.NewFlagSet("pandbox tools status", flag.ContinueOnError)
		set.SetOutput(stderr)
		output := set.String("output", "human", "human or json")
		if err := set.Parse(args[1:]); err != nil {
			return true, err
		}
		if err := open(ctx); err != nil {
			return true, err
		}
		state, err := store.WorkerState(ctx)
		if err != nil {
			return true, err
		}
		profile, profileErr := store.EnvironmentProfile(ctx, "", environment.DefaultProfileID)
		if profileErr != nil {
			return true, profileErr
		}
		projected, profileErr := store.ProjectEnvironmentProfiles(ctx, []environment.Profile{profile}, tools.ServiceConfig{Platform: getenv("PANDBOX_TOOL_PLATFORM"), CatalogSources: tools.CatalogSourcesForEndpoints(getenv("PANDBOX_CODEX_CATALOG_URL"), getenv("PANDBOX_GITLAB_CLI_CATALOG_URL"))}, time.Now())
		if profileErr != nil {
			return true, profileErr
		}
		if *output == "json" {
			return true, json.NewEncoder(stdout).Encode(struct {
				tools.WorkerState
				DefaultPreparation *environment.Preparation `json:"default_preparation"`
			}{state, projected[0].Preparation})
		}
		targets := make([]string, 0, len(state.Targets))
		for _, target := range state.Targets {
			targets = append(targets, target.BuildKey)
		}
		_, err = fmt.Fprintf(stdout, "Worker: %s (%s)\nReconcile: %d/%d\n", state.Status, state.InstanceID, state.CompletedRevision, state.RequestedRevision)
		if err == nil && len(targets) != 0 {
			_, err = fmt.Fprintf(stdout, "Targets: %s\n", strings.Join(targets, ","))
		}
		if err == nil {
			condition := func(c *tools.WorkerCondition) string {
				if c == nil {
					return "unknown"
				}
				return c.Status
			}
			_, err = fmt.Fprintf(stdout, "Metadata: %s\nBuilder: %s\nLocal materializer: %s\n", condition(state.Metadata), condition(state.Builder), condition(state.Materializer))
		}
		if err == nil && projected[0].Preparation != nil {
			p := projected[0].Preparation
			attempts := fmt.Sprint(p.Attempt)
			if p.MaxAttempts > 0 {
				attempts += fmt.Sprintf("/%d", p.MaxAttempts)
			}
			_, err = fmt.Fprintf(stdout, "Default: %s (%s), attempt %s\n", p.State, p.Stage, attempts)
			if err == nil && p.Reason != "" {
				_, err = fmt.Fprintln(stdout, p.Reason)
			}
			if err == nil && p.NextAttemptAt != nil {
				_, err = fmt.Fprintf(stdout, "Next attempt: %s\n", p.NextAttemptAt.Format(time.RFC3339))
			}
		}
		return true, err
	case "pinned-bases":
		if len(args) != 1 {
			return true, errors.New("usage: pandbox tools pinned-bases")
		}
		if err := open(ctx); err != nil {
			return true, err
		}
		reader, ok := store.(interface {
			ArtifactRetentionRoots(context.Context) (tools.RetentionRoots, error)
		})
		if !ok {
			return true, errors.New("image retention roots are unavailable")
		}
		roots, err := reader.ArtifactRetentionRoots(ctx)
		if err != nil {
			return true, err
		}
		return true, json.NewEncoder(stdout).Encode(retainedLocalImageIDs(roots))
	case "reconcile":
		set := flag.NewFlagSet("pandbox tools reconcile", flag.ContinueOnError)
		set.SetOutput(stderr)
		wait := set.Bool("wait", false, "wait for verified targets")
		requireReady := set.String("require-ready", "", "comma-separated tools")
		timeout := set.Duration("timeout", 10*time.Minute, "wait deadline")
		if err := set.Parse(args[1:]); err != nil {
			return true, err
		}
		if *requireReady != "" && *requireReady != "default" && *requireReady != "codex,gitlab-cli" && *requireReady != "gitlab-cli,codex" {
			return true, errors.New("--require-ready must be default or codex,gitlab-cli")
		}
		if *timeout <= 0 {
			return true, errors.New("--timeout must be positive")
		}
		runCtx, cancel := bound(*timeout)
		defer cancel()
		observeDefault := *wait && *requireReady == "default"
		if err := openWithin(runCtx, observeDefault); err != nil {
			return true, err
		}
		requestCtx, requestCancel := context.WithTimeout(runCtx, 15*time.Second)
		revision, err := store.RequestToolsReconcile(requestCtx)
		requestExpired := expired(requestCtx, err)
		requestCancel()
		if err != nil {
			if observeDefault && requestExpired {
				// A timed-out update may still have incremented the revision.
				printDefaultObservation(stderr, "Default could not be checked: Pandbox could not confirm its request in time.",
					"the worker's reconcile revision could not be confirmed")
			}
			return true, err
		}
		if !*wait {
			_, err = fmt.Fprintf(stdout, "Reconcile revision %d accepted.\n", revision)
			return true, err
		}
		if observeDefault {
			return true, waitForDefault(runCtx, store, defaultServiceConfig(getenv), revision, stdout, stderr)
		}
		for {
			state, stateErr := store.WorkerState(runCtx)
			if stateErr != nil {
				return true, stateErr
			}
			done, outcomeErr := toolsReconcileOutcome(state, revision)
			if outcomeErr != nil {
				return true, outcomeErr
			}
			if done {
				_, err = fmt.Fprintf(stdout, "Tools ready at reconcile revision %d.\n", revision)
				return true, err
			}
			select {
			case <-runCtx.Done():
				return true, fmt.Errorf("wait for tools reconcile: %w", runCtx.Err())
			case <-time.After(time.Second):
			}
		}
	case "wait":
		// A fresh installation requests nothing: it waits until Default admits
		// sandboxes on a verified unit-backed release, whatever revision the
		// Worker is at, and names that release.
		set := flag.NewFlagSet("pandbox tools wait", flag.ContinueOnError)
		set.SetOutput(stderr)
		requireAdmitted := set.String("require-admitted", "", "profile that must admit sandboxes: default")
		timeout := set.Duration("timeout", 10*time.Minute, "wait deadline")
		if err := set.Parse(args[1:]); err != nil {
			return true, err
		}
		if *requireAdmitted != "default" || set.NArg() != 0 {
			return true, errors.New("usage: pandbox tools wait --require-admitted default [--timeout duration]")
		}
		if *timeout <= 0 {
			return true, errors.New("--timeout must be positive")
		}
		runCtx, cancel := bound(*timeout)
		defer cancel()
		if err := openWithin(runCtx, true); err != nil {
			return true, err
		}
		return true, waitForDefault(runCtx, store, defaultServiceConfig(getenv), 0, stdout, stderr)
	case "retry":
		set := flag.NewFlagSet("pandbox tools retry", flag.ContinueOnError)
		set.SetOutput(stderr)
		key := set.String("build-key", "", "failed artifact build key")
		generation := set.Int64("expected-generation", -1, "expected attempt generation")
		operationID := set.String("operation-id", "", "idempotency operation UUID")
		wait := set.Bool("wait", false, "wait for cleanup and retry admission")
		if err := set.Parse(args[1:]); err != nil {
			return true, err
		}
		if len(*key) != 64 || *generation < 0 || !uuidPattern.MatchString(strings.TrimSpace(*operationID)) {
			return true, errors.New("--build-key, --expected-generation and --operation-id are required")
		}
		if err := open(ctx); err != nil {
			return true, err
		}
		for {
			artifact, retryErr := store.RetryArtifact(ctx, *key, *generation, *operationID, config.ToolArtifactQueue)
			if retryErr == nil {
				return true, json.NewEncoder(stdout).Encode(artifact)
			}
			if !*wait || !errors.Is(retryErr, tools.ErrRetryConflict) {
				return true, retryErr
			}
			current, readErr := store.Artifact(ctx, *key)
			if readErr != nil {
				return true, readErr
			}
			if current.Status != tools.ArtifactFailed || current.Generation != *generation {
				return true, retryErr
			}
			select {
			case <-ctx.Done():
				return true, ctx.Err()
			case <-time.After(time.Second):
			}
		}
	default:
		return false, nil
	}
}

var localImageID = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

func retainedLocalImageIDs(roots tools.RetentionRoots) []string {
	pins := []string{}
	for _, image := range slices.Sorted(maps.Keys(roots.Images)) {
		if localImageID.MatchString(image) {
			pins = append(pins, image)
		}
	}
	return pins
}

func toolsReconcileOutcome(state tools.WorkerState, revision int64) (bool, error) {
	// Completion is durable and monotonic. The projected targets can change
	// before an older waiter observes its own completed revision.
	if state.CompletedRevision >= revision {
		return true, nil
	}
	if state.Status == "blocked" && state.LastFailure != nil && state.LastFailure.Class == tools.FailureConfiguration {
		return false, fmt.Errorf("builder blocked: %s (%s)", state.LastFailure.Message, state.LastFailure.Code)
	}
	for _, target := range state.Targets {
		if target.Status != tools.ArtifactFailed {
			continue
		}
		failure := target.Failure
		code := "artifact_failed"
		if target.LastFailure != nil {
			if target.LastFailure.Message != "" {
				failure = target.LastFailure.Message
			}
			if target.LastFailure.Code != "" {
				code = target.LastFailure.Code
			}
		}
		if failure == "" {
			failure = "required artifact reached a permanent failure"
		}
		return false, fmt.Errorf("required tool %s %s failed: %s (%s)", target.Tool, target.Version, failure, code)
	}
	return false, nil
}

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[1-8][0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}$`)

func openToolControlStore(ctx context.Context, getenv config.Getenv) (toolControlStore, error) {
	uri, timeout, err := config.LoadMongo(getenv)
	if err != nil {
		return nil, err
	}
	connectCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return mongodb.Connect(connectCtx, uri)
}
