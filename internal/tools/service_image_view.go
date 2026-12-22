package tools

import (
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
)

// WorkerLiveWindow is how long a Worker heartbeat counts as live for the
// preparation views and the queue's Worker health.
const WorkerLiveWindow = 30 * time.Second

// ProjectServiceImages joins the services of the release that admission
// authorizes, or of the desired release while none is admitted, with the live
// Worker's report. It runs after either preparation projection and changes
// nothing that projection decided.
func ProjectServiceImages(profile environment.Profile, report *ServiceImageReport, worker WorkerState, now time.Time) []environment.ServiceImageStatus {
	release := ServiceImageRelease(profile, now)
	if release == nil || len(release.Services) == 0 {
		return nil
	}
	live := LiveServiceImages(report, worker, now)
	statuses := make([]environment.ServiceImageStatus, 0, len(release.Services))
	for _, service := range release.Services {
		status := environment.ServiceImageStatus{ID: service.ID, Version: service.Version, Image: service.Image, State: ServiceImageUnknown}
		for _, observed := range live {
			if observed.Image == service.Image && observed.Platform == release.Platform {
				status.State, status.ReasonCode, status.Reason, status.NextAttemptAt = observed.State, observed.ReasonCode, observed.Reason, observed.NextAttemptAt
				if observed.State != ServiceImageUnknown {
					at := observed.ObservedAt
					status.ObservedAt = &at
				}
				break
			}
		}
		statuses = append(statuses, status)
	}
	return statuses
}

// ServiceImageRelease is the release whose service images matter now: the one
// sessions start from, else the one being prepared.
func ServiceImageRelease(profile environment.Profile, now time.Time) *environment.Resolution {
	if _, admitted := profile.Admit(now); admitted != nil {
		return admitted
	}
	return profile.DesiredComposition()
}

// LiveServiceImages returns the report only while the Worker that wrote it is
// the live Worker and keeps writing it. Anything else is unknown, never an
// old Worker's state or a state the live Worker could not store again.
func LiveServiceImages(report *ServiceImageReport, worker WorkerState, now time.Time) []ServiceImageObservation {
	if report == nil || report.InstanceID == "" || report.InstanceID != worker.InstanceID ||
		worker.HeartbeatAt.IsZero() || now.Sub(worker.HeartbeatAt) > WorkerLiveWindow ||
		now.Sub(report.UpdatedAt) > ServiceImageReportLiveWindow {
		return nil
	}
	return report.Images
}

// PublicServiceImages is the queue view of the live Worker's observations.
func PublicServiceImages(report *ServiceImageReport, worker WorkerState, now time.Time) []environment.ServiceImageStatus {
	live := LiveServiceImages(report, worker, now)
	statuses := make([]environment.ServiceImageStatus, 0, len(live))
	for _, observed := range live {
		at := observed.ObservedAt
		statuses = append(statuses, environment.ServiceImageStatus{ID: observed.Service, Version: observed.Version, Image: observed.Image,
			State: observed.State, ReasonCode: observed.ReasonCode, Reason: observed.Reason, NextAttemptAt: observed.NextAttemptAt, ObservedAt: &at})
	}
	return statuses
}
