package environment

import (
	"slices"
	"sort"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
)

const (
	AdmissionAdmitted = "admitted"
	AdmissionWaiting  = "waiting"
	AdmissionRejected = "rejected"
)

// LegacyWorkspaceBuildContract is the predecessor contract at 7fcd4a2a; it
// also matches d3de42a1, the rollback fixture. When rebasing for release,
// check TestWorkspaceRuntimeCopiesPreserveBuildContract in the new predecessor
// checkout and take the value verified by its WorkspaceBuildContract test.
const LegacyWorkspaceBuildContract = "2928ffd67d192eb2eb787cd9dd3155953091def11d17e6e120617a7e8460570c"

type Admission struct {
	State         string     `json:"state"`
	ReleaseID     string     `json:"release_id,omitempty"`
	ReasonCode    string     `json:"reason_code,omitempty"`
	PreparationID string     `json:"preparation_id,omitempty"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
	MetadataFresh bool       `json:"metadata_fresh"`
}

// PublicationDefinition binds a release to component intent, not the display
// name or component order. A component edit is a pending candidate until its
// own release is published.
func (d Definition) PublicationDefinition() string {
	d.ComponentOrder = nil
	d.Tools = slices.Clone(d.Tools)
	d.Services = slices.Clone(d.Services)
	sort.Slice(d.Tools, func(i, j int) bool { return d.Tools[i].ID < d.Tools[j].ID })
	sort.Slice(d.Services, func(i, j int) bool { return d.Services[i].ID < d.Services[j].ID })
	id, _ := hash(d) // Definition contains only JSON-encodable data.
	return id
}

// ReleaseID excludes discovery timestamps: refreshing the same observation does
// not replace an immutable release. Image and capability evidence are included.
func (r Resolution) ReleaseID() string {
	if r.Composition != nil {
		id, _ := hash(struct {
			Fingerprint string
			Units       []artifact.ToolUnit
			Capability  string
			Adapter     string
			Provider    string
		}{r.EnvironmentFingerprint, r.Composition.Units, r.CodexCapabilityEvidence, r.CodexAdapterContract, r.CodexMetadataProvider})
		return id
	}
	id, _ := hash(struct {
		Fingerprint                   string
		Image                         artifact.LocalImage
		Capability, Adapter, Provider string
	}{r.EnvironmentFingerprint, r.LocalImage, r.CodexCapabilityEvidence, r.CodexAdapterContract, r.CodexMetadataProvider})
	return id
}

func (p Profile) DecideAdmission(now time.Time) Admission {
	decision, _ := p.Admit(now)
	return decision
}

// Admit returns the decision and the exact release it authorizes. A pending
// candidate leaves the published release available while it remains usable.
func (p Profile) Admit(now time.Time) (Admission, *Resolution) {
	p = p.WithCompatibleLegacyReady()
	result := Admission{State: AdmissionWaiting, ReasonCode: "environment_preparing"}
	if p.Preparation != nil {
		result.PreparationID = p.Preparation.Identity
		result.NextAttemptAt = p.Preparation.NextAttemptAt
	}
	if p.Status == "archived" || p.ArchivedAt != nil {
		result.State, result.ReasonCode = AdmissionRejected, "profile_archived"
		return result, nil
	}
	if ready := p.eligibleRelease(); ready != nil {
		result.MetadataFresh = !p.Definition.HasLatest() || now.UTC().Before(ready.ValidUntil)
		result.State, result.ReasonCode, result.ReleaseID = AdmissionAdmitted, "", ready.ReleaseID()
		return result, ready
	}
	if p.UnitReady == nil {
		result.MetadataFresh = p.Ready != nil && (!p.Definition.HasLatest() || now.UTC().Before(p.Ready.ValidUntil))
	}
	if p.UnitDesired == nil && p.Status == "failed" || p.Preparation != nil && p.Preparation.State == "failed" {
		result.State, result.ReasonCode = AdmissionRejected, "environment_failed"
		if p.Preparation != nil && p.Preparation.ReasonCode != "" {
			result.ReasonCode = p.Preparation.ReasonCode
		}
	}
	return result, nil
}

// ReleaseEligible reports whether Ready is a verified release of the current definition.
func (p Profile) ReleaseEligible() bool {
	return p.eligibleRelease() != nil
}

func (p Profile) eligibleRelease() *Resolution {
	if p.UnitReady != nil {
		// The legacy image is kept for rollback once the profile has published units.
		return p.PublishedComposition()
	}
	if p.publishedReleaseEligible() {
		return p.Ready
	}
	return nil
}

func (p Profile) publishedReleaseEligible() bool {
	ready := p.Ready
	if ready == nil || p.incompatibleLegacyReady() || ready.LocalImage.Validate() != nil || ready.WorkspaceImage != ready.LocalImage.ImageID || ready.Platform != ready.LocalImage.Platform || p.PublishedDefinition != p.Definition.PublicationDefinition() {
		return false
	}
	key, fingerprint, err := ready.Identity()
	return err == nil && key == ready.WorkspaceBuildKey && fingerprint == ready.EnvironmentFingerprint
}

func (p Profile) incompatibleLegacyReady() bool {
	return p.Ready != nil && p.Ready.Composition == nil && p.Ready.BuildContract != LegacyWorkspaceBuildContract
}

// WithCompatibleLegacyReady removes obsolete legacy evidence from a read view.
// The stored release and the frozen identities of its sessions are kept.
func (p Profile) WithCompatibleLegacyReady() Profile {
	if p.incompatibleLegacyReady() {
		p.Ready = nil
		if p.UnitReady == nil && p.Status != "archived" {
			p.Status, p.Failure = "preparing", ""
		}
	}
	return p
}

// CandidateReady describes completed preparation of the target definition with
// fresh metadata. A pending definition is complete only once it is promoted.
// Admission does not require it; projection reports it.
func (p Profile) CandidateReady(now time.Time) bool {
	return p.Status == "ready" && p.publishedReleaseEligible() && p.PendingDefinition == nil && p.Desired != nil &&
		p.Desired.EnvironmentFingerprint == p.Ready.EnvironmentFingerprint &&
		(!p.Definition.HasLatest() || now.UTC().Before(p.Ready.ValidUntil) && now.UTC().Before(p.Desired.ValidUntil))
}

// ReadyMatches identifies the serving image for the candidate. Older Ready
// records can be missing the generation, but still name the exact local image.
func (p Profile) ReadyMatches(fingerprint string, image artifact.LocalImage, generation int64) bool {
	ready := p.Ready
	return ready != nil && ready.LocalImage == image && ready.EnvironmentFingerprint == fingerprint &&
		(ready.ArtifactGeneration == 0 || ready.ArtifactGeneration == generation)
}
