package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

const (
	preparationCatalogConcurrency = 2
	foregroundProfilePreparation  = 0
)

type preparationRegistryResult struct {
	next  time.Time
	retry bool
}

// The dispatcher owns the in-process limits. The store still owns leases,
// progress, and recovery, including admission to the installation-wide slot.
func (w *Worker) runPreparationSupervisor(ctx context.Context) {
	w.retireUnusedPrewarms(ctx)
	poll := time.NewTicker(w.config.PollEvery)
	defer poll.Stop()
	var jobs sync.WaitGroup
	defer jobs.Wait()

	capacityDone := make(chan bool, 1)
	buildDone := make(chan struct{}, 1)
	cleanupDone := make(chan struct{}, 1)
	verificationDone := make(chan struct{}, 1)
	inputDone := make(chan struct{}, 1)
	prefetchDone := make(chan time.Time, 1)
	registryDone := make(chan preparationRegistryResult, 1)
	profileDone := make(chan int, 2)
	catalogClaims := make(chan []ComponentCatalog, 1)
	catalogDone := make(chan struct{}, preparationCatalogConcurrency)
	var observing, building, refreshing, claiming, cleaning, verifying, preparingInput, prefetching bool
	var profileActive [2]bool
	var nextProfile [2]time.Time
	var nextRegistry, nextPrefetch time.Time
	refreshBefore := w.now().UTC().Truncate(time.Millisecond)
	discovering := 0

	claimCatalogs := func() {
		if claiming || ctx.Err() != nil {
			return
		}
		claiming = true
		free := preparationCatalogConcurrency - discovering
		jobs.Go(func() { catalogClaims <- w.claimPreparationCatalogs(ctx, free) })
	}
	pollWork := func() {
		now := w.now().UTC()
		if !observing {
			observing = true
			jobs.Go(func() { capacityDone <- w.observeBuildCapacity(ctx) })
		}
		if !cleaning {
			cleaning = true
			jobs.Go(func() {
				_ = w.MaintainArtifacts(ctx)
				cleanupDone <- struct{}{}
			})
		}
		if !verifying {
			verifying = true
			jobs.Go(func() {
				if _, err := w.verifyRequestedArtifact(ctx); err != nil && ctx.Err() == nil {
					slog.WarnContext(ctx, "Artifact verification maintenance failed", "error", err)
				}
				verificationDone <- struct{}{}
			})
		}
		if w.config.UnitVolumes && !preparingInput {
			preparingInput = true
			jobs.Go(func() {
				if err := w.freezeNextToolUnit(ctx); err != nil && ctx.Err() == nil {
					slog.WarnContext(ctx, "Tool inputs could not be frozen", "error", err)
				}
				inputDone <- struct{}{}
			})
		}
		// Service image downloads run beside profile publication, never
		// inside it, so a held pull cannot delay any profile. An idle pass
		// waits for its next due image or the discovery bound.
		if w.config.UnitVolumes && w.config.ServiceImages != nil && !prefetching && !now.Before(nextPrefetch) {
			prefetching = true
			jobs.Go(func() { prefetchDone <- w.prefetchServiceImages(ctx) })
		}
		if !refreshing && !now.Before(nextRegistry) {
			refreshing = true
			jobs.Go(func() { registryDone <- w.refreshPreparationRegistry(ctx) })
		}
		// Each class gets a bounded source worker. A slow Latest freeze
		// never takes the worker reserved for an explicit request.
		for class := range profileActive {
			if !profileActive[class] && !now.Before(nextProfile[class]) {
				profileActive[class] = true
				jobs.Go(func() {
					w.prepareProfiles(ctx, class)
					profileDone <- class
				})
			}
		}
		// Avoid discovery against a stale registry while a refresh is due.
		if !refreshing {
			claimCatalogs()
		}
	}

	if ctx.Err() == nil {
		pollWork()
	}
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-poll.C:
			pollWork()
		case available := <-capacityDone:
			observing = false
			if available && !building && ctx.Err() == nil {
				building = true
				jobs.Go(func() {
					_ = w.BuildOne(ctx)
					buildDone <- struct{}{}
				})
			}
		case <-buildDone:
			building = false
		case <-cleanupDone:
			cleaning = false
		case <-verificationDone:
			verifying = false
		case <-inputDone:
			preparingInput = false
		case nextPrefetch = <-prefetchDone:
			prefetching = false
		case result := <-registryDone:
			nextRegistry = result.next
			if !result.retry && ctx.Err() == nil {
				cutoff := refreshBefore
				refreshBefore = time.Time{}
				jobs.Go(func() { w.refreshRegistry(ctx, cutoff) })
			}
			refreshing = false
			if ctx.Err() == nil {
				pollWork()
			}
		case class := <-profileDone:
			profileActive[class] = false
			nextProfile[class] = w.now().Add(w.config.PollEvery)
		case claims := <-catalogClaims:
			claiming = false
			for _, claim := range claims {
				discovering++
				jobs.Go(func() {
					w.discoverComponent(ctx, claim)
					catalogDone <- struct{}{}
				})
			}
		case <-catalogDone:
			discovering--
			if !refreshing {
				claimCatalogs()
			}
		}
	}
}

func (w *Worker) retireUnusedPrewarms(ctx context.Context) {
	repository, ok := w.repository.(interface{ RetireUnusedPrewarms(context.Context) error })
	if !ok {
		return
	}
	bounded, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	if err := repository.RetireUnusedPrewarms(bounded); err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "Previous speculative builds could not be retired", "error", err)
	}
}

// MaintainArtifacts advances cleanup and retention independently of build admission.
func (w *Worker) MaintainArtifacts(ctx context.Context) error {
	_, cleanupErr := w.cleanupOne(ctx)
	_, retentionErr := w.retainOne(ctx)
	var unitErr error
	if w.config.UnitVolumes {
		unitErr = w.retainToolUnit(ctx)
	}
	return errors.Join(cleanupErr, retentionErr, unitErr)
}

func (w *Worker) observeBuildCapacity(ctx context.Context) bool {
	if repository, ok := w.repository.(PreparationWorkerRepository); ok {
		if err := repository.ObservePreparationCapacity(ctx); err != nil {
			if ctx.Err() == nil {
				slog.Warn("Preparation worker observation failed", "error", err)
			}
			return false
		}
	}
	return true
}

func (w *Worker) refreshPreparationRegistry(ctx context.Context) preparationRegistryResult {
	refresh, stop := context.WithTimeout(ctx, CatalogHTTPTimeout)
	err := w.publishMiseRegistry(refresh)
	stop()
	w.recordRegistryObservation(ctx, w.condition(err, w.now().UTC(), w.config.RefreshEvery+30*time.Second))
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			slog.Warn("component registry refresh failed", "error", err)
		}
		return preparationRegistryResult{next: w.now().Add(10 * time.Second), retry: true}
	}
	// A refresh also collects images whose last root went away.
	w.requestRetention(ctx, "catalog_refresh")
	return preparationRegistryResult{next: w.now().Add(w.config.RefreshEvery)}
}

func (w *Worker) prepareProfiles(ctx context.Context, class int) {
	err := w.reconcileComponentProfiles(ctx, class == foregroundProfilePreparation)
	if err == nil || ctx.Err() != nil || errors.Is(err, context.Canceled) {
		if err == nil {
			w.preparationLog.forget(fmt.Sprint("pass:", class))
		}
		return
	}
	// A pass-wide failure repeats every pass; log it when it changes.
	failure := classifyPreparationError(err)
	if w.preparationLog.changed(fmt.Sprint("pass:", class), failure.Stage+"/"+failure.Code) {
		attrs := []any{"event", "environment_profile_pass_failed", "outcome", "failed", "error_code", failure.Code, "stage", failure.Stage, "failure_owner", failure.Owner}
		slog.Warn("profile reconciliation failed", append(attrs, preparationCauseAttrs(failure.Err)...)...)
	}
}

func (w *Worker) claimPreparationCatalogs(ctx context.Context, free int) []ComponentCatalog {
	if err := w.completeRequestedReconcile(ctx); err != nil && ctx.Err() == nil &&
		!errors.Is(err, ErrCatalogPending) && !errors.Is(err, ErrCatalogUnavailable) {
		slog.WarnContext(ctx, "Default profile reconcile could not be completed", "error", err)
	}
	var claims []ComponentCatalog
	for range free {
		claim, ok, err := w.claimComponent(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Warn("component claim failed", "error", err)
		}
		if err != nil || !ok {
			break
		}
		claims = append(claims, claim)
	}
	return claims
}
