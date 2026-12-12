package tools

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// Service image prefetch reports and never gates. A profile is published
// without it, and session start keeps its own recheck and pull. The schedule
// lives in memory and restarts with the Worker; the stored report is written
// for display and is never read back by any decision.
const (
	ServiceImageAvailable          = "available"
	ServiceImagePulling            = "pulling"
	ServiceImageWaitingForDownload = "waiting_for_download"
	ServiceImageWaiting            = "waiting"
	ServiceImageBlocked            = "blocked"
	ServiceImageUnknown            = "unknown"
)

const (
	serviceImagePullTimeout = 2 * time.Minute
	// A cache inspection is one local Engine read. A hung one fails at this
	// deadline instead of holding every later observation.
	serviceImageInspectTimeout = 15 * time.Second
	// An available image is inspected again after this, so an evicted image
	// is noticed and downloaded again before a session needs it.
	serviceImageRecheck       = 30 * time.Second
	serviceImageReportRefresh = 30 * time.Second
	// An idle Worker lists the profiles again within this, so the first
	// service of a newly added profile is noticed without a scan per tick.
	serviceImageDiscovery = 5 * time.Second
	// ServiceImageReportLiveWindow is the oldest report a reader shows. A
	// healthy Worker writes just before and after every download, and
	// rewrites an unchanged report every serviceImageReportRefresh (a pass
	// runs at least every serviceImageDiscovery), so its report is never
	// older than the longest download plus one refresh.
	ServiceImageReportLiveWindow = serviceImagePullTimeout + serviceImageReportRefresh
	// The stored report is bounded; the store validator enforces the same limit.
	ServiceImageReportLimit = 64
)

// Reason codes of the Worker's own outcomes.
const (
	ServiceRegistryRateLimited  = "service_registry_rate_limited"
	serviceRegistryUnavailable  = "service_registry_unavailable"
	serviceRegistryWait         = "service_registry_wait"
	serviceImageInspectFailed   = "service_image_inspection_failed"
	serviceImagePlatformCode    = "image_platform_mismatch"
	serviceImageUnavailableCode = "service_image_unavailable"
)

// ServiceImageObservation is the latest outcome for one frozen service image
// and platform, shared by every profile that needs that digest.
type ServiceImageObservation struct {
	Service       string     `bson:"service" json:"service"`
	Version       string     `bson:"version" json:"version"`
	Image         string     `bson:"image" json:"image"`
	Platform      string     `bson:"platform" json:"platform"`
	State         string     `bson:"state" json:"state"`
	ReasonCode    string     `bson:"reason_code,omitempty" json:"reason_code,omitempty"`
	Reason        string     `bson:"reason,omitempty" json:"reason,omitempty"`
	NextAttemptAt *time.Time `bson:"next_attempt_at,omitempty" json:"next_attempt_at,omitempty"`
	ObservedAt    time.Time  `bson:"observed_at" json:"observed_at"`
}

// ServiceImageReport is the optional service_images field of the Worker state
// document, scoped to the Worker instance that wrote it.
type ServiceImageReport struct {
	InstanceID string                    `bson:"instance_id"`
	UpdatedAt  time.Time                 `bson:"updated_at"`
	Images     []ServiceImageObservation `bson:"images"`
}

type serviceImageReporter interface {
	RecordServiceImageReport(context.Context, ServiceImageReport) error
}

type serviceImageNeed struct {
	key      string
	service  environment.Service
	platform string
}

type serviceImageEntry struct {
	failures    int64
	due         time.Time
	observation ServiceImageObservation
}

type serviceImagePrefetch struct {
	// pass admits one prefetch pass, and so one Worker pull, at a time.
	pass    sync.Mutex
	entries map[string]*serviceImageEntry
	order   []string
	// registryWait holds every download back after the registry itself
	// asked to wait. Cached images are still inspected and used meanwhile.
	registryWait   time.Time
	registryLimits int64
	reported       []ServiceImageObservation
	reportedAt     time.Time
}

// serviceImageNeeds lists the frozen service images of every active profile
// once per digest and platform, in preparation order. Both the release that
// admission authorizes, which may be a legacy one, and a pending one are
// included.
func serviceImageNeeds(profiles []environment.Profile, now time.Time) []serviceImageNeed {
	var needs []serviceImageNeed
	seen := map[string]bool{}
	for _, profile := range profiles {
		_, admitted := profile.Admit(now)
		for _, release := range []*environment.Resolution{profile.DesiredComposition(), admitted} {
			if release == nil {
				continue
			}
			for _, service := range release.Services {
				key := service.Image + " " + release.Platform
				if service.Image == "" || seen[key] {
					continue
				}
				seen[key] = true
				needs = append(needs, serviceImageNeed{key: key, service: service, platform: release.Platform})
			}
		}
	}
	return needs
}

// prefetchServiceImages inspects every needed image whose recheck is due and
// downloads at most one missing image. It runs beside profile publication and
// returns when the next pass is worth running; the supervisor keeps that time
// in memory.
func (w *Worker) prefetchServiceImages(ctx context.Context) time.Time {
	if w.config.ServiceImages == nil || !w.serviceImages.pass.TryLock() {
		return time.Time{}
	}
	defer w.serviceImages.pass.Unlock()
	needs, ok := w.listServiceImageNeeds(ctx)
	if !ok {
		return w.serviceImages.nextPass(w.now().UTC())
	}
	missing, ok := w.inspectServiceImages(ctx, needs)
	if !ok {
		return time.Time{}
	}
	if len(missing) > 0 && !w.serviceImages.registryWaiting(w.now().UTC()) {
		if !w.downloadServiceImage(ctx, missing[0]) {
			return time.Time{}
		}
		missing = missing[1:]
	}
	w.serviceImages.postpone(missing, w.now().UTC())
	w.reportServiceImages(ctx)
	return w.serviceImages.nextPass(w.now().UTC())
}

// nextPass is the earliest due image, or the discovery bound if that is
// sooner. A missing image still waiting for its download is due already, so
// the next ordinary poll fetches it.
func (s *serviceImagePrefetch) nextPass(now time.Time) time.Time {
	next := now.Add(serviceImageDiscovery)
	for _, key := range s.order {
		if due := s.entries[key].due; due.Before(next) {
			next = due
		}
	}
	return next
}

func (w *Worker) listServiceImageNeeds(ctx context.Context) ([]serviceImageNeed, bool) {
	profiles, ok := w.repository.(interface {
		ListDesiredEnvironmentProfiles(context.Context) ([]environment.Profile, error)
	})
	if !ok {
		return nil, false
	}
	listed, err := profiles.ListDesiredEnvironmentProfiles(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("Service images could not be listed", "error", err)
		}
		return nil, false
	}
	needs := serviceImageNeeds(listed, w.now().UTC())
	w.serviceImages.track(needs)
	return needs, true
}

// inspectServiceImages checks each image whose recheck is due and returns
// the missing ones in preparation order.
func (w *Worker) inspectServiceImages(ctx context.Context, needs []serviceImageNeed) ([]serviceImageNeed, bool) {
	var missing []serviceImageNeed
	for _, need := range needs {
		entry := w.serviceImages.entries[need.key]
		now := w.now().UTC()
		if now.Before(entry.due) {
			continue
		}
		inspect, cancel := context.WithTimeout(ctx, serviceImageInspectTimeout)
		err := w.config.ServiceImages.MaterializeCached(inspect, need.service, need.platform)
		cancel()
		// The outcome and its retry time count from when the check ended,
		// which can be up to the inspection deadline later.
		now = w.now().UTC()
		if ctx.Err() != nil {
			return nil, false
		}
		switch {
		case err == nil:
			entry.succeed(now)
		case appRuntime.ProvisioningReason(err) == appRuntime.ServiceImagePrefetchMissing:
			missing = append(missing, need)
			entry.observe(ServiceImageWaitingForDownload, "", "", nil, now)
		case errors.Is(err, appRuntime.ErrCachedImagePlatform):
			code, reason, _, _ := classifyServiceImageFailure(err)
			entry.fail(now, code, reason, 0, true)
		default:
			entry.fail(now, serviceImageInspectFailed, "The Docker Engine could not be checked for this service image.", 0, false)
			slog.Warn("Service image inspection failed", "image", need.service.Image, "error", err)
		}
	}
	return missing, true
}

// downloadServiceImage records "pulling" before the call, then its outcome.
func (w *Worker) downloadServiceImage(ctx context.Context, need serviceImageNeed) bool {
	entry := w.serviceImages.entries[need.key]
	entry.observe(ServiceImagePulling, "", "", nil, w.now().UTC())
	w.reportServiceImages(ctx)
	pull, cancel := context.WithTimeout(ctx, serviceImagePullTimeout)
	err := w.config.ServiceImages.Materialize(pull, need.service, need.platform)
	cancel()
	if ctx.Err() != nil {
		return false
	}
	now := w.now().UTC()
	if err == nil {
		entry.succeed(now)
		w.serviceImages.registryLimits, w.serviceImages.registryWait = 0, time.Time{}
		return true
	}
	code, reason, retryAfter, blocked := classifyServiceImageFailure(err)
	entry.fail(now, code, reason, retryAfter, blocked)
	// Only the registry's own limit holds the other digests back. Credential,
	// digest and platform failures stay with their digest.
	if code == ServiceRegistryRateLimited || code == serviceRegistryUnavailable && retryAfter > 0 {
		s := &w.serviceImages
		s.registryLimits++
		s.registryWait = now.Add(UpstreamRetryDelay(s.registryLimits, retryAfter))
	}
	slog.Warn("Service image download failed", "image", need.service.Image, "reason_code", code, "error", err)
	return true
}

func (s *serviceImagePrefetch) track(needs []serviceImageNeed) {
	if s.entries == nil {
		s.entries = map[string]*serviceImageEntry{}
	}
	wanted := make(map[string]bool, len(needs))
	s.order = s.order[:0]
	for _, need := range needs {
		wanted[need.key] = true
		s.order = append(s.order, need.key)
		if _, exists := s.entries[need.key]; !exists {
			s.entries[need.key] = &serviceImageEntry{observation: ServiceImageObservation{Service: need.service.ID,
				Version: need.service.Version, Image: need.service.Image, Platform: need.platform, State: ServiceImageUnknown}}
		}
	}
	for key := range s.entries {
		if !wanted[key] {
			delete(s.entries, key)
		}
	}
}

// reportServiceImages stores the observation when it changed, and refreshes
// an unchanged one periodically. A failed write is logged and changes no
// decision.
func (w *Worker) reportServiceImages(ctx context.Context) {
	reporter, ok := w.repository.(serviceImageReporter)
	if !ok {
		return
	}
	s := &w.serviceImages
	images := s.snapshot()
	now := w.now().UTC()
	if s.reported != nil && slices.EqualFunc(images, s.reported, sameServiceImageObservation) && now.Sub(s.reportedAt) < serviceImageReportRefresh {
		return
	}
	bounded, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	err := reporter.RecordServiceImageReport(bounded, ServiceImageReport{InstanceID: w.id, UpdatedAt: now, Images: images})
	if err != nil && ctx.Err() == nil {
		slog.Warn("Service image observation could not be stored", "error", err)
	}
	// A write refused because this Worker does not own the state yet (its
	// first heartbeat has not claimed it, or a predecessor's has not aged
	// out) stays unacknowledged: the next pass, paced as always, publishes
	// it once ownership is established. Any other failed write is tried
	// again on the next change or refresh, not on every pass.
	if errors.Is(err, ErrWorkerOwnership) {
		return
	}
	s.reported, s.reportedAt = images, now
}
