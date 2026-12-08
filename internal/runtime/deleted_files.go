package runtime

import (
	"context"
	"time"
)

// DeletedFilesRetention is shared by manifest preparation and confirmation.
const DeletedFilesRetention = 24 * time.Hour

// DeletedFiles is a host-only recovery manifest, persisted before removal. It
// deliberately has no public API. Container identity scopes anonymous volumes.
type DeletedFiles struct {
	DeletionConfirmed bool               `bson:"deletion_confirmed"`
	ID                string             `bson:"_id"`
	InstallationID    string             `bson:"installation_id"`
	SessionID         string             `bson:"session_id"`
	ImageID           string             `bson:"image_id"`
	EngineID          string             `bson:"engine_id"`
	Volumes           []DisposableVolume `bson:"volumes"`
	ImmediateVolumes  []DisposableVolume `bson:"immediate_volumes,omitempty"`
	DeletedAt         time.Time          `bson:"deleted_at"`
	ExpiresAt         time.Time          `bson:"expires_at"`
}

type DeletedFilesRepository interface {
	RetainDeletedFiles(context.Context, DeletedFiles) (DeletedFiles, error)
	ConfirmDeletedFiles(context.Context, string, time.Time) (DeletedFiles, error)
	ListDeletedFiles(context.Context, string) ([]DeletedFiles, error)
	ForgetDeletedFiles(context.Context, string) error
}
