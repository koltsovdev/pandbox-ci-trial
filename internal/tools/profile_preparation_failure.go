package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
)

// profilePreparationBackoff is the wait after consecutive failed attempts to
// prepare one profile: 1, 5, 15 and 60 minutes, then hourly. A Retry, an edit
// that changes the target or a successful attempt starts again from the first.
var profilePreparationBackoff = [...]time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}

// ProfilePreparationRetryDelay is the wait after the given number of
// consecutive failed attempts.
func ProfilePreparationRetryDelay(attempts int64) time.Duration {
	return profilePreparationBackoff[max(1, min(attempts, int64(len(profilePreparationBackoff))))-1]
}

// Who keeps the record of a preparation failure. A catalog keeps its own
// failure and the profile projects it; the profile records its own failures
// and backs off; infrastructure failures are only logged.
const (
	preparationOwnerProfile        = "profile"
	preparationOwnerCatalog        = "catalog"
	preparationOwnerInfrastructure = "infrastructure"
)

// Stages of one profile preparation pass.
const (
	preparationStageListing    = "listing_profiles"
	preparationStageUnitBase   = "unit_base"
	preparationStageResolving  = "resolving_versions"
	preparationStageRetry      = "consuming_retry"
	preparationStageTarget     = "recording_target"
	preparationStageUnits      = "ensuring_units"
	preparationStagePublishing = "publishing"
)

type preparationCode struct {
	owner   string
	message string
}

// preparationCodes is every code the preparation path reports for its own
// failures, with its owner and its fixed message. Catalog failures keep the
// catalog's code and message.
var preparationCodes = map[string]preparationCode{
	"invalid_version_selector":    {preparationOwnerProfile, "The version chosen for this component is not valid."},
	"service_identity_incomplete": {preparationOwnerProfile, "The saved version of this service has no image digest."},
	"platform_unsupported":        {preparationOwnerProfile, "Tools cannot be installed for this server's platform."},
	"default_pins_unusable":       {preparationOwnerProfile, "The versions shipped with this release cannot be prepared."},
	"resolution_identity_failed":  {preparationOwnerProfile, "The resolved versions could not be identified."},
	"catalog_target_limit":        {preparationOwnerProfile, "Too many version lookups failed for this component."},
	"preparation_timeout":         {preparationOwnerProfile, "Preparing this profile took too long."},
	"preparation_internal":        {preparationOwnerProfile, "Preparing this profile failed unexpectedly."},
	"store_unavailable":           {preparationOwnerInfrastructure, "The profile database could not be used."},
	"unit_base_unavailable":       {preparationOwnerInfrastructure, "The sandbox base image is unavailable."},
	"repository_unavailable":      {preparationOwnerInfrastructure, "The worker has no profile repository."},
}

// ErrCatalogTargetLimit is returned when a catalog cannot record another
// failed lookup target or grow its saved state.
var ErrCatalogTargetLimit = errors.New("component catalog target limit reached")

// PreparationError is a classified failure on the profile preparation path:
// a code, the stage, the component ("kind:id") when one caused it, and a fixed
// message. The wrapped error is never shown, stored or logged as text.
type PreparationError struct {
	Code      string
	Stage     string
	Component string
	Owner     string
	Message   string
	Err       error
}

func (e *PreparationError) Error() string {
	text := "profile preparation " + e.Stage + ": " + e.Code
	if e.Component != "" {
		text += " (" + e.Component + ")"
	}
	return text
}
func (e *PreparationError) Unwrap() error                { return e.Err }
func (e *PreparationError) DiagnosticReasonCode() string { return e.Code }

func preparationError(code, stage, component string, err error) *PreparationError {
	known, ok := preparationCodes[code]
	if !ok {
		code, known = "preparation_internal", preparationCodes["preparation_internal"]
	}
	return &PreparationError{Code: code, Stage: stage, Component: component, Owner: known.owner, Message: known.message, Err: err}
}

// preparationStoreError classifies a failed repository call. A deadline is the
// attempt's own time limit; cancellation is shutdown and is never recorded.
func preparationStoreError(stage, component string, err error) error {
	var classified *PreparationError
	if err == nil || errors.As(err, &classified) || errors.Is(err, context.Canceled) {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return preparationError("preparation_timeout", stage, component, err)
	}
	if errors.Is(err, ErrCatalogTargetLimit) {
		return preparationError("catalog_target_limit", stage, component, err)
	}
	return preparationError("store_unavailable", stage, component, err)
}

// catalogPreparationError reports a catalog's own failure for one component.
func catalogPreparationError(component string, failure *CatalogFailure) *PreparationError {
	e := &PreparationError{Code: "catalog_failed", Stage: preparationStageResolving, Component: component, Owner: preparationOwnerCatalog,
		Message: "Versions could not be refreshed."}
	if failure != nil && failure.Code != "" {
		e.Code = failure.Code
		if failure.Message != "" {
			e.Message = failure.Message
		}
	}
	return e
}

// classifyPreparationError gives every failure of a pass a code. An error no
// site classified is preparation_internal, which the guard test refuses.
func classifyPreparationError(err error) *PreparationError {
	var classified *PreparationError
	if errors.As(err, &classified) {
		return classified
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return preparationError("preparation_timeout", "", "", err)
	}
	return preparationError("preparation_internal", "", "", err)
}

// ProfilePreparationFailureRepository persists the worker's own failure record.
// Both writes are fenced on the profile revision, its Retry intent (sequence
// and pending flag) and the failure record the worker read, so a concurrent
// edit, Retry or newer record wins.
type ProfilePreparationFailureRepository interface {
	RecordProfilePreparationFailureCAS(ctx context.Context, profile environment.Profile, failure environment.PreparationFailure, consumeRetry bool) (bool, error)
	ClearProfilePreparationFailureCAS(ctx context.Context, profile environment.Profile) (bool, error)
}

// preparationLog keeps the last logged failure of each profile, so a failure
// another record already owns is logged when it changes, not every pass.
type preparationLog struct {
	mu   sync.Mutex
	last map[string]string
}

func (l *preparationLog) changed(profile, signature string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last == nil {
		l.last = map[string]string{}
	}
	if l.last[profile] == signature {
		return false
	}
	l.last[profile] = signature
	return true
}

func (l *preparationLog) forget(profile string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.last, profile)
}

// preparationBackingOff reports whether the profile's own failure record
// still holds its next attempt back.
func preparationBackingOff(profile environment.Profile, now time.Time) bool {
	f := profile.PreparationFailureFor()
	return f != nil && now.Before(f.NextAttemptAt)
}

// finishPreparationAttempt records the outcome of one profile attempt. A
// profile-owned failure is persisted with its backoff and consumes the Retry
// that started it; other failures are logged when they change. Only a real
// outcome, a target recorded or found recorded, clears the record. A pending
// catalog decides nothing: the record, its attempt count and the log stay.
// Shutdown records nothing.
func (w *Worker) finishPreparationAttempt(ctx context.Context, profile environment.Profile, recorded bool, err error) {
	if ctx.Err() != nil || err == nil && !recorded {
		return
	}
	repository, persistent := w.repository.(ProfilePreparationFailureRepository)
	now := w.now().UTC()
	if err == nil {
		w.preparationLog.forget(profile.ID)
		if profile.PreparationFailure != nil && persistent {
			if _, clearErr := repository.ClearProfilePreparationFailureCAS(ctx, profile); clearErr != nil && ctx.Err() == nil {
				failure := classifyPreparationError(preparationStoreError(preparationStageTarget, "", clearErr))
				slog.Warn("profile preparation failure could not be cleared", preparationFailureLogAttrs(profile, failure, nil)...)
			}
		}
		return
	}
	failure := classifyPreparationError(err)
	if failure.Owner != preparationOwnerProfile || !persistent {
		if w.preparationLog.changed(profile.ID, failure.Owner+"/"+failure.Stage+"/"+failure.Code+"/"+failure.Component) {
			slog.Warn("profile preparation attempt failed", preparationFailureLogAttrs(profile, failure, nil)...)
		}
		return
	}
	attempts := int64(1)
	if previous := profile.PreparationFailureFor(); previous != nil {
		attempts = previous.Attempts + 1
	}
	record := environment.PreparationFailure{Definition: profile.TargetDefinition().PublicationDefinition(), RetrySequence: profile.RetrySequence,
		Code: failure.Code, Stage: failure.Stage, Component: failure.Component, Message: failure.Message, Attempts: attempts,
		FailedAt: now, NextAttemptAt: now.Add(ProfilePreparationRetryDelay(attempts))}
	// A profile-owned Retry is otherwise consumed only after a successful
	// resolution; the failed attempt it started consumes it here.
	consumeRetry := profile.RetryRequested && len(profile.RetryCatalogGenerations) == 0
	applied, recordErr := repository.RecordProfilePreparationFailureCAS(ctx, profile, record, consumeRetry)
	w.preparationLog.forget(profile.ID)
	attrs := preparationFailureLogAttrs(profile, failure, &record)
	if recordErr != nil || !applied {
		attrs = append(attrs, "recorded", false)
	}
	slog.Warn("profile preparation attempt failed", attrs...)
}

func preparationFailureLogAttrs(profile environment.Profile, failure *PreparationError, record *environment.PreparationFailure) []any {
	attrs := []any{"event", "environment_profile_preparation_failed", "outcome", "failed", "profile", profile.ID,
		"error_code", failure.Code, "stage", failure.Stage, "failure_owner", failure.Owner}
	if failure.Component != "" {
		attrs = append(attrs, "component", failure.Component)
	}
	if record != nil {
		attrs = append(attrs, "attempt", record.Attempts, "next_attempt_at", record.NextAttemptAt)
	}
	return append(attrs, preparationCauseAttrs(failure.Err)...)
}

// preparationCauseAttrs adds the safe facts of the wrapped cause under their
// own keys, so they never replace the failure's code and stage.
func preparationCauseAttrs(err error) []any {
	if err == nil {
		return nil
	}
	attrs := []any{"cause_type", fmt.Sprintf("%T", err)}
	facts := profilePreparationFailureLogAttrs(err)
	for i := 0; i+1 < len(facts); i += 2 {
		key, _ := facts[i].(string)
		switch key {
		case "error_code":
			key = "cause_code"
		case "stage":
			key = "cause_stage"
		}
		attrs = append(attrs, key, facts[i+1])
	}
	return attrs
}

// componentDisplayName turns "kind:id" into the component's product name.
func componentDisplayName(component string) string {
	kind, id, ok := strings.Cut(component, ":")
	if !ok || id == "" {
		return ""
	}
	return componentMetadata(ServiceConfig{}.ComponentKey(kind, id).ID, kind).Name
}

// ProjectPreparationFailure shows the profile's own failure record until a
// real outcome clears it. Ready and failed projections, which already carry
// their own outcome, are kept. Once the next attempt is due (it may be waiting
// on a catalog refresh), no next attempt time is shown. It runs before
// PublicAt, so admission sees the same next attempt.
//
// An unknown projection (the builder is not responding, or is resuming after
// an expired claim) keeps its state and reason: no live worker is about to
// try again. Only the record's attempt count and failure time are added.
func ProjectPreparationFailure(profile environment.Profile, now time.Time) environment.Profile {
	f := profile.PreparationFailureFor()
	if f == nil || profile.Preparation == nil || profile.Preparation.State == "ready" || profile.Preparation.State == "failed" {
		return profile
	}
	p := *profile.Preparation
	failedAt, next := f.FailedAt, f.NextAttemptAt
	if p.State == "unknown" {
		p.Attempt, p.FailedAt = f.Attempts, &failedAt
		profile.Preparation = &p
		return profile
	}
	p.State, p.ReasonCode, p.Reason = "retry_wait", f.Code, f.Message
	p.Component = componentDisplayName(f.Component)
	p.SelectorKind = selectorKindOf(profile.TargetDefinition(), f.Component)
	p.Attempt, p.NextAttemptAt, p.FailedAt, p.LastProgressAt = f.Attempts, nil, &failedAt, &failedAt
	if now.Before(next) {
		p.NextAttemptAt = &next
	}
	p.Source = ""
	p.CanRetry = !profile.RetryRequested
	profile.Preparation = &p
	return profile
}

// selectorKindOf returns how the definition selects the component ("kind:id"),
// so the owner is not told to pin a version that is already pinned.
func selectorKindOf(definition environment.Definition, component string) string {
	kind, id, _ := strings.Cut(component, ":")
	switch kind {
	case "tools":
		for _, choice := range definition.Tools {
			if choice.ID == id {
				return string(choice.Selector.Kind)
			}
		}
	case "services":
		for _, choice := range definition.Services {
			if choice.ID == id {
				return string(choice.Selector.Kind)
			}
		}
	case "browser":
		if definition.Browser != nil && definition.Browser.ID == id {
			return string(definition.Browser.Selector.Kind)
		}
	}
	return ""
}
