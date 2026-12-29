package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools"
)

// defaultObservationLimit bounds each printed line; the first one becomes the
// installer's saved failure message.
const defaultObservationLimit = 512

// defaultObservation is one complete read of the Default wait: the projected
// profile and the worker's reconcile progress from the same iteration.
type defaultObservation struct {
	profile environment.Profile
	worker  tools.WorkerState
}

// waitForDefault waits until Default is ready and the worker has completed
// the requested revision. Without a request (revision 0) it waits until
// Default admits sandboxes on a verified unit-backed release instead. When
// ctx ends first, or a read reports a deadline, it prints the last complete
// observation and returns the timeout.
func waitForDefault(ctx context.Context, store toolControlStore, service tools.ServiceConfig, revision int64, stdout, stderr io.Writer) error {
	var last *defaultObservation
	for {
		observed, err := observeDefault(ctx, store, service, revision > 0)
		if err != nil {
			// The driver reports a deadline it cannot meet before ctx ends.
			if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
				return defaultWaitEnded(stderr, last, revision)
			}
			return err
		}
		last = &observed
		if done, err := defaultWaitOutcome(observed, revision, stdout, stderr); done {
			return err
		}
		select {
		case <-ctx.Done():
			return defaultWaitEnded(stderr, last, revision)
		case <-time.After(time.Second):
		}
	}
}

// defaultWaitOutcome decides one observation. Without a request, a release
// Default already admits is checked before a newer candidate's failure, so
// that failure cannot end a wait whose answer is already usable. A terminal
// failure is also printed as one plain line, which the installer saves.
func defaultWaitOutcome(observed defaultObservation, revision int64, stdout, stderr io.Writer) (bool, error) {
	profile := observed.profile
	if revision == 0 {
		if admission, release := profile.Admit(time.Now()); admission.State == environment.AdmissionAdmitted && release != nil && profile.UnitReady != nil {
			_, err := fmt.Fprintf(stdout, "Default admits sandboxes on release %s.\n", release.ReleaseID())
			return true, err
		}
	}
	preparation := profile.Preparation
	if preparation != nil && preparation.State == "failed" {
		// Both the line and the returned error, which main prints as JSON,
		// carry only the redacted reason.
		reason := observationField(preparation.Reason)
		_, _ = fmt.Fprintf(stderr, "%s\n", boundObservation("Default preparation failed: "+cmp.Or(reason, "no reason was recorded.")))
		return true, fmt.Errorf("default environment preparation failed: %s", reason)
	}
	if release := profile.PublishedComposition(); revision > 0 && release != nil && preparation != nil && preparation.State == "ready" &&
		observed.worker.CompletedRevision >= revision {
		_, err := fmt.Fprintf(stdout, "Default profile ready at revision %d: %s\n", profile.Revision, release.ReleaseID())
		return true, err
	}
	return false, nil
}

// observeDefault reads the Worker's revisions only for a requested
// reconcile; a fresh wait never compares them.
func observeDefault(ctx context.Context, store toolControlStore, service tools.ServiceConfig, revisions bool) (defaultObservation, error) {
	profile, err := store.EnvironmentProfile(ctx, "", environment.DefaultProfileID)
	if err != nil {
		return defaultObservation{}, err
	}
	projected, err := store.ProjectEnvironmentProfiles(ctx, []environment.Profile{profile}, service, time.Now())
	if err != nil {
		return defaultObservation{}, err
	}
	var worker tools.WorkerState
	if revisions {
		if worker, err = store.WorkerState(ctx); err != nil {
			return defaultObservation{}, err
		}
	}
	return defaultObservation{profile: projected[0], worker: worker}, nil
}

func defaultWaitEnded(stderr io.Writer, last *defaultObservation, revision int64) error {
	plain, details := defaultObservationLines(last, revision)
	printDefaultObservation(stderr, plain, details)
	return fmt.Errorf("wait for default profile: %w", context.DeadlineExceeded)
}

// printDefaultObservation writes the plain sentence a person reads first and
// the codes for us on a separate details line.
func printDefaultObservation(stderr io.Writer, plain, details string) {
	_, _ = fmt.Fprintf(stderr, "%s\ndetails: %s\n", boundObservation(plain), boundObservation(details))
}

// defaultObservationLines says in plain words what Default is waiting for,
// naming only the component the projection itself reports on.
func defaultObservationLines(last *defaultObservation, revision int64) (string, string) {
	// A wait without a request claims no revision.
	var reconcile []string
	if revision > 0 {
		completed := ""
		if last != nil {
			completed = fmt.Sprintf(", completed %d", last.worker.CompletedRevision)
		}
		reconcile = []string{fmt.Sprintf("reconcile requested %d%s", revision, completed)}
	}
	if last == nil {
		return "Default could not be checked: Pandbox could not read its state in time.",
			strings.Join(append([]string{"no complete observation"}, reconcile...), "; ")
	}
	preparation := last.profile.Preparation
	if release := last.profile.PublishedComposition(); revision > 0 && release != nil && preparation != nil && preparation.State == "ready" {
		id := release.ReleaseID()
		return "Default is ready, but the builder has not confirmed it yet.",
			strings.Join(append([]string{"release " + id[:min(len(id), 12)]}, reconcile...), "; ")
	}
	if preparation == nil {
		return "Default could not be checked: Pandbox reported no preparation state.", strings.Join(append([]string{"no preparation state"}, reconcile...), "; ")
	}
	return preparationSentence(preparation), strings.Join(append(preparationDetails(preparation), reconcile...), "; ")
}

// preparationSentence is the plain line a person reads: what Default waits
// for, a failed attempt, a builder that is away and when Pandbox retries.
func preparationSentence(preparation *environment.Preparation) string {
	component := observationField(preparation.Component)
	var plain string
	if preparation.Lookup {
		plain = "Default is waiting to look up " + cmp.Or(component, "tool") + " versions."
		if preparation.State == "running" {
			plain = "Default is looking up " + cmp.Or(component, "tool") + " versions."
		}
		if preparation.Attempt > 0 && preparation.State == "retry_wait" {
			plain += fmt.Sprintf(" The lookup failed on attempt %d.", preparation.Attempt)
		}
	} else {
		plain = "Default is waiting to install " + cmp.Or(component, "its tools") + "."
		switch {
		case preparation.State == "running":
			plain = "Default is installing " + cmp.Or(component, "its tools") + "."
		case preparation.State == "retry_wait" && preparation.Source == "" && preparation.Attempt > 0:
			// A shared source wait counts another unit's attempts; only a
			// unit's own retry reports its attempt.
			plain += fmt.Sprintf(" Installation failed on attempt %d.", preparation.Attempt)
		}
	}
	switch {
	case preparation.State == "unknown" && preparation.ReasonCode == "worker_unavailable":
		plain += " The builder is not responding."
	case preparation.State == "unknown":
		plain += " The builder is resuming it."
	}
	if preparation.NextAttemptAt != nil {
		plain += " Pandbox will retry at " + preparation.NextAttemptAt.UTC().Format("2006-01-02 15:04:05") + " UTC."
	}
	return plain
}

// preparationDetails are the codes for us: state and stage, source, reason,
// attempt and the next attempt's exact time.
func preparationDetails(preparation *environment.Preparation) []string {
	details := []string{cmp.Or(observationField(preparation.State), "unknown") + " at " + cmp.Or(observationField(preparation.Stage), "unknown")}
	if source := observationField(preparation.Source); source != "" {
		details = append(details, "source "+source)
	}
	if code, reason := observationField(preparation.ReasonCode), observationField(preparation.Reason); code != "" || reason != "" {
		details = append(details, strings.TrimSpace(code+" "+reason))
	}
	if preparation.Attempt > 0 {
		details = append(details, fmt.Sprintf("attempt %d", preparation.Attempt))
	}
	if preparation.NextAttemptAt != nil {
		details = append(details, "next attempt "+preparation.NextAttemptAt.UTC().Format(time.RFC3339))
	}
	return details
}

func observationField(value string) string { return tools.SafeFailureReason(value) }

// boundObservation truncates to defaultObservationLimit bytes on a rune
// boundary.
func boundObservation(line string) string {
	if len(line) <= defaultObservationLimit {
		return line
	}
	cut := defaultObservationLimit - len("…")
	for cut > 0 && line[cut]&0xC0 == 0x80 {
		cut--
	}
	return line[:cut] + "…"
}
