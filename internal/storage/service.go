package storage

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Repository is the store the Manager reads and writes for the page.
type Repository interface {
	StorageState(context.Context) (State, bool, error)
	StatisticsStorageState(context.Context) (State, bool, error)
	StatisticsStorageVersion(context.Context) (StatisticsVersion, error)
	RequestStorageMeasurement(context.Context) error
	UpdateStorageSettings(context.Context, int64, Settings) (Settings, error)
	StorageImages(context.Context, string, int) ([]ImageRecord, error)
	RequestManualEviction(context.Context, string, int64, string) error
}

// Service serves the stored measurement and queues refreshes and removals.
// It never measures: requests return at once with the last snapshot.
type Service struct {
	Repository Repository
	// EngineID is the Engine this installation is bound to; a snapshot of
	// another Engine is not current.
	EngineID string
	Now      func() time.Time
}

// Freshness states.
const (
	FreshnessNone    = "none"
	FreshnessCurrent = "current"
	FreshnessStale   = "stale"
)

// View is what the page shows: the last snapshot with its freshness, the
// state of the refresh and the settings.
type View struct {
	Snapshot       *Snapshot       `json:"snapshot"`
	Breakdown      *DiskAccounting `json:"breakdown,omitempty"`
	BreakdownStale bool            `json:"breakdown_stale,omitempty"`
	Freshness      Freshness       `json:"freshness"`
	Refresh        Refresh         `json:"refresh"`
	Settings       Settings        `json:"settings"`
}

// Freshness describes the result of the last successful measurement.
// AgeSeconds measures the time since the snapshot was observed.
type Freshness struct {
	State      string   `json:"state"`
	Reasons    []string `json:"reasons,omitempty"`
	AgeSeconds *int64   `json:"age_seconds,omitempty"`
}

// Refresh is the state of measurement requests. Pending means a request is
// not answered yet: a measurement may be running or waiting for the pause
// between measurements, or no worker may be running.
type Refresh struct {
	Pending           bool       `json:"pending"`
	Failure           *Failure   `json:"last_failure,omitempty"`
	State             string     `json:"state,omitempty"`
	Reason            string     `json:"reason,omitempty"`
	RequestedAt       *time.Time `json:"requested_at,omitempty"`
	NotBefore         *time.Time `json:"not_before,omitempty"`
	RequestedRevision int64      `json:"requested_revision"`
	CompletedRevision int64      `json:"completed_revision"`
}

func (s Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// View returns the stored state without waiting for any measurement.
func (s Service) View(ctx context.Context) (View, error) {
	state, _, err := s.Repository.StorageState(ctx)
	if err != nil {
		return View{}, err
	}
	return s.view(state), nil
}

func (s Service) view(state State) View {
	v := View{Snapshot: state.Snapshot, Settings: state.Settings, Refresh: measurementRefresh(state, s.now())}
	if v.Settings.CompanionProjects == nil {
		v.Settings.CompanionProjects = []string{}
	}
	snapshot := state.Snapshot
	currentBreakdown := snapshot.Accounting()
	v.Breakdown = LatestAccounting(s.EngineID, currentBreakdown, state.DiskAccounting)
	if v.Breakdown != nil {
		v.BreakdownStale = v.Breakdown != currentBreakdown || v.Refresh.Pending
	}
	if state.Failure != nil && (snapshot == nil || state.Failure.Revision > snapshot.Revision) {
		v.Refresh.Failure = state.Failure
		v.BreakdownStale = v.Breakdown != nil
	}
	if snapshot == nil {
		v.Freshness.State = FreshnessNone
		return v
	}
	age := int64(s.now().Sub(snapshot.ObservedAt).Seconds())
	v.Freshness = Freshness{State: FreshnessCurrent, AgeSeconds: &age}
	if v.Refresh.Failure != nil {
		v.Freshness.Reasons = append(v.Freshness.Reasons, "last_measurement_failed")
	}
	if s.EngineID != "" && snapshot.Engine.ID != s.EngineID {
		v.Freshness.Reasons = append(v.Freshness.Reasons, "other_engine")
	}
	if v.Refresh.Pending || len(v.Freshness.Reasons) > 0 {
		v.Freshness.State = FreshnessStale
	}
	return v
}

// Refresh asks for one more measurement and returns the view at once.
// Requests merge: several before a measurement starts are answered by it.
func (s Service) Refresh(ctx context.Context) (View, error) {
	if err := s.Repository.RequestStorageMeasurement(ctx); err != nil {
		return View{}, err
	}
	return s.View(ctx)
}

var composeProject = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,127}$`)

var imageIdentity = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// ErrSettingsInvalid refuses a companion project that is not a compose
// project name.
var ErrSettingsInvalid = errors.New("invalid storage settings")

// ErrRemovalInvalid refuses a removal request that names no exact image.
var ErrRemovalInvalid = errors.New("invalid image removal request")

// UpdateSettings replaces the companion projects from the expected revision.
func (s Service) UpdateSettings(ctx context.Context, expected int64, companions []string) (Settings, error) {
	var cleaned []string
	for _, project := range companions {
		project = strings.TrimSpace(project)
		if !composeProject.MatchString(project) {
			return Settings{}, ErrSettingsInvalid
		}
		if !slices.Contains(cleaned, project) {
			cleaned = append(cleaned, project)
		}
	}
	if len(cleaned) > 8 || expected < 0 {
		return Settings{}, ErrSettingsInvalid
	}
	settings, err := s.Repository.UpdateStorageSettings(ctx, expected, Settings{CompanionProjects: cleaned})
	if settings.CompanionProjects == nil {
		settings.CompanionProjects = []string{}
	}
	return settings, err
}

// ImagePage is one page of V1's images with the sizes of the last snapshot.
type ImagePage struct {
	Images     []ImageEntry `json:"images"`
	NextCursor string       `json:"next_cursor,omitempty"`
	// MeasuredAt is the time of the snapshot the sizes come from.
	MeasuredAt *time.Time `json:"measured_at,omitempty"`
}

// ImageEntry is an image record with its measured size when the snapshot
// has one. UniqueBytes are the layers no other image uses; they are not a
// promise of freed space.
type ImageEntry struct {
	ImageRecord
	SizeBytes   *int64 `json:"size_bytes,omitempty"`
	UniqueBytes *int64 `json:"unique_bytes,omitempty"`
	Containers  *int64 `json:"containers,omitempty"`
}

const imagePageLimit = 50

// Images returns one page of V1's images after the cursor.
func (s Service) Images(ctx context.Context, cursor string) (ImagePage, error) {
	records, err := s.Repository.StorageImages(ctx, cursor, imagePageLimit+1)
	if err != nil {
		return ImagePage{}, err
	}
	state, _, err := s.Repository.StorageState(ctx)
	if err != nil {
		return ImagePage{}, err
	}
	sizes := map[string]ImageSize{}
	page := ImagePage{Images: []ImageEntry{}}
	if state.Snapshot != nil {
		for _, size := range state.Snapshot.ImageSizes {
			sizes[size.ImageID] = size
		}
		page.MeasuredAt = &state.Snapshot.ObservedAt
	}
	if len(records) > imagePageLimit {
		records = records[:imagePageLimit]
		page.NextCursor = records[len(records)-1].BuildKey
	}
	for _, record := range records {
		entry := ImageEntry{ImageRecord: record}
		if size, ok := sizes[record.ImageID]; ok && record.State != ImageRemoved {
			entry.SizeBytes, entry.UniqueBytes, entry.Containers = &size.SizeBytes, size.UniqueBytes, &size.Containers
		}
		page.Images = append(page.Images, entry)
	}
	return page, nil
}

// RequestRemoval asks the collector to release one exact generation. The
// request is accepted, not executed: the collector decides with every root.
func (s Service) RequestRemoval(ctx context.Context, buildKey string, generation int64, imageID string) error {
	if buildKey == "" || generation < 0 || !imageIdentity.MatchString(imageID) {
		return ErrRemovalInvalid
	}
	return s.Repository.RequestManualEviction(ctx, buildKey, generation, imageID)
}
