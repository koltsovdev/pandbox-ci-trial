package integrations

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/koltsovdev/pandbox/internal/credentials"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// keepCodexHomeOnRestore requires a live read from the database that will be
// set aside after its writers are fenced. A missing or unreadable live record
// cannot rule out Disconnect.
// The verifier inspects the existing HOME. This path cannot recreate a HOME
// from the backup, even when the replacement has the same Docker volume name.
func keepCodexHomeOnRestore(ctx context.Context, saved storedCodexConnection, live *storedCodexConnection, verify func(context.Context, appRuntime.CodexOwnerHome) error) bool {
	if verify == nil || live == nil || saved.Record.OwnerID == "" || saved.Record.OwnerID != live.Record.OwnerID ||
		!activeRestoreCodex(saved.Metadata) || !activeRestoreCodex(live.Metadata) {
		return false
	}
	previous, current := saved.Metadata, live.Metadata
	if previous.Generation != current.Generation || previous.ContainerID != current.ContainerID ||
		previous.SessionID != current.SessionID || !sameRestoreHome(*previous.PrivateHome, *current.PrivateHome) {
		return false
	}
	return verify(ctx, *current.PrivateHome) == nil
}

func activeRestoreCodex(metadata codexConnectionMetadata) bool {
	home := metadata.PrivateHome
	return metadata.Phase == connectionActive && metadata.Acceptance == codexAcceptanceAccepted &&
		!metadata.Closing && metadata.Recovery == nil && !codexRestoreRequiresLogin(metadata) &&
		metadata.ContainerID != "" && metadata.SessionID != "" && metadata.Generation != "" && home != nil && home.Generation == metadata.Generation &&
		home.Volume != "" && home.CreatedAt != "" && home.EngineID != "" && home.InstallationID != ""
}

func codexRestoreRequiresLogin(metadata codexConnectionMetadata) bool {
	return metadata.Health != nil && metadata.Health.Status.State == "reconnect_required"
}

func sameRestoreHome(saved, live appRuntime.CodexOwnerHome) bool {
	return saved.Volume == live.Volume && saved.CreatedAt == live.CreatedAt &&
		saved.EngineID == live.EngineID && saved.InstallationID == live.InstallationID &&
		saved.Generation == live.Generation && sameAdoptedHomeSource(saved.AdoptedFrom, live.AdoptedFrom)
}

func sameAdoptedHomeSource(saved, live appRuntime.Sandbox) bool {
	if saved.ContainerID == "" && live.ContainerID == "" {
		return true
	}
	return saved.ContainerID == live.ContainerID && saved.Role == appRuntime.RoleLogin && live.Role == saved.Role &&
		saved.SessionID != "" && live.SessionID == saved.SessionID && saved.OperationID != "" && live.OperationID == saved.OperationID &&
		saved.SpecFingerprint != "" && saved.SpecFingerprint == live.SpecFingerprint && saved.ImageID != "" && live.ImageID == saved.ImageID
}

// planClaudeAuthRestore selects a desired record to publish and read back while
// the restored Manager is still offline. live is the decrypted record for the
// same owner from the database being set aside. A nil live record grants no
// authority to deliver the saved token. projectionRevision must come from the
// exact owned projection, with zero reserved for confirmed absence.
func planClaudeAuthRestore(saved claudeConnection, live *claudeConnection, projectionRevision int64) (claudeConnection, error) {
	settings := saved.contextSettings()
	if !settings.Valid() || !validRestoreClaudeRevision(saved.Revision) || !validRestoreClaudeRevision(projectionRevision) ||
		live != nil && !validRestoreClaudeRevision(live.Revision) {
		return claudeConnection{}, errors.New("could not verify Claude restore authority")
	}
	saved.Check = nil
	saved.PublishedRevision = 0
	saved.ContextSettings = &settings
	if live != nil && projectionRevision <= saved.Revision && sameRestoreClaudeToken(saved, *live) {
		return saved, nil
	}

	floor := max(saved.Revision, projectionRevision)
	if live != nil {
		floor = max(floor, live.Revision)
	}
	if !validRestoreClaudeRevision(floor + 1) {
		return claudeConnection{}, errors.New("cannot advance the Claude restore projection revision")
	}
	// Publish a newer tombstone. An older revision could be silently
	// ignored, leaving an active token visible to workspace launchers.
	next := floor + 1
	return claudeConnection{Revision: next, TokenRevision: next, ContextSettings: &settings}, nil
}

func validRestoreClaudeRevision(revision int64) bool {
	return revision >= 0 && revision <= appRuntime.ClaudeMaxProjectionRevision
}

func sameRestoreClaudeToken(saved, live claudeConnection) bool {
	return saved.Revision > 0 && saved.Revision == live.Revision && saved.Token != "" && saved.Token == live.Token &&
		saved.tokenRevision() == live.tokenRevision() && saved.contextSettings() == live.contextSettings() &&
		saved.RejectedRevision != saved.Revision && live.RejectedRevision != live.Revision &&
		saved.Health.Reason != "provider_authentication_failed" && live.Health.Reason != "provider_authentication_failed"
}

// MaintenanceAuthObservation contains storage identity and keyed credential proof.
// It is written only to the protected operator operation, never to diagnostics.
type MaintenanceAuthObservation struct {
	Codex          *MaintenanceCodexAuthority `json:"codex,omitempty"`
	ClaudeVersion  string                     `json:"claude_version,omitempty"`
	ClaudeRevision int64                      `json:"claude_revision,omitempty"`
}

type MaintenanceCodexAuthority struct {
	Generation  string                     `json:"generation"`
	Home        *appRuntime.CodexOwnerHome `json:"home,omitempty"`
	Writer      appRuntime.Sandbox         `json:"writer"`
	Predecessor *appRuntime.Sandbox        `json:"predecessor,omitempty"`
	Keep        bool                       `json:"keep"`
}

type MaintenanceRuntime interface {
	appRuntime.CodexOwnerStorageRuntime
	Inspect(context.Context, string) (appRuntime.Sandbox, error)
	Delete(context.Context, appRuntime.Sandbox) error
	ClearCodexAuthProjection(context.Context, string, string) error
	ReadClaudeProjectionRevision(context.Context, string, string) (int64, error)
	PublishRestoredClaudeAuth(context.Context, string, string, int64, []byte, appRuntime.ClaudeContextSettings) error
}

// ObserveMaintenanceAuth requires the installation's application writers to be
// fenced by the operator. It neither publishes nor returns any credentials.
func ObserveMaintenanceAuth(ctx context.Context, svc *credentials.Service, runtime MaintenanceRuntime, owner string, allowMissingHome bool) (MaintenanceAuthObservation, error) {
	var observed MaintenanceAuthObservation
	connection, err := (codexConnectionRepository{credentials: svc}).load(ctx, owner)
	if err == nil && connection.Metadata.Phase != connectionClosed {
		proof, err := observeMaintenanceCodex(ctx, runtime, connection.Metadata, allowMissingHome)
		if err != nil {
			return observed, err
		}
		observed.Codex = &proof
	} else if err != nil && !errors.Is(err, credentials.ErrNotFound) {
		return observed, err
	}
	claude, _, err := loadMaintenanceClaude(ctx, svc, owner)
	if err == nil {
		observed.ClaudeVersion, err = claudeRestoreVersion(svc, owner, claude)
		observed.ClaudeRevision = claude.Revision
	}
	if err != nil && !errors.Is(err, credentials.ErrNotFound) {
		return observed, err
	}
	return observed, nil
}

func observeMaintenanceCodex(ctx context.Context, runtime MaintenanceRuntime, metadata codexConnectionMetadata, restore bool) (MaintenanceCodexAuthority, error) {
	proof := maintenanceCodexAuthority(metadata)
	if !restore && !activeRestoreCodex(metadata) {
		return proof, errors.New("finish the Codex authorization or Disconnect before maintenance")
	}
	writerConfirmed := false
	for _, writer := range []*appRuntime.Sandbox{&proof.Writer, proof.Predecessor} {
		if writer == nil || writer.ContainerID == "" {
			continue
		}
		actual, err := runtime.Inspect(ctx, writer.ContainerID)
		if restore && errors.Is(err, appRuntime.ErrSandboxContainerMissing) {
			continue
		}
		if err != nil {
			return proof, err
		}
		if !sameAdoptedHomeSource(*writer, actual) {
			return proof, appRuntime.ErrSandboxIdentityMismatch
		}
		writer.Running = actual.Running
		if writer == &proof.Writer {
			writerConfirmed = true
		}
	}
	if !activeRestoreCodex(metadata) {
		return proof, nil
	}
	verify := runtime.VerifyCodexOwnerHome(ctx, *proof.Home)
	if verify != nil && !restore {
		return proof, verify
	}
	proof.Keep = writerConfirmed && verify == nil
	return proof, nil
}

func maintenanceCodexAuthority(metadata codexConnectionMetadata) MaintenanceCodexAuthority {
	proof := MaintenanceCodexAuthority{Generation: metadata.Generation, Home: metadata.PrivateHome, Writer: codexOwnerIdentity(metadata)}
	if metadata.Recovery != nil && metadata.Recovery.Predecessor.ContainerID != proof.Writer.ContainerID {
		proof.Predecessor = &metadata.Recovery.Predecessor
	}
	return proof
}

func StopMaintenanceCodex(ctx context.Context, svc *credentials.Service, runtime MaintenanceRuntime, owner, generation string) error {
	connection, err := (codexConnectionRepository{credentials: svc}).load(ctx, owner)
	if err != nil {
		return err
	}
	if generation == "" || connection.Metadata.Generation != generation {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	proof := maintenanceCodexAuthority(connection.Metadata)
	for _, writer := range []*appRuntime.Sandbox{&proof.Writer, proof.Predecessor} {
		if writer != nil && writer.ContainerID != "" {
			if err := runtime.StopCodexOwner(ctx, *writer); err != nil {
				return err
			}
		}
	}
	return nil
}

// Publication can change the ciphertext and its metadata without changing
// the observed authority. Fingerprint only the fields that grant token use.
func claudeRestoreVersion(svc *credentials.Service, owner string, c claudeConnection) (string, error) {
	value, err := json.Marshal(struct {
		Owner, Token            string
		Revision, TokenRevision int64
		Settings                appRuntime.ClaudeContextSettings
		Rejected                bool
	}{owner, c.Token, c.Revision, c.tokenRevision(), c.contextSettings(),
		c.RejectedRevision == c.Revision || c.Health.Reason == "provider_authentication_failed"})
	if err != nil {
		return "", err
	}
	return svc.Fingerprint("claude-restore-v1", value), nil
}

func loadMaintenanceClaude(ctx context.Context, svc *credentials.Service, owner string) (claudeConnection, credentials.Record, error) {
	value, record, err := svc.GetRecord(ctx, owner, "claude", "default")
	var connection claudeConnection
	if err != nil {
		return connection, record, err
	}
	if err := json.Unmarshal(value, &connection); err != nil || connection.Revision < 1 {
		return claudeConnection{}, record, errors.New("invalid Claude maintenance record")
	}
	return connection, record, nil
}

// ReconcileRestoredAuth runs before the restored Manager is exposed. It
// preserves an accepted HOME only from the pre-switch live authority, and
// otherwise removes the stale connection using its current ciphertext fence.
func ReconcileRestoredAuth(ctx context.Context, svc *credentials.Service, runtime MaintenanceRuntime, owner, image string, observed MaintenanceAuthObservation) (string, error) {
	restart, err := reconcileRestoredCodex(ctx, svc, runtime, owner, image, observed.Codex)
	if err != nil {
		return "", err
	}
	return restart, reconcileRestoredClaude(ctx, svc, runtime, owner, image, observed)
}

func reconcileRestoredCodex(ctx context.Context, svc *credentials.Service, runtime MaintenanceRuntime, owner, image string, observed *MaintenanceCodexAuthority) (string, error) {
	saved, err := (codexConnectionRepository{credentials: svc}).load(ctx, owner)
	if err != nil && !errors.Is(err, credentials.ErrNotFound) {
		return "", err
	}
	if err == nil && observed != nil && observed.Keep && observed.Home != nil {
		metadata := codexConnectionMetadata{Phase: connectionActive, Acceptance: codexAcceptanceAccepted, Generation: observed.Generation,
			ContainerID: observed.Writer.ContainerID, SessionID: observed.Writer.SessionID, PrivateHome: observed.Home}
		live := storedCodexConnection{Metadata: metadata, Record: credentials.Record{OwnerID: owner}}
		if keepCodexHomeOnRestore(ctx, saved, &live, runtime.VerifyCodexOwnerHome) {
			actual, err := runtime.Inspect(ctx, observed.Writer.ContainerID)
			if err == nil && sameAdoptedHomeSource(observed.Writer, actual) {
				return observed.Writer.ContainerID, nil
			}
		}
	}
	var savedAuthority *MaintenanceCodexAuthority
	if err == nil && saved.Metadata.Phase != connectionClosed {
		proof := maintenanceCodexAuthority(saved.Metadata)
		savedAuthority = &proof
	}
	if err := retireMaintenanceCodex(ctx, runtime, image, observed, savedAuthority); err != nil {
		return "", err
	}
	if err == nil {
		if deleted, err := svc.DeleteIfCurrent(ctx, owner, saved.Record); err != nil || !deleted {
			return "", errors.Join(err, errors.New("restored Codex credential changed"))
		}
	}
	_, legacy, legacyErr := svc.GetRecord(ctx, owner, "codex", "default")
	if legacyErr == nil {
		deleted, err := svc.DeleteIfCurrent(ctx, owner, legacy)
		if err != nil || !deleted {
			return "", errors.Join(err, errors.New("restored legacy Codex credential changed"))
		}
	} else if !errors.Is(legacyErr, credentials.ErrNotFound) {
		return "", legacyErr
	}
	return "", nil
}

// A non-keep decision fences the writers, revokes their projections, and
// retires their exact resources using the same Docker checks as Disconnect.
func retireMaintenanceCodex(ctx context.Context, runtime MaintenanceRuntime, image string, authorities ...*MaintenanceCodexAuthority) error {
	writers := make(map[string]appRuntime.Sandbox)
	for _, proof := range authorities {
		if proof == nil {
			continue
		}
		for _, writer := range []*appRuntime.Sandbox{&proof.Writer, proof.Predecessor} {
			if writer == nil || writer.ContainerID == "" {
				continue
			}
			if _, seen := writers[writer.ContainerID]; seen {
				continue
			}
			if err := runtime.StopCodexOwner(ctx, *writer); err != nil {
				return err
			}
			writers[writer.ContainerID] = *writer
		}
	}
	generations := make(map[string]bool)
	for _, proof := range authorities {
		if proof == nil || proof.Generation == "" || generations[proof.Generation] {
			continue
		}
		if err := runtime.ClearCodexAuthProjection(ctx, image, proof.Generation); err != nil {
			return err
		}
		generations[proof.Generation] = true
	}
	for _, writer := range writers {
		if err := runtime.Delete(ctx, writer); err != nil && !errors.Is(err, appRuntime.ErrSandboxContainerMissing) {
			return err
		}
	}
	homes := make(map[string]bool)
	for _, proof := range authorities {
		if proof == nil || proof.Home == nil || homes[proof.Home.Volume] {
			continue
		}
		err := runtime.DisposeCodexOwnerHome(ctx, *proof.Home)
		if errors.Is(err, appRuntime.ErrSandboxIdentityMismatch) || errors.Is(err, appRuntime.ErrCodexOwnerHomeMissing) {
			continue
		}
		if err != nil {
			return err
		}
		homes[proof.Home.Volume] = true
	}
	return nil
}

func reconcileRestoredClaude(ctx context.Context, svc *credentials.Service, runtime MaintenanceRuntime, owner, image string, observed MaintenanceAuthObservation) error {
	saved, record, err := loadMaintenanceClaude(ctx, svc, owner)
	missing := errors.Is(err, credentials.ErrNotFound)
	if err != nil && !missing {
		return err
	}
	floor, err := runtime.ReadClaudeProjectionRevision(ctx, image, owner)
	if err != nil {
		return err
	}
	if missing && floor == 0 && observed.ClaudeRevision == 0 {
		return nil
	}
	version, err := claudeRestoreVersion(svc, owner, saved)
	if err != nil {
		return err
	}
	var proof *claudeConnection
	if !missing && observed.ClaudeVersion == version {
		proof = &saved
	} else if observed.ClaudeRevision > 0 {
		proof = &claudeConnection{Revision: observed.ClaudeRevision}
	}
	next, err := planClaudeAuthRestore(saved, proof, floor)
	if !missing && saved.Token == "" && saved.Revision == floor && saved.Revision > observed.ClaudeRevision {
		next, err = saved, nil // Reverify a tombstone already committed by this operation.
	}
	if err != nil {
		return err
	}
	if err := runtime.PublishRestoredClaudeAuth(ctx, image, owner, next.Revision, []byte(next.Token), next.contextSettings()); err != nil {
		return err
	}
	next.PublishedRevision = next.Revision
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	var outcome credentials.WriteOutcome
	if missing {
		_, outcome, err = svc.Create(ctx, owner, "claude", "default", raw)
	} else {
		_, outcome, err = svc.ReplaceIfCurrent(ctx, owner, record, raw)
	}
	if err != nil || outcome != credentials.WriteApplied {
		return errors.Join(err, errors.New("restored Claude credential changed"))
	}
	return nil
}
