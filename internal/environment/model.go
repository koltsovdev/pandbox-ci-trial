package environment

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/terminaltitle"
)

const DefaultProfileID = "default"

var (
	ErrReleaseConflict  = errors.New("environment release changed before admission")
	ErrProfileNotFound  = errors.New("environment profile not found")
	ErrProfileConflict  = errors.New("environment profile revision conflict")
	ErrProfileNameTaken = errors.New("environment profile name already exists")
)

type SelectorKind string

const (
	SelectLatest SelectorKind = "latest"
	SelectExact  SelectorKind = "exact"
)

type Selector struct {
	Kind    SelectorKind `bson:"kind" json:"kind"`
	Version string       `bson:"version,omitempty" json:"version,omitempty"`
}

func (s Selector) Validate() error {
	switch s.Kind {
	case SelectLatest:
		if s.Version != "" {
			return errors.New("latest selector cannot contain a version")
		}
	case SelectExact:
		if s.Version == "" || strings.TrimSpace(s.Version) != s.Version || strings.IndexFunc(s.Version, unicode.IsControl) >= 0 {
			return errors.New("exact selector requires one unchanged upstream version")
		}
	default:
		return errors.New("selector kind must be latest or exact")
	}
	return nil
}

type ToolChoice struct {
	ID       string   `bson:"id" json:"id"`
	Selector Selector `bson:"selector" json:"selector"`
}

type ServiceChoice struct {
	ID        string   `bson:"id" json:"id"`
	Selector  Selector `bson:"selector" json:"selector"`
	MongoMode string   `bson:"mongo_mode,omitempty" json:"mongo_mode,omitempty"`
}

type BrowserChoice struct {
	ID        string   `bson:"id" json:"id"`
	Selector  Selector `bson:"selector" json:"selector"`
	Version   string   `bson:"version,omitempty" json:"version,omitempty"`
	Integrity string   `bson:"integrity,omitempty" json:"integrity,omitempty"`
}

type Definition struct {
	// ComponentOrder is presentation metadata; it never enters artifact identity.
	ComponentOrder []string        `bson:"component_order,omitempty" json:"componentOrder,omitempty"`
	Tools          []ToolChoice    `bson:"tools" json:"tools"`
	Services       []ServiceChoice `bson:"services" json:"services"`
	Browser        *BrowserChoice  `bson:"browser,omitempty" json:"browser,omitempty"`
}

func DefaultDefinition() Definition {
	return Definition{Tools: []ToolChoice{
		{ID: agents.Codex, Selector: Selector{Kind: SelectLatest}},
		{ID: agents.Claude, Selector: Selector{Kind: SelectLatest}},
		{ID: "gitlab-cli", Selector: Selector{Kind: SelectLatest}},
		{ID: "github-cli", Selector: Selector{Kind: SelectLatest}},
		{ID: "python", Selector: Selector{Kind: SelectLatest}},
	}, Services: []ServiceChoice{}}
}

var catalogID = regexp.MustCompile(`^[a-z0-9][a-z0-9._+-]{0,127}$`)

func (d Definition) Validate() error {
	seen := make(map[string]bool, len(d.Tools)+len(d.Services))
	for _, tool := range d.Tools {
		if !catalogID.MatchString(tool.ID) || seen["tool:"+tool.ID] {
			return fmt.Errorf("invalid or duplicate tool ID %q", tool.ID)
		}
		seen["tool:"+tool.ID] = true
		if err := tool.Selector.Validate(); err != nil {
			return fmt.Errorf("tool %s: %w", tool.ID, err)
		}
	}
	for _, service := range d.Services {
		if !catalogID.MatchString(service.ID) || seen["service:"+service.ID] {
			return fmt.Errorf("invalid or duplicate service ID %q", service.ID)
		}
		seen["service:"+service.ID] = true
		if err := service.Selector.Validate(); err != nil {
			return fmt.Errorf("service %s: %w", service.ID, err)
		}
		if service.ID != "mongo" && service.ID != "postgres" && service.ID != "redis" {
			return fmt.Errorf("unsupported service ID %q", service.ID)
		}
		if service.ID == "mongo" {
			if service.MongoMode != "standalone" && service.MongoMode != "replica_set" {
				return errors.New("mongo mode must be standalone or replica_set")
			}
		} else if service.MongoMode != "" {
			return errors.New("mongo mode is only valid for MongoDB")
		}
	}
	if d.Browser != nil {
		if d.Browser.ID != "playwright-chromium" || d.Browser.Version != "" || d.Browser.Integrity != "" || d.Browser.Selector.Validate() != nil {
			return errors.New("unsupported browser configuration")
		}
	}
	if len(d.ComponentOrder) > 0 {
		expected := make(map[string]bool, len(d.Tools)+len(d.Services)+1)
		for _, item := range d.Tools {
			expected["tools:"+item.ID] = true
		}
		for _, item := range d.Services {
			expected["services:"+item.ID] = true
		}
		if d.Browser != nil {
			expected["browser:"+d.Browser.ID] = true
		}
		if len(d.ComponentOrder) != len(expected) {
			return errors.New("component order must include every selected component")
		}
		for _, key := range d.ComponentOrder {
			if !expected[key] {
				return errors.New("component order contains an unknown or duplicate component")
			}
			delete(expected, key)
		}
	}
	return nil
}

func NormalizeName(name string) (string, error) {
	name, ok := terminaltitle.Normalize(name)
	if !ok {
		return "", errors.New("profile name is empty or too long")
	}
	return name, nil
}

type Tool struct {
	ID             string `bson:"id" json:"id"`
	Version        string `bson:"version" json:"version"`
	Backend        string `bson:"backend" json:"backend"`
	SourceIdentity string `bson:"source_identity" json:"source_identity"`
	SourceDigest   string `bson:"source_digest,omitempty" json:"source_digest,omitempty"`
	CatalogRev     int64  `bson:"catalog_revision" json:"catalog_revision"`
}

type Service struct {
	ID             string `bson:"id" json:"id"`
	Version        string `bson:"version" json:"version"`
	Image          string `bson:"image" json:"image"`
	PlatformDigest string `bson:"platform_digest" json:"platform_digest"`
	MongoMode      string `bson:"mongo_mode,omitempty" json:"mongo_mode,omitempty"`
}

// ServiceImageStatus is one service's image state as the Worker last saw it:
// available, pulling, waiting_for_download (another image is downloading),
// waiting (a scheduled retry), blocked (needs an operator change) or unknown
// (no current observation by the live Worker).
type ServiceImageStatus struct {
	ID            string     `json:"id"`
	Version       string     `json:"version"`
	Image         string     `json:"image"`
	State         string     `json:"state"`
	ReasonCode    string     `json:"reason_code,omitempty"`
	Reason        string     `json:"reason,omitempty"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
	ObservedAt    *time.Time `json:"observed_at,omitempty"`
	// LastStart is the viewer's own last sandbox start of this service in
	// this release. Absent when it was not read.
	LastStart *ServiceStartMark `json:"last_start,omitempty"`
}

// ServiceStartMark observes a launch: started, failed, or not_checked before
// any sandbox of the release started the service. It is display only.
type ServiceStartMark struct {
	Outcome    string     `json:"outcome"`
	Stage      string     `json:"stage,omitempty"`
	ReasonCode string     `json:"reason_code,omitempty"`
	ExitCode   *int       `json:"exit_code,omitempty"`
	At         *time.Time `json:"at,omitempty"`
}

type Resolution struct {
	ObservedDesiredAt          *time.Time `bson:"-" json:"-"`
	ObservedDesiredFingerprint string     `bson:"-" json:"-"`
	ObservedDesiredValidUntil  time.Time  `bson:"-" json:"-"`
	FrozenInput                []byte     `bson:"-" json:"-"`
	PreparationTarget          string     `bson:"-" json:"-"`
	PreparationFence           int64      `bson:"-" json:"-"`
	PreparationOwner           string     `bson:"-" json:"-"`
	// ResolvedAt orders discoveries within one profile revision. It is not an
	// image input: an older worker result must not replace a newer Latest.
	ResolvedAt              time.Time           `bson:"resolved_at" json:"resolved_at"`
	ValidUntil              time.Time           `bson:"valid_until,omitempty" json:"valid_until,omitempty"`
	Platform                string              `bson:"platform" json:"platform"`
	BaseImage               string              `bson:"base_image" json:"base_image"`
	RuntimeIdentity         string              `bson:"runtime_identity,omitempty" json:"-"`
	BuildContract           string              `bson:"build_contract" json:"build_contract"`
	InstallerIdentity       string              `bson:"installer_identity" json:"installer_identity"`
	Tools                   []Tool              `bson:"tools" json:"tools"`
	Browser                 *BrowserChoice      `bson:"browser,omitempty" json:"browser,omitempty"`
	BuildInputDigest        string              `bson:"build_input_digest" json:"build_input_digest"`
	WorkspaceBuildKey       string              `bson:"workspace_build_key" json:"workspace_build_key"`
	LocalImage              artifact.LocalImage `bson:"local_image,omitempty" json:"local_image,omitzero"`
	WorkspaceImage          string              `bson:"workspace_image,omitempty" json:"workspace_image,omitempty"`
	CodexCapabilityEvidence string              `bson:"codex_capability_evidence,omitempty" json:"codex_capability_evidence,omitempty"`
	CodexAdapterContract    string              `bson:"codex_adapter_contract,omitempty" json:"codex_adapter_contract,omitempty"`
	CodexMetadataProvider   string              `bson:"codex_metadata_provider,omitempty" json:"codex_metadata_provider,omitempty"`
	Services                []Service           `bson:"services" json:"services"`
	EnvironmentFingerprint  string              `bson:"environment_fingerprint" json:"environment_fingerprint"`
	Composition             *ToolComposition    `bson:"composition,omitempty" json:"-"`

	// ArtifactGeneration is the managed artifact generation that produced
	// LocalImage. Zero means the release was published before it was recorded.
	ArtifactGeneration int64 `bson:"artifact_generation,omitempty" json:"-"`
}

// Identity excludes profile metadata and service state. Canonical ordering
// lets two owners reuse the same immutable workspace artifact.
func (r Resolution) Identity() (buildKey, fingerprint string, err error) {
	if r.Composition != nil {
		return r.toolCompositionIdentity()
	}
	type buildTool struct {
		ID, Version, Backend, SourceIdentity, SourceDigest string
	}
	tools := make([]buildTool, 0, len(r.Tools))
	for _, tool := range r.Tools {
		tools = append(tools, buildTool{tool.ID, tool.Version, tool.Backend, tool.SourceIdentity, tool.SourceDigest})
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i].ID < tools[j].ID })
	services := append([]Service(nil), r.Services...)
	sort.Slice(services, func(i, j int) bool { return services[i].ID < services[j].ID })
	var browser *struct{ ID, Version, Integrity string }
	if r.Browser != nil {
		browser = &struct{ ID, Version, Integrity string }{r.Browser.ID, r.Browser.Version, r.Browser.Integrity}
	}
	buildKey, err = hash(struct {
		Platform, BaseImage, BuildContract, InstallerIdentity, BuildInputDigest string
		Tools                                                                   []buildTool
		Browser                                                                 *struct{ ID, Version, Integrity string }
	}{r.Platform, r.BaseImage, r.BuildContract, r.InstallerIdentity, r.BuildInputDigest, tools, browser})
	if err != nil {
		return "", "", err
	}
	fingerprint, err = hash(struct {
		BuildKey string
		Services []Service
	}{buildKey, services})
	return buildKey, fingerprint, err
}

func hash(value any) (string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

const FreezingInputsWorkStage = "freezing_inputs"

type PreparationWork struct {
	Stage          string     `bson:"stage"`
	Target         string     `bson:"target"`
	Phase          string     `bson:"phase"`
	Fence          int64      `bson:"fence"`
	Claimant       string     `bson:"claimant,omitempty"`
	LeaseUntil     time.Time  `bson:"lease_until"`
	Attempts       int64      `bson:"attempts"`
	StartedAt      time.Time  `bson:"started_at"`
	Deadline       time.Time  `bson:"deadline"`
	StageStartedAt time.Time  `bson:"stage_started_at"`
	UpdatedAt      time.Time  `bson:"updated_at"`
	NextAttemptAt  *time.Time `bson:"next_attempt_at,omitempty"`
	ReasonCode     string     `bson:"reason_code,omitempty"`
	Reason         string     `bson:"reason,omitempty"`
}

type Profile struct {
	APIConnectionIDs       []string `bson:"api_connection_ids,omitempty" json:"api_connection_ids"`
	APIConnectionsRevision int64    `bson:"api_connections_revision,omitempty" json:"api_connections_revision"`
	// Ready is the last published release, independent of candidate preparation.
	StateRevision           int64            `bson:"state_revision,omitempty" json:"-"`
	PublishedDefinition     string           `bson:"published_definition,omitempty" json:"-"`
	Admission               *Admission       `bson:"-" json:"admission,omitempty"`
	FrozenInput             []byte           `bson:"frozen_input,omitempty" json:"-"`
	Work                    *PreparationWork `bson:"work,omitempty" json:"-"`
	RetryIdentity           string           `bson:"retry_identity,omitempty" json:"-"`
	RetryArtifactGeneration int64            `bson:"retry_artifact_generation,omitempty" json:"-"`
	RetryFingerprint        string           `bson:"retry_fingerprint,omitempty" json:"-"`
	RetryCatalogGenerations map[string]int64 `bson:"retry_catalog_generations,omitempty" json:"-"`
	RetryWorkFence          int64            `bson:"retry_work_fence,omitempty" json:"-"`
	PreparationRequestedAt  time.Time        `bson:"preparation_requested_at,omitempty" json:"-"`
	PreparationRetryAt      time.Time        `bson:"preparation_retry_at,omitempty" json:"-"`
	// PreparationFailure is the worker's backoff record for this target.
	PreparationFailure *PreparationFailure `bson:"preparation_failure,omitempty" json:"-"`

	Preparation *Preparation `bson:"-" json:"preparation,omitempty"`
	ID          string       `bson:"_id" json:"id"`
	OwnerID     string       `bson:"owner_id" json:"-"`
	Active      bool         `bson:"active" json:"-"`
	Name        string       `bson:"name" json:"name"`
	Revision    int64        `bson:"revision" json:"revision"`
	Definition  Definition   `bson:"definition" json:"definition"`
	// PendingDefinition is an edited definition awaiting verification. The
	// live Definition and its Ready release keep serving until it is promoted.
	PendingDefinition *Definition `bson:"pending_definition,omitempty" json:"-"`
	Candidate         *Candidate  `bson:"-" json:"candidate,omitempty"`
	Desired           *Resolution `bson:"desired,omitempty" json:"desired,omitempty"`
	Ready             *Resolution `bson:"ready,omitempty" json:"ready,omitempty"`
	UnitDesired       *Resolution `bson:"unit_desired,omitempty" json:"-"`
	UnitReady         *Resolution `bson:"unit_ready,omitempty" json:"-"`
	Status            string      `bson:"status" json:"status"`
	Failure           string      `bson:"failure,omitempty" json:"failure,omitempty"`
	RetryRequested    bool        `bson:"retry_requested,omitempty" json:"-"`
	RetrySequence     int64       `bson:"retry_sequence,omitempty" json:"-"`
	ArchivedAt        *time.Time  `bson:"archived_at,omitempty" json:"archived_at,omitempty"`
	CreatedAt         time.Time   `bson:"created_at" json:"created_at"`
	UpdatedAt         time.Time   `bson:"updated_at" json:"updated_at"`

	// ServiceImages shows the Worker's latest image observation for each
	// service of the release sessions start from. Display only: admission,
	// preparation and session start never read it.
	ServiceImages []ServiceImageStatus `bson:"-" json:"service_images,omitempty"`
}

// Candidate is the public view of a pending definition edit.
type Candidate struct {
	Definition Definition `json:"definition"`
	State      string     `json:"state"`
	Reason     string     `json:"reason,omitempty"`
}

// TargetDefinition is what preparation builds and verifies: the pending
// candidate when there is one, otherwise the live definition.
func (p Profile) TargetDefinition() Definition {
	if p.PendingDefinition != nil {
		return *p.PendingDefinition
	}
	return p.Definition
}

// PreparationOrder is shared by profile preparation and the build queue. A
// zero requested time marks automatic work. The caller supplies the stable ID
// of the profile or distinct BuildKey being ordered.
type PreparationOrder struct {
	RequestedAt time.Time
	QueuedAt    time.Time
	ID          string
}

func (a PreparationOrder) Compare(b PreparationOrder) int {
	if a.RequestedAt.IsZero() != b.RequestedAt.IsZero() {
		if a.RequestedAt.IsZero() {
			return 1
		}
		return -1
	}
	if !a.RequestedAt.IsZero() {
		if byRequest := a.RequestedAt.Compare(b.RequestedAt); byRequest != 0 {
			return byRequest
		}
	} else if byQueue := a.QueuedAt.Compare(b.QueuedAt); byQueue != 0 {
		return byQueue
	}
	return strings.Compare(a.ID, b.ID)
}

func (p Profile) PreparationOrder() PreparationOrder {
	order := PreparationOrder{RequestedAt: p.PreparationRequestedAt, QueuedAt: p.CreatedAt, ID: p.ID}
	target := p.Desired
	if p.UnitDesired != nil {
		target = p.UnitDesired
	}
	if target != nil {
		order.QueuedAt = target.ResolvedAt
	}
	if p.RetryFingerprint == "" || target != nil && target.EnvironmentFingerprint == p.RetryFingerprint {
		if !p.PreparationRetryAt.IsZero() {
			order.RequestedAt = p.PreparationRetryAt
			return order
		}
		if p.RetryRequested {
			order.RequestedAt = p.UpdatedAt // Retry intents written before the timestamp was stored.
			return order
		}
	}
	if order.RequestedAt.IsZero() && p.ID != DefaultProfileID {
		switch {
		case p.PendingDefinition != nil:
			order.RequestedAt = order.QueuedAt
		case p.Ready == nil && p.UnitReady == nil:
			order.RequestedAt = p.CreatedAt
		}
	}
	return order
}

// ReadyForCreate uses the same decision as the public API and session admission.
func (p Profile) ReadyForCreate(now time.Time) bool {
	return p.DecideAdmission(now).State == AdmissionAdmitted
}

func (d Definition) HasLatest() bool {
	for _, choice := range d.Tools {
		if choice.Selector.Kind == SelectLatest {
			return true
		}
	}
	for _, choice := range d.Services {
		if choice.Selector.Kind == SelectLatest {
			return true
		}
	}
	return d.Browser != nil && d.Browser.Selector.Kind == SelectLatest
}

func (p Profile) PublicAt(now time.Time) Profile {
	p = p.WithCompatibleLegacyReady()
	decision := p.DecideAdmission(now)
	p.Admission = &decision
	if desired := p.UnitDesired; desired != nil {
		p.Desired = desired
	}
	if p.UnitReady != nil {
		p.Ready = p.PublishedComposition()
	}
	failed := p.UnitDesired == nil && p.Status == "failed" || p.Preparation != nil && p.Preparation.State == "failed"
	if p.UnitDesired != nil && p.Preparation != nil {
		p.Failure = ""
		if failed {
			p.Failure = p.Preparation.Reason
		}
	}
	// The candidate view is taken before admission summarizes Status; a
	// repeated projection keeps the first observation.
	if p.PendingDefinition != nil && p.Candidate == nil {
		p.Candidate = &Candidate{Definition: *p.PendingDefinition, State: "verifying"}
		if failed {
			p.Candidate.State, p.Candidate.Reason = "failed", p.Failure
			if p.Preparation != nil && p.Preparation.Reason != "" {
				p.Candidate.Reason = p.Preparation.Reason
			}
		}
	}
	if decision.State == AdmissionAdmitted {
		p.Status, p.Failure = "ready", ""
	} else if p.UnitDesired != nil && decision.State == AdmissionWaiting {
		p.Status, p.Failure = "preparing", ""
	} else if p.UnitDesired != nil && failed && decision.State == AdmissionRejected && decision.ReasonCode != "profile_archived" {
		p.Status = "failed"
	} else if p.Status == "ready" {
		p.Status = "preparing"
	}
	return p
}
