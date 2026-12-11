package session

import "github.com/koltsovdev/pandbox/internal/environment"

// Service start marks on a profile observe launches. They are projected from
// sandboxes the viewer owns, so another user's sandbox never shows through,
// and nothing is stored or scheduled for them.
const (
	ServiceStartStarted    = "started"
	ServiceStartFailed     = "failed"
	ServiceStartNotChecked = "not_checked"
)

// MarkServiceStarts sets each service image's last start from records of
// the same profile and release. A service matches by ID, image digest and
// mode; the latest start or failure wins. A record of another release, an
// older one finishing late included, never marks this one. Only a sandbox
// where Retry is open now marks it (serviceRetryOpen, the condition Retry
// itself checks): the mark points the viewer to Retry in that sandbox. A
// sandbox still starting, failed, incompatible, closing or deleted marks
// nothing.
func MarkServiceStarts(statuses []environment.ServiceImageStatus, profileID string, release *environment.Resolution, records []Record) []environment.ServiceImageStatus {
	if release == nil || len(statuses) == 0 {
		return statuses
	}
	releaseID := release.ReleaseID()
	marked := append([]environment.ServiceImageStatus(nil), statuses...)
	for index := range marked {
		status := &marked[index]
		mark := &environment.ServiceStartMark{Outcome: ServiceStartNotChecked}
		want, ok := releaseService(release, status.ID)
		if ok && want.Image == status.Image {
			for _, record := range records {
				if record.ProfileID != profileID || record.ReleaseID != releaseID || record.Environment == nil || !serviceRetryOpen(record) {
					continue
				}
				if started := recordServiceStart(record, want); started != nil && (mark.At == nil || started.At.After(*mark.At)) {
					mark = started
				}
			}
		}
		status.LastStart = mark
	}
	return marked
}

func releaseService(release *environment.Resolution, id string) (environment.Service, bool) {
	for _, service := range release.Services {
		if service.ID == id {
			return service, true
		}
	}
	return environment.Service{}, false
}

// recordServiceStart is the start outcome a sandbox holds for the service,
// or nil while it is still starting or when it ran another image or mode.
func recordServiceStart(record Record, want environment.Service) *environment.ServiceStartMark {
	ran, ok := releaseService(record.Environment, want.ID)
	if !ok || ran.Image != want.Image || ran.MongoMode != want.MongoMode {
		return nil
	}
	for _, step := range record.Lifecycle.Provision.Spec.ServiceSteps {
		if step.ID != want.ID {
			continue
		}
		switch {
		case step.StartFailure != nil:
			failure := step.StartFailure
			at := failure.At.UTC()
			return &environment.ServiceStartMark{Outcome: ServiceStartFailed, Stage: failure.Stage, ReasonCode: failure.ReasonCode, ExitCode: cloneInt(failure.ExitCode), At: &at}
		case step.StartedAt != nil:
			at := step.StartedAt.UTC()
			return &environment.ServiceStartMark{Outcome: ServiceStartStarted, At: &at}
		}
	}
	return nil
}

// ServiceStartSessions bounds how many of the viewer's newest sandboxes of a
// release are read for its marks.
const ServiceStartSessions = 8
