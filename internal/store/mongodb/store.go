package mongodb

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/observability"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
	"github.com/koltsovdev/pandbox/internal/tools"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/connstring"
)

const (
	OwnersCollection              = "owners"
	WebSessionsCollection         = "web_sessions"
	ServiceTokensCollection       = "service_tokens"
	MobileDevicesCollection       = "mobile_devices"
	CredentialsCollection         = "credentials"
	SessionsCollection            = "sessions"
	TerminalsCollection           = "terminals"
	ExecutionsCollection          = "executions"
	ResourceSamplesCollection     = "resource_samples"
	SandboxPIDSamplesCollection   = "sandbox_pid_samples"
	InstallationsCollection       = "installations"
	ManagerLocksCollection        = "manager_locks"
	ToolReleasesCollection        = "tool_releases"
	ToolCatalogsCollection        = "tool_catalogs"
	ToolArtifactsCollection       = "tool_artifacts"
	ToolUnitsCollection           = "tool_units"
	ToolWorkerStateCollection     = "tool_worker_state"
	EnvironmentProfilesCollection = "environment_profiles"
	StorageCollection             = "storage_measurements"
)

var collectionNames = [...]string{
	TabClosesCollection,
	DeletedFilesCollection,
	OwnersCollection,
	WebSessionsCollection,
	ServiceTokensCollection,
	MobileDevicesCollection,
	CredentialsCollection,
	SessionsCollection,
	TerminalsCollection,
	ExecutionsCollection,
	ResourceSamplesCollection,
	CoarseResourceSamplesCollection,
	StatisticsComputeCollection,
	StatisticsDiskCollection,
	SandboxPIDSamplesCollection,
	InstallationsCollection,
	ManagerLocksCollection,
	ToolReleasesCollection,
	ToolCatalogsCollection,
	ToolArtifactsCollection,
	ToolUnitsCollection,
	ToolWorkerStateCollection,
	EnvironmentProfilesCollection,
	APIConnectionsCollection,
	ConversationsCollection,
	ConversationEventsCollection,
	ConversationRetentionCollection,
	ConversationReadsCollection,
	ConversationMessagesCollection,
	RecentConfigurationsCollection,
	RecentAgentModelsCollection,
	BranchChoicesCollection,
	SubscriptionLimitsCollection,
	MattermostLinksCollection,
	TelegramLinksCollection,
	StorageCollection,
}

func OwnedCollectionNames() []string {
	return append([]string(nil), collectionNames[:]...)
}

type Store struct {
	client      *mongo.Client
	database    *mongo.Database
	mutationCtx context.Context
	// floors are the conversations' event floors (history_events.go).
	floors eventFloors
	recaps recapGenerationGates
	// feedReady: the feed's indexes are built (feed_indexes.go).
	feedReady atomic.Bool
	// unreadReady: the unread count's index is built. unreadFrom is the date
	// from which messages count (unread_index.go). unreadFailed: the last
	// count failed and its line is logged.
	unreadReady, unreadFailed atomic.Bool
	unreadFrom                atomic.Pointer[time.Time]
	// feedTrace sees every feed read; tests explain them.
	feedTrace func(feedQuery)
	// defaultPins replaces this build's pins in tests; nil uses them.
	defaultPins func() (tools.DefaultPins, error)
}

func Open(ctx context.Context, uri string) (*Store, error) {
	store, err := Connect(ctx, uri)
	if err != nil {
		return nil, err
	}
	if err := store.Initialize(ctx); err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = store.client.Disconnect(cleanupCtx)
		return nil, err
	}
	return store, nil
}

// Connect establishes the MongoDB client without mutating application schema.
// Installation identity and manager-lock bootstrap operations may run before
// Initialize; all migrations, validators, and indexes must run after the lock.
func Connect(ctx context.Context, uri string) (*Store, error) {
	if ctx == nil {
		return nil, errors.New("context is required")
	}
	uri = strings.TrimSpace(uri)
	if uri == "" {
		return nil, errors.New("MongoDB URI is required")
	}
	parsed, err := connstring.ParseAndValidate(uri)
	if err != nil {
		return nil, fmt.Errorf("parse MongoDB URI: %w", err)
	}
	if strings.TrimSpace(parsed.Database) == "" {
		return nil, errors.New("MongoDB URI must include a database name")
	}

	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetAppName("pandbox").SetMonitor(newCommandMonitor()))
	if err != nil {
		return nil, fmt.Errorf("connect MongoDB: %w", err)
	}
	store := &Store{client: client, database: client.Database(parsed.Database)}
	return store, nil
}

func (s *Store) Initialize(ctx context.Context) error {
	if err := s.Check(ctx); err != nil {
		return err
	}
	if err := s.PreflightSchema(ctx); err != nil {
		return err
	}
	if err := s.ensureValidatedCollections(ctx); err != nil {
		return fmt.Errorf("ensure MongoDB collection validation: %w", err)
	}
	if err := s.ensureIndexes(ctx); err != nil {
		return fmt.Errorf("ensure MongoDB indexes: %w", err)
	}
	if err := s.bootstrapDefaultEnvironmentProfile(ctx); err != nil {
		return fmt.Errorf("bootstrap default environment profile: %w", err)
	}
	return nil
}

type IncompatibleStorageError struct {
	Collections map[string]int64
	SampleIDs   map[string][]string
}

func (e *IncompatibleStorageError) Error() string {
	names := make([]string, 0, len(e.Collections))
	for name, count := range e.Collections {
		names = append(names, fmt.Sprintf("%s=%d", name, count))
	}
	sort.Strings(names)
	return "incompatible_storage: existing documents do not match the target schema (" + strings.Join(names, ", ") + ")"
}

// PreflightSchema refuses to start on stored documents the target schema
// does not accept. A collection whose stored validator already is its
// target, strict and with errors, is not read: MongoDB refused every write
// since that validator was set, so its documents conform (a start does not
// read the whole history again). A changed schema is checked once, before
// ensureValidatedCollections installs it.
func (s *Store) PreflightSchema(ctx context.Context) error {
	validators := collectionValidators()
	current, err := s.currentValidators(ctx)
	if err != nil {
		return err
	}
	result := &IncompatibleStorageError{Collections: map[string]int64{}, SampleIDs: map[string][]string{}}
	for name, validator := range validators {
		stored, available := current[name]
		if !available || name == WebSessionsCollection || stored.enforces(validator) {
			continue
		}
		checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := s.checkDocuments(checkCtx, name, validator, result)
		cancel()
		if err != nil {
			return err
		}
	}
	if len(result.Collections) != 0 {
		return result
	}
	return nil
}

// checkDocuments adds to result the documents of name validator refuses.
func (s *Store) checkDocuments(ctx context.Context, name string, validator bson.M, result *IncompatibleStorageError) error {
	filter := bson.M{"$nor": bson.A{validator}}
	count, err := s.database.Collection(name).CountDocuments(ctx, filter, options.Count().SetLimit(1001))
	if err != nil {
		return fmt.Errorf("schema preflight for %s: %w", name, err)
	}
	if count == 0 {
		return nil
	}
	result.Collections[name] = count
	cursor, err := s.database.Collection(name).Find(ctx, filter, options.Find().SetProjection(bson.M{"_id": 1}).SetLimit(5))
	if err != nil {
		return nil
	}
	for cursor.Next(ctx) {
		var row struct {
			ID any `bson:"_id"`
		}
		if cursor.Decode(&row) == nil {
			result.SampleIDs[name] = append(result.SampleIDs[name], fmt.Sprint(row.ID))
		}
	}
	_ = cursor.Close(ctx)
	return nil
}

// storedValidation is a collection's validation as MongoDB holds it.
type storedValidation struct {
	validator     string // canonical form
	level, action string
}

// enforces reports whether the stored validation is target, strict and
// refusing.
func (v storedValidation) enforces(target bson.M) bool {
	wanted, err := canonicalValidator(target)
	return err == nil && v.validator == wanted && v.level == validationLevel && v.action == validationAction
}

// currentValidators reads every collection's validation.
func (s *Store) currentValidators(ctx context.Context) (map[string]storedValidation, error) {
	specifications, err := s.database.ListCollectionSpecifications(ctx, bson.M{})
	if err != nil {
		return nil, fmt.Errorf("list collections for schema preflight: %w", err)
	}
	current := make(map[string]storedValidation, len(specifications))
	for _, specification := range specifications {
		var options struct {
			Validator bson.Raw `bson:"validator"`
			Level     string   `bson:"validationLevel"`
			Action    string   `bson:"validationAction"`
		}
		if len(specification.Options) > 0 {
			if err := bson.Unmarshal(specification.Options, &options); err != nil {
				return nil, fmt.Errorf("read the validation of %s: %w", specification.Name, err)
			}
		}
		stored := storedValidation{level: cmp.Or(options.Level, "strict"), action: cmp.Or(options.Action, "error")}
		if len(options.Validator) > 0 {
			if stored.validator, err = canonicalValidator(options.Validator); err != nil {
				return nil, fmt.Errorf("read the validation of %s: %w", specification.Name, err)
			}
		}
		current[specification.Name] = stored
	}
	return current, nil
}

// canonicalValidator is a validator in a form that does not depend on key
// order or on the integer width MongoDB stored.
func canonicalValidator(validator any) (string, error) {
	raw, err := bson.Marshal(validator)
	if err != nil {
		return "", err
	}
	var document bson.D
	if err := bson.Unmarshal(raw, &document); err != nil {
		return "", err
	}
	encoded, err := json.Marshal(canonicalValue(document))
	return string(encoded), err
}

func canonicalValue(value any) any {
	switch value := value.(type) {
	case bson.D:
		out := make(map[string]any, len(value))
		for _, element := range value {
			out[element.Key] = canonicalValue(element.Value)
		}
		return out
	case bson.A:
		out := make([]any, len(value))
		for index, item := range value {
			out[index] = canonicalValue(item)
		}
		return out
	case int32:
		return int64(value)
	case float64:
		if value == float64(int64(value)) {
			return int64(value)
		}
		return value
	default:
		return value
	}
}

// SetMutationContext installs the locally renewable manager fence after the
// bootstrap lock is acquired. Manager-lock operations intentionally bypass it;
// every other Mongo mutation checks it at the adapter boundary.
func (s *Store) SetMutationContext(ctx context.Context) error {
	if ctx == nil {
		return errors.New("mutation context is required")
	}
	if s.mutationCtx != nil {
		return errors.New("mutation context is already configured")
	}
	s.mutationCtx = ctx
	return nil
}

func (s *Store) checkMutation() error {
	if s.mutationCtx == nil {
		return nil
	}
	if err := s.mutationCtx.Err(); err != nil {
		return fmt.Errorf("MongoDB mutation is fenced: %w", err)
	}
	return nil
}

const (
	validationLevel  = "strict"
	validationAction = "error"
)

func validatedCollectionOptions(validator bson.M) *options.CreateCollectionOptionsBuilder {
	return options.CreateCollection().SetValidator(validator).
		SetValidationLevel(validationLevel).SetValidationAction(validationAction)
}

func (s *Store) ensureValidatedCollections(ctx context.Context) error {
	current, err := s.currentValidators(ctx)
	if err != nil {
		return err
	}
	for name, validator := range collectionValidators() {
		// Avoid taking a collection lock for an unchanged validator. An
		// index build may still be running after a server restart.
		if current[name].enforces(validator) {
			continue
		}
		if err := s.checkMutation(); err != nil {
			return err
		}
		err := s.database.CreateCollection(ctx, name, validatedCollectionOptions(validator))
		if err == nil {
			continue
		}
		if !isNamespaceExists(err) {
			return fmt.Errorf("create validated collection %s: %w", name, err)
		}
		command := bson.D{
			{Key: "collMod", Value: name},
			{Key: "validator", Value: validator},
			{Key: "validationLevel", Value: validationLevel},
			{Key: "validationAction", Value: validationAction},
		}
		if err := s.checkMutation(); err != nil {
			return err
		}
		if err := s.database.RunCommand(ctx, command).Err(); err != nil {
			return fmt.Errorf("update validator for collection %s: %w", name, err)
		}
	}
	return nil
}

func collectionValidators() map[string]bson.M {
	validators := map[string]bson.M{
		APIConnectionsCollection:        apiConnectionValidator(),
		ConversationsCollection:         conversationValidator(),
		ConversationEventsCollection:    conversationEventValidator(),
		ConversationRetentionCollection: conversationRetentionValidator(),
		ConversationReadsCollection:     conversationReadValidator(),
		ConversationMessagesCollection:  conversationMessageValidator(),
		RecentConfigurationsCollection:  recentConfigurationValidator(),
		RecentAgentModelsCollection:     recentAgentModelValidator(),
		BranchChoicesCollection:         branchChoiceValidator(),
		SubscriptionLimitsCollection:    subscriptionLimitsValidator(),
		MattermostLinksCollection:       mattermostLinksValidator(),
		TelegramLinksCollection:         telegramLinksValidator(),
		EnvironmentProfilesCollection: jsonSchema([]string{"owner_id", "active", "name", "revision", "definition", "status", "created_at", "updated_at"}, bson.M{
			"owner_id":   bson.M{"bsonType": "string", "minLength": 1},
			"active":     bson.M{"bsonType": "bool"},
			"name":       bson.M{"bsonType": "string", "minLength": 1},
			"revision":   bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1},
			"definition": bson.M{"bsonType": "object", "required": bson.A{"tools", "services"}},
			"desired":    bson.M{"bsonType": "object"}, "ready": bson.M{"bsonType": "object"},
			"published_definition":      bson.M{"bsonType": "string"},
			"state_revision":            bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"frozen_input":              bson.M{"bsonType": "binData"},
			"retry_identity":            bson.M{"bsonType": "string"},
			"retry_artifact_generation": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"retry_catalog_generations": bson.M{"bsonType": "object"},
			"work": bson.M{"bsonType": "object", "required": bson.A{"stage", "target", "phase", "fence", "attempts", "started_at", "deadline", "lease_until", "stage_started_at", "updated_at"}, "properties": bson.M{
				"stage": bson.M{"enum": bson.A{"freezing_inputs", "service_images"}}, "target": bson.M{"bsonType": "string", "minLength": 1}, "phase": bson.M{"enum": bson.A{"running", "retry_wait", "failed", "idle"}}, "fence": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1}, "attempts": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1, "maximum": tools.ArtifactMaxAttempts}, "started_at": bson.M{"bsonType": "date"}, "deadline": bson.M{"bsonType": "date"}, "lease_until": bson.M{"bsonType": "date"}, "stage_started_at": bson.M{"bsonType": "date"}, "updated_at": bson.M{"bsonType": "date"}, "next_attempt_at": bson.M{"bsonType": "date"}}},
			"status":  bson.M{"enum": bson.A{"preparing", "ready", "failed", "archived"}},
			"failure": bson.M{"bsonType": "string"}, "archived_at": bson.M{"bsonType": "date"},
			"created_at": bson.M{"bsonType": "date"}, "updated_at": bson.M{"bsonType": "date"},
		}),
		OwnersCollection: jsonSchema([]string{"username", "setup_state", "session_version", "created_at", "updated_at"}, bson.M{
			"close_preference_revision":  bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"delete_sandbox_on_last_tab": bson.M{"bsonType": "bool"},
			"username":                   bson.M{"bsonType": "string", "minLength": 3}, "password_hash": bson.M{"bsonType": "string", "minLength": 1},
			"setup_state":          bson.M{"enum": bson.A{auth.SetupPasswordRequired, auth.SetupActive}},
			"session_version":      bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1},
			"revision":             bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1},
			"bootstrap_generation": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1},
			"bootstrap_hash":       bson.M{"bsonType": "string", "minLength": 64, "maxLength": 64},
			"bootstrap_expires_at": bson.M{"bsonType": "date"},
			"grant":                bson.M{"bsonType": "object"}, "pending_mfa": bson.M{"bsonType": "object"}, "mfa": bson.M{"bsonType": "object"},
			"factor_failures":     bson.M{"bsonType": "array", "items": bson.M{"bsonType": "date"}},
			"password_failures":   bson.M{"bsonType": "array", "items": bson.M{"bsonType": "date"}},
			"mobile_device_epoch": bson.M{"bsonType": "string", "pattern": "^[0-9a-f]{32}$"},
			"created_at":          bson.M{"bsonType": "date"}, "updated_at": bson.M{"bsonType": "date"},
		}),
		WebSessionsCollection: jsonSchema([]string{"owner_id", "token_hash", "session_version", "factor_generation", "created_at", "full_login_at", "password_verified_at", "expires_at"}, bson.M{
			"owner_id": bson.M{"bsonType": "string", "minLength": 1}, "token_hash": bson.M{"bsonType": "string", "minLength": 1},
			"created_at": bson.M{"bsonType": "date"}, "full_login_at": bson.M{"bsonType": "date"}, "password_verified_at": bson.M{"bsonType": "date"}, "mfa_verified_at": bson.M{"bsonType": "date"}, "expires_at": bson.M{"bsonType": "date"},
			"session_version":   bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"factor_generation": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
		}),
		MobileDevicesCollection: mobileDeviceValidator(),
		ServiceTokensCollection: jsonSchema([]string{"name", "token_hash", "scopes", "created_at"}, bson.M{
			"name": bson.M{"bsonType": "string", "minLength": 1}, "token_hash": bson.M{"bsonType": "string", "minLength": 1},
			"scopes":     bson.M{"bsonType": "array", "minItems": 1, "items": bson.M{"bsonType": "string"}},
			"created_at": bson.M{"bsonType": "date"}, "last_used_at": bson.M{"bsonType": "date"}, "revoked_at": bson.M{"bsonType": "date"},
		}),
		CredentialsCollection: jsonSchema([]string{"owner_id", "kind", "name", "ciphertext", "created_at", "updated_at"}, bson.M{
			"owner_id": bson.M{"bsonType": "string", "minLength": 1}, "kind": bson.M{"bsonType": "string", "minLength": 1},
			"name": bson.M{"bsonType": "string", "minLength": 1}, "ciphertext": bson.M{"bsonType": "binData"},
			"created_at": bson.M{"bsonType": "date"}, "updated_at": bson.M{"bsonType": "date"},
			"image_binding": bson.M{"bsonType": "object", "required": bson.A{"artifact", "holder"}},
		}),
		SessionsCollection: {
			"$jsonSchema": bson.M{
				"bsonType": "object",
				"required": bson.A{"owner_id", "capabilities", "status", "idempotency_key", "request_fingerprint", "sandbox_image", "lifecycle", "created_at", "updated_at"},
				"anyOf": bson.A{
					bson.M{"properties": bson.M{"status": bson.M{"enum": bson.A{string(session.StateDeleted)}}}},
					bson.M{"required": bson.A{"display_identity", "namespace_slot"}},
				},
				"properties": bson.M{
					"namespace_slot": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0, "maximum": session.MaxSandboxLimit - 1},
					"display_identity": bson.M{"bsonType": "object", "required": bson.A{"name", "color_key", "palette_version"}, "properties": bson.M{
						"name": bson.M{"bsonType": "string", "minLength": 1}, "color_key": bson.M{"bsonType": "string", "minLength": 1}, "palette_version": bson.M{"enum": bson.A{session.DisplayPaletteVersion}},
					}},
					"title":       bson.M{"bsonType": "string", "minLength": 1, "maxLength": 80},
					"launch_mode": bson.M{"enum": bson.A{session.LaunchInteractive, session.LaunchHeadless}},
					"agent_selection": bson.M{"bsonType": "object", "required": bson.A{"kind", "model", "effort"}, "additionalProperties": false, "properties": bson.M{
						"kind": bson.M{"bsonType": "string", "minLength": 1, "maxLength": 64}, "model": bson.M{"bsonType": "string", "minLength": 1, "maxLength": 128}, "effort": bson.M{"bsonType": "string", "minLength": 1, "maxLength": 64},
					}},
					"agent_selection_revision":    bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
					"agent_selection_update_base": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
					"view_revision":               bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
					"repository_path":             bson.M{"bsonType": "string", "minLength": 1, "maxLength": 1024},
					"first_work_ready_at":         bson.M{"bsonType": "date"},
					"idempotency_key":             bson.M{"bsonType": "string", "minLength": 1},
					"request_fingerprint":         bson.M{"bsonType": "string", "minLength": 64, "maxLength": 64},
					"owner_id":                    bson.M{"bsonType": "string", "minLength": 1}, "repository_id": bson.M{"bsonType": "string", "minLength": 1},
					"capabilities": bson.M{"bsonType": "array", "items": bson.M{"bsonType": "string"}},
					"tools": bson.M{"bsonType": "array", "items": bson.M{
						"bsonType": "object",
						"required": bson.A{"name", "version", "full_access"},
						"properties": bson.M{
							"name":                     bson.M{"bsonType": "string", "minLength": 1},
							"version":                  bson.M{"bsonType": "string", "minLength": 1},
							"requested_version":        bson.M{"bsonType": "string", "minLength": 1},
							"catalog_revision":         bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1},
							"catalog_checked_at":       bson.M{"bsonType": "date"},
							"full_access":              bson.M{"bsonType": "bool"},
							"bundle_image":             bson.M{"bsonType": "string", "minLength": 1},
							"artifact_key":             bson.M{"bsonType": "string", "minLength": 64, "maxLength": 64},
							"source_identity":          bson.M{"bsonType": "string", "minLength": 1},
							"source_url":               bson.M{"bsonType": "string", "minLength": 1},
							"source_integrity":         bson.M{"bsonType": "string", "minLength": 1},
							"artifact_platform":        bson.M{"bsonType": "string", "minLength": 1},
							"artifact_base_image":      bson.M{"bsonType": "string", "minLength": 1},
							"artifact_recipe_revision": bson.M{"bsonType": "string", "minLength": 1},
							"adapter_contract":         bson.M{"bsonType": "string", "minLength": 1},
							"metadata_provider":        bson.M{"bsonType": "string", "minLength": 1},
							"capability_evidence":      bson.M{"bsonType": "string", "minLength": 1},
						},
					}},
					"initial_terminal": bson.M{
						"bsonType": "object", "required": bson.A{"operation_id", "title", "argv", "working_dir", "environment", "columns", "rows"},
						"properties": bson.M{
							"operation_id": bson.M{"bsonType": "string", "minLength": 1}, "title": bson.M{"bsonType": "string", "minLength": 1, "maxLength": 80},
							"launch_kind": bson.M{"enum": agentEnum("terminal")},
							"argv":        bson.M{"bsonType": "array", "minItems": 1, "items": bson.M{"bsonType": "string"}}, "working_dir": bson.M{"bsonType": "string", "minLength": 1},
							"environment": bson.M{"bsonType": "array", "items": bson.M{"bsonType": "string"}},
							"columns":     bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 2, "maximum": 500},
							"rows":        bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 2, "maximum": 200},
						},
					},
					"sandbox_image": bson.M{"bsonType": "string", "minLength": 1},
					"created_at":    bson.M{"bsonType": "date"}, "updated_at": bson.M{"bsonType": "date"}, "first_ready_at": bson.M{"bsonType": "date"},
					"runtime_profile": processProfileSchema(),
					"status": bson.M{"enum": bson.A{
						string(session.StateProvisioning), string(session.StateReady), string(session.StateRunning),
						string(session.StateCheckingClose), string(session.StateDeleting), string(session.StateDeleted),
						string(session.StateFailed), string(session.StateIncompatible),
					}},
					"lifecycle": bson.M{
						"bsonType": "object",
						"required": bson.A{"schema_version", "revision", "owner_generation", "provision"},
						"properties": bson.M{
							"schema_version":                 bson.M{"enum": bson.A{session.LifecycleSchemaVersion}},
							"revision":                       bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1},
							"owner_generation":               bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
							"resources_recovered_generation": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
							"runtime_stopped_at":             bson.M{"bsonType": "date"},
							"recovery": bson.M{"bsonType": "object", "required": bson.A{"state", "trigger", "generation", "started_at", "deadline", "starts"}, "properties": bson.M{
								"state":      bson.M{"enum": bson.A{session.RecoveryRecovering, session.RecoveryRequired, session.RecoveryCompleted}},
								"trigger":    bson.M{"bsonType": "string", "minLength": 1},
								"generation": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
								"started_at": bson.M{"bsonType": "date"}, "deadline": bson.M{"bsonType": "date"},
								"starts": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
							}},
							"next_attempt_at": bson.M{"bsonType": "date"},
							"provision": bson.M{
								"bsonType": "object", "required": bson.A{"operation_id", "step", "spec"},
								"properties": bson.M{
									"operation_id": bson.M{"bsonType": "string", "minLength": 1},
									"step":         bson.M{"enum": lifecycleStepEnums()},
									"spec":         bson.M{"bsonType": "object"},
								},
							},
							"incompatibility": bson.M{"bsonType": "object", "required": bson.A{"runtime", "detected_at", "step", "service_index"}, "properties": bson.M{
								"runtime":     bson.M{"bsonType": "object", "required": bson.A{"reason_code", "protocol", "contract", "requirement"}, "properties": bson.M{"reason_code": bson.M{"bsonType": "string", "minLength": 1}, "protocol": bson.M{"bsonType": "string"}, "contract": bson.M{"bsonType": "string"}, "requirement": bson.M{"bsonType": "string", "minLength": 1}}},
								"detected_at": bson.M{"bsonType": "date"}, "workspace_stopped_at": bson.M{"bsonType": "date"}, "stopped_at": bson.M{"bsonType": "date"},
								"step": bson.M{"enum": bson.A{string(session.StepStopWorkspace), string(session.StepStopServices), string(session.StepRecoverStopped), string(session.StepComplete)}}, "service_index": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
							}},
							"pending_delete": lifecycleDeleteIntentSchema(),
							"delete": bson.M{
								"bsonType": "object", "required": bson.A{"operation_id", "force", "step"},
								"properties": bson.M{
									"operation_id":       bson.M{"bsonType": "string", "minLength": 1},
									"force":              bson.M{"bsonType": "bool"},
									"step":               bson.M{"enum": bson.A{string(session.StepCloseAdmission), string(session.StepInspectClose), string(session.StepReopenAdmission), string(session.StepDeleteResources), string(session.StepConfirmDeleted)}},
									"admission_revision": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
									"requested_at":       bson.M{"bsonType": "date"},
								},
							},
							"last_delete_result": bson.M{
								"bsonType": "object", "required": bson.A{"operation_id", "outcome", "completed_at"},
								"properties": bson.M{
									"operation_id": bson.M{"bsonType": "string", "minLength": 1},
									"outcome":      bson.M{"enum": bson.A{"deleted", "rejected", "failed"}},
									"completed_at": bson.M{"bsonType": "date"},
								},
							},
						},
					},
				},
			},
		},
		TerminalsCollection: {
			"$jsonSchema": bson.M{
				"bsonType": "object",
				"required": bson.A{"owner_id", "session_id", "generation", "operation_id", "request_fingerprint", "title", "argv", "working_dir", "environment", "columns", "rows", "runtime_incarnation", "process_profile_id", "process_profile_digest", "state", "controller_epoch", "earliest_cursor", "latest_cursor", "output_truncated", "created_at"},
				"properties": bson.M{
					"owner_id": bson.M{"bsonType": "string", "minLength": 1}, "session_id": bson.M{"bsonType": "string", "minLength": 1},
					"purpose": bson.M{"enum": bson.A{terminal.PurposeWorkspace, terminal.PurposeCodexLogin}}, "target_generation": bson.M{"bsonType": "string", "minLength": 1},
					"generation": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1}, "operation_id": bson.M{"bsonType": "string", "minLength": 1},
					"request_fingerprint": bson.M{"bsonType": "string", "minLength": 64, "maxLength": 64}, "title": bson.M{"bsonType": "string", "minLength": 1, "maxLength": 80}, "title_revision": bson.M{"bsonType": bson.A{"long", "int"}, "minimum": 0}, "title_updated_at": bson.M{"bsonType": "date"},
					"open_outcome":          bson.M{"enum": bson.A{terminal.OpenOutcomeRejectedBeforeAcceptance}},
					"open_error_code":       bson.M{"bsonType": "string", "minLength": 1},
					"open_error_message":    bson.M{"bsonType": "string", "minLength": 1},
					"open_error_reason":     bson.M{"bsonType": "string"},
					"close_operation_id":    bson.M{"bsonType": "string", "minLength": 1},
					"cleanup_status":        bson.M{"enum": bson.A{"unconfirmed", "confirmed"}},
					"cleanup_reason":        bson.M{"bsonType": "string"},
					"force_close_requested": bson.M{"bsonType": "bool"},
					"launch_kind":           bson.M{"enum": agentEnum("terminal")},
					"agent": bson.M{"bsonType": "object", "required": bson.A{"kind", "activity", "revision", "pending_input_count"}, "properties": bson.M{
						"kind": bson.M{"enum": agentEnum()}, "activity": bson.M{"enum": bson.A{"idle", "working", "needs_input", "unknown", "error"}},
						"model": bson.M{"bsonType": "string"}, "effort": bson.M{"bsonType": "string"}, "repository": bson.M{"bsonType": "string"}, "binding": bson.M{"bsonType": "string"}, "revision": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
						"binding_state": bson.M{"enum": bson.A{"unbound", "bound"}}, "observer_state": bson.M{"enum": bson.A{"initializing", "available", "degraded", "unsupported", "unverified"}},
						"model_state": bson.M{"enum": bson.A{"pending", "known", "stale", "unavailable", "not_applicable"}}, "effort_state": bson.M{"enum": bson.A{"pending", "known", "stale", "unavailable", "not_applicable"}}, "repository_state": bson.M{"enum": bson.A{"pending", "known", "stale", "unavailable", "not_applicable"}},
						"pending_input_count": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0}, "status_reason": bson.M{"bsonType": "string"}, "status_reason_code": bson.M{"bsonType": "string"}, "observed_at": bson.M{"bsonType": "date"},
					}},
					"argv": bson.M{"bsonType": "array", "minItems": 1, "items": bson.M{"bsonType": "string"}}, "working_dir": bson.M{"bsonType": "string", "minLength": 1},
					"environment": bson.M{"bsonType": "array", "items": bson.M{"bsonType": "string"}},
					"columns":     bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 2, "maximum": 500}, "rows": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 2, "maximum": 200},
					"runtime_incarnation": bson.M{"bsonType": "string", "minLength": 1}, "supervisor_pid": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1},
					"process_profile_id": bson.M{"bsonType": "string", "minLength": 1}, "process_profile_digest": bson.M{"bsonType": "string", "minLength": 64, "maxLength": 64},
					"process_spec_digest": bson.M{"bsonType": "string", "minLength": 64, "maxLength": 64},
					"payload_pid":         bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1}, "controller_id": bson.M{"bsonType": "string", "minLength": 1},
					"controller_epoch": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0}, "earliest_cursor": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
					"latest_cursor": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0}, "output_truncated": bson.M{"bsonType": "bool"},
					"display_state": bson.M{"enum": bson.A{string(terminal.DisplayLive), string(terminal.DisplayRestoring), string(terminal.DisplayPaused)}}, "display_reason": bson.M{"bsonType": "string"}, "display_cursor": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
					"exit_code": bson.M{"bsonType": bson.A{"int", "long"}}, "end_reason": bson.M{"enum": bson.A{string(terminal.EndShellExited), string(terminal.EndStartFailed), string(terminal.EndOutputLimitExceeded), string(terminal.EndUserTerminated), string(terminal.EndRuntimeLost), string(terminal.EndContainerStopped), string(terminal.EndContainerRestarted), string(terminal.EndTerminationUnconfirmed), string(terminal.EndUnknown), string(terminal.EndRuntimeIncompatible)}},
					"created_at": bson.M{"bsonType": "date"}, "started_at": bson.M{"bsonType": "date"}, "stop_requested_at": bson.M{"bsonType": "date"}, "ended_at": bson.M{"bsonType": "date"}, "closed_at": bson.M{"bsonType": "date"}, "detected_at": bson.M{"bsonType": "date"},
					"first_agent_bound_at":   bson.M{"bsonType": "date"},
					"initial_model_recorded": bson.M{"bsonType": "bool"},
					"state":                  bson.M{"enum": bson.A{string(terminal.StateStarting), string(terminal.StateRunning), string(terminal.StateStopping), string(terminal.StateEnded)}},
				},
			},
		},
		ExecutionsCollection: {
			"$jsonSchema": bson.M{
				"bsonType": "object",
				"required": bson.A{"owner_id", "status", "session_id", "idempotency_key", "argv", "working_dir", "environment", "created_at"},
				"properties": bson.M{
					"idempotency_key":  bson.M{"bsonType": "string", "minLength": 1},
					"owner_id":         bson.M{"bsonType": "string", "minLength": 1},
					"session_id":       bson.M{"bsonType": "string", "minLength": 1},
					"argv":             bson.M{"bsonType": "array", "minItems": 1, "items": bson.M{"bsonType": "string"}},
					"working_dir":      bson.M{"bsonType": "string", "minLength": 1},
					"environment":      bson.M{"bsonType": "array", "items": bson.M{"bsonType": "string"}},
					"accepted_at":      bson.M{"bsonType": "date"},
					"deadline_at":      bson.M{"bsonType": "date"},
					"policy_revision":  bson.M{"bsonType": "string"},
					"timeout_seconds":  bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1, "maximum": 86400},
					"spec_fingerprint": bson.M{"bsonType": "string", "minLength": 64, "maxLength": 64}, "runtime_incarnation": bson.M{"bsonType": "string", "minLength": 1},
					"process_profile_id": bson.M{"bsonType": "string", "minLength": 1}, "process_profile_digest": bson.M{"bsonType": "string", "minLength": 64, "maxLength": 64},
					"process_spec_digest": bson.M{"bsonType": "string", "minLength": 64, "maxLength": 64},
					"supervisor_pid":      bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1}, "payload_pid": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1},
					"earliest_cursor": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0}, "latest_cursor": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0}, "output_truncated": bson.M{"bsonType": "bool"},
					"created_at": bson.M{"bsonType": "date"}, "dispatching_at": bson.M{"bsonType": "date"}, "started_at": bson.M{"bsonType": "date"}, "cancel_requested_at": bson.M{"bsonType": "date"}, "finished_at": bson.M{"bsonType": "date"},
					"exit_code": bson.M{"bsonType": bson.A{"int", "long"}}, "failure": bson.M{"bsonType": "string"}, "reason": bson.M{"bsonType": "string"},
					"status": bson.M{"enum": bson.A{"queued", "dispatching", "running", "retry_waiting", "canceling", "succeeded", "failed", "canceled", "lost"}},
				},
			},
		},
		ResourceSamplesCollection: jsonSchema([]string{"captured_at", "total_cpus", "total_memory_bytes", "running_containers_memory_bytes", "running_containers_cpu_percent", "running_sessions", "sessions", "expires_at"}, bson.M{
			"captured_at": bson.M{"bsonType": "date"}, "expires_at": bson.M{"bsonType": "date"},
			"total_cpus": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0}, "total_memory_bytes": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"running_containers_memory_bytes": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"running_containers_cpu_percent":  bson.M{"bsonType": bson.A{"double", "int", "long"}, "minimum": 0}, "running_sessions": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"sessions": bson.M{"bsonType": "array"},
		}),
		StatisticsDiskCollection: jsonSchema([]string{"stream", "captured_at", "failed", "expires_at"}, bson.M{
			"stream":      bson.M{"enum": bson.A{"filesystem", "sandbox_disk"}},
			"captured_at": bson.M{"bsonType": "date"}, "expires_at": bson.M{"bsonType": "date"},
			"failed": bson.M{"bsonType": "bool"}, "filesystem": bson.M{"bsonType": "object"},
			"sandboxes": bson.M{"bsonType": "array"}, "shared": bson.M{"bsonType": "object"},
			"unknown_objects": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
		}),
		StatisticsComputeCollection: jsonSchema([]string{"captured_at", "coarse", "expires_at"}, bson.M{
			"captured_at": bson.M{"bsonType": "date"}, "expires_at": bson.M{"bsonType": "date"},
			"coarse": bson.M{"bsonType": "bool"}, "sandboxes": bson.M{"bsonType": "object"},
		}),
		SandboxPIDSamplesCollection: jsonSchema([]string{"installation_id", "sandbox_id", "container_id", "runtime_incarnation", "observed_bucket", "observed_at", "pids_current", "pids_unlimited", "expires_at"}, bson.M{
			"installation_id":     bson.M{"bsonType": "string", "minLength": 1},
			"sandbox_id":          bson.M{"bsonType": "string", "minLength": 1},
			"container_id":        bson.M{"bsonType": "string", "minLength": 1},
			"runtime_incarnation": bson.M{"bsonType": "string", "minLength": 1},
			"observed_bucket":     bson.M{"bsonType": "date"},
			"observed_at":         bson.M{"bsonType": "date"},
			"expires_at":          bson.M{"bsonType": "date"},
			"pids_current":        bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"pids_max":            bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1},
			"pids_unlimited":      bson.M{"bsonType": "bool"},
			"pids_events_max":     bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
		}),
		ToolReleasesCollection: jsonSchema([]string{"tool", "version", "prerelease", "published_at", "source_identity", "source_url", "integrity", "created_at"}, bson.M{
			"tool": bson.M{"enum": bson.A{agents.Codex, "gitlab-cli"}}, "version": bson.M{"bsonType": "string", "minLength": 1},
			"prerelease": bson.M{"bsonType": "bool"}, "published_at": bson.M{"bsonType": "date"},
			"source_identity": bson.M{"bsonType": "string", "minLength": 1}, "source_url": bson.M{"bsonType": "string", "minLength": 1},
			"integrity": bson.M{"bsonType": "string", "minLength": 1}, "unavailable": bson.M{"bsonType": "string"}, "created_at": bson.M{"bsonType": "date"},
		}),
		ToolCatalogsCollection: componentCatalogValidator(),
		ToolArtifactsCollection: jsonSchema([]string{"platform", "base_image", "priority", "status", "generation", "cycle_started_at", "cycle_deadline", "execution_attempts", "dependency_checks", "created_at", "updated_at"}, bson.M{
			"kind": bson.M{"enum": bson.A{tools.ArtifactWorkspaceEnvironment}}, "environment": bson.M{"bsonType": "object"},
			"tool": bson.M{"enum": bson.A{agents.Codex, "gitlab-cli"}}, "version": bson.M{"bsonType": "string", "minLength": 1},
			"source_identity": bson.M{"bsonType": "string", "minLength": 1}, "source_url": bson.M{"bsonType": "string", "minLength": 1}, "integrity": bson.M{"bsonType": "string", "minLength": 1},
			"platform": bson.M{"bsonType": "string", "minLength": 1}, "base_image": bson.M{"bsonType": "string", "minLength": 1}, "recipe_revision": bson.M{"bsonType": "string", "minLength": 1},
			"cycle_started_at": bson.M{"bsonType": "date"}, "cycle_deadline": bson.M{"bsonType": "date"}, "execution_attempts": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0, "maximum": tools.ArtifactMaxAttempts}, "dependency_checks": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0}, "progress": bson.M{"bsonType": "object"},
			"priority": bson.M{"bsonType": bson.A{"int", "long"}}, "status": bson.M{"enum": bson.A{tools.ArtifactReserved, tools.ArtifactQueued, tools.ArtifactBuilding, tools.ArtifactReady, tools.ArtifactFailed}},
			"admission_slot":         bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"reservation_owner":      bson.M{"bsonType": "string", "minLength": 1},
			"reservation_expires_at": bson.M{"bsonType": "date"},
			"local_image":            bson.M{"bsonType": "object"}, "attempt": bson.M{"bsonType": "object"}, "verification_requested": bson.M{"bsonType": "bool"},
			"stage": bson.M{"bsonType": "string"}, "image": bson.M{"bsonType": "string", "minLength": 1}, "evidence": bson.M{"bsonType": "string"}, "probe_profile": bson.M{"bsonType": "string", "minLength": 1}, "codex_capabilities": bson.M{"bsonType": "object"}, "failure": bson.M{"bsonType": "string"},
			"build_input": bson.M{"bsonType": "binData"}, "build_input_digest": bson.M{"bsonType": "string", "minLength": 64, "maxLength": 64},
			"claimant": bson.M{"bsonType": "string"}, "generation": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0}, "lease_expires_at": bson.M{"bsonType": "date"},
			"next_attempt_at":                   bson.M{"bsonType": "date"},
			"cleanup_pending":                   bson.M{"bsonType": "bool"},
			"cleanup_attempts":                  bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"cleanup_next_attempt_at":           bson.M{"bsonType": "date"},
			"cleanup_failure":                   bson.M{"bsonType": "string", "maxLength": 2048},
			"cleanup_blocked":                   bson.M{"bsonType": "bool"},
			"cleanup_blocked_at":                bson.M{"bsonType": "date"},
			"capability_retry_pending":          bson.M{"bsonType": "bool"},
			"capability_retry_claimant":         bson.M{"bsonType": "string", "minLength": 1},
			"capability_retry_generation":       bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"capability_retry_attempts":         bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"capability_retry_lease_expires_at": bson.M{"bsonType": "date"},
			"capability_retry_next_attempt_at":  bson.M{"bsonType": "date"},
			"capability_retry_failure":          bson.M{"bsonType": "string", "maxLength": 4096},
			"last_failure":                      toolFailureSchema(),
			"failure_history":                   bson.M{"bsonType": "array", "maxItems": 5, "items": toolFailureSchema()},
			"build_failure_count":               bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"infrastructure_retries":            bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"retry_receipt":                     bson.M{"bsonType": "object"},
			"created_at":                        bson.M{"bsonType": "date"}, "updated_at": bson.M{"bsonType": "date"},
			"take_seq": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"taken_at": bson.M{"bsonType": "date"},
			"eviction": artifactEvictionSchema(),
			"retention_hold": bson.M{"bsonType": "object", "required": bson.A{"reason", "generation", "observed_at"}, "properties": bson.M{
				"reason": bson.M{"bsonType": "string", "minLength": 1}, "generation": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0}, "observed_at": bson.M{"bsonType": "date"},
			}},
			"manual_eviction": bson.M{"bsonType": "object", "required": bson.A{"generation", "state", "requested_at"}, "properties": bson.M{
				"generation": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0}, "state": bson.M{"enum": bson.A{tools.ManualEvictionRequested, tools.ManualEvictionHeld, tools.ManualEvictionChanged}},
				"reason": bson.M{"bsonType": "string"}, "requested_at": bson.M{"bsonType": "date"}, "decided_at": bson.M{"bsonType": "date"},
			}},
		}),
		ToolWorkerStateCollection: jsonSchema([]string{"instance_id", "configuration_fingerprint", "status", "heartbeat_at", "requested_revision", "completed_revision", "target_build_keys", "updated_at"}, bson.M{
			"preparation_concurrency":           bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1, "maximum": maxLegacyPreparationConcurrency},
			"preparation_effective_concurrency": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0, "maximum": maxLegacyPreparationConcurrency},
			"preparation_configured_revision":   bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1},
			"preparation_effective_revision":    bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"preparation_revision":              bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 1},
			"preparation_applied_at":            bson.M{"bsonType": "date"},
			"preparation_slots":                 bson.M{"bsonType": "array", "items": bson.M{"bsonType": "object", "required": bson.A{"operation_id", "worker_id", "kind", "stage", "started_at", "lease_until"}}},

			"instance_id": bson.M{"bsonType": "string", "minLength": 1}, "configuration_fingerprint": bson.M{"bsonType": "string", "minLength": 64, "maxLength": 64},
			"status": bson.M{"enum": bson.A{"ready", "blocked", "degraded"}}, "heartbeat_at": bson.M{"bsonType": "date"}, "updated_at": bson.M{"bsonType": "date"},
			"requested_revision": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0}, "completed_revision": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"target_build_keys": bson.M{"bsonType": "array", "maxItems": 2, "items": bson.M{"bsonType": "string", "minLength": 64, "maxLength": 64}},
			"last_failure":      toolFailureSchema(), "last_successful_refresh": bson.M{"bsonType": "date"}, "last_successful_build": bson.M{"bsonType": "date"},
			"retention_requested": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"retention_completed": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"retention_pass":      bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"retention_cursor":    bson.M{"bsonType": "string"},
			"retention_consumers": bson.M{"bsonType": "object", "required": bson.A{"manager_generation", "protocol", "recorded_at"}},
			// Display only, written by the live Worker and never read by a decision.
			"service_images": serviceImageReportSchema(),
		}),
		StorageCollection: jsonSchema([]string{"requested", "completed"}, bson.M{
			"requested": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0}, "completed": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"changed": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0}, "snapshot": bson.M{"bsonType": "object", "required": bson.A{"revision", "observed_at", "engine", "categories"}},
			"failure": bson.M{"bsonType": "object", "required": bson.A{"revision", "reason", "at"}},
			"settings": bson.M{"bsonType": "object", "required": bson.A{"revision"}, "properties": bson.M{
				"revision": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0}, "companion_projects": bson.M{"bsonType": "array", "maxItems": 8, "items": bson.M{"bsonType": "string", "minLength": 1, "maxLength": 128}},
			}},
		}),
		InstallationsCollection: jsonSchema([]string{"installation_id", "created_at"}, bson.M{
			"installation_id": bson.M{"bsonType": "string", "minLength": 32, "maxLength": 32},
			"created_at":      bson.M{"bsonType": "date"},
		}),
		ManagerLocksCollection: jsonSchema([]string{"holder_id", "generation", "revision", "acquired_at", "confirmed_at", "expires_at"}, bson.M{
			"holder_id":    bson.M{"bsonType": "string", "minLength": 32, "maxLength": 32},
			"generation":   bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"revision":     bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"acquired_at":  bson.M{"bsonType": "date"},
			"confirmed_at": bson.M{"bsonType": "date"},
			"expires_at":   bson.M{"bsonType": "date"},
		}),
	}
	validators[ToolArtifactsCollection]["$jsonSchema"].(bson.M)["oneOf"] = bson.A{
		bson.M{"required": bson.A{"tool", "version", "source_identity", "source_url", "integrity", "recipe_revision"}, "not": bson.M{"required": bson.A{"kind"}}},
		bson.M{"required": bson.A{"kind", "environment", "build_input", "build_input_digest"}},
	}
	validators[CoarseResourceSamplesCollection] = validators[ResourceSamplesCollection]
	validators[ToolUnitsCollection] = toolUnitValidator()
	return validators
}

func artifactEvictionSchema() bson.M {
	return bson.M{"bsonType": "object", "required": bson.A{"phase", "reason", "generation", "local_image", "started_at"}, "properties": bson.M{
		"phase": bson.M{"enum": bson.A{tools.EvictionRemoving, tools.EvictionEvicted}}, "reason": bson.M{"bsonType": "string", "minLength": 1},
		"generation": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0}, "attempt_id": bson.M{"bsonType": "string"},
		"local_image": bson.M{"bsonType": "object"}, "started_at": bson.M{"bsonType": "date"}, "evicted_at": bson.M{"bsonType": "date"},
	}}
}

func toolFailureSchema() bson.M {
	return bson.M{"bsonType": "object", "required": bson.A{"class", "code", "stage", "message", "occurred_at"}, "properties": bson.M{
		"class": bson.M{"enum": bson.A{tools.FailureInfrastructure, tools.FailureBuild, tools.FailureIntegrity, tools.FailureConfiguration, tools.FailureCompatibility}},
		"code":  bson.M{"bsonType": "string", "minLength": 1}, "stage": bson.M{"bsonType": "string", "minLength": 1}, "message": bson.M{"bsonType": "string", "minLength": 1, "maxLength": 2048},
		"occurred_at": bson.M{"bsonType": "date"}, "attempt_id": bson.M{"bsonType": "string"}, "generation": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
		"exit_code": bson.M{"bsonType": bson.A{"int", "long"}}, "details": bson.M{"bsonType": "string", "maxLength": 4096},
	}}
}

func processProfileSchema() bson.M {
	return bson.M{
		"bsonType": "object",
		"required": bson.A{"version", "id", "digest", "user", "uid", "gid", "groups", "home", "shell", "path", "locale"},
		"properties": bson.M{
			"version":     bson.M{"enum": bson.A{1}},
			"id":          bson.M{"enum": bson.A{"sandbox-user-v1"}},
			"digest":      bson.M{"bsonType": "string", "minLength": 64, "maxLength": 64},
			"user":        bson.M{"enum": bson.A{"sandbox"}},
			"uid":         bson.M{"bsonType": "long", "minimum": 1000, "maximum": 1000},
			"gid":         bson.M{"bsonType": "long", "minimum": 1000, "maximum": 1000},
			"groups":      bson.M{"bsonType": "array", "maxItems": 0, "items": bson.M{"bsonType": "long"}},
			"home":        bson.M{"enum": bson.A{"/home/sandbox"}},
			"shell":       bson.M{"enum": bson.A{"/bin/bash"}},
			"path":        bson.M{"bsonType": "string", "minLength": 1},
			"locale":      bson.M{"enum": bson.A{"C.UTF-8"}},
			"config_home": bson.M{"bsonType": "string", "minLength": 1},
			"codex_home":  bson.M{"bsonType": "string", "minLength": 1},
		},
	}
}

func (s *Store) InsertExecution(ctx context.Context, record execution.Record) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	_, err := s.database.Collection(ExecutionsCollection).InsertOne(ctx, record)
	if mongo.IsDuplicateKeyError(err) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) ExecutionByID(ctx context.Context, id string) (execution.Record, error) {
	var record execution.Record
	err := s.database.Collection(ExecutionsCollection).FindOne(ctx, bson.M{"_id": id}).Decode(&record)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return execution.Record{}, execution.ErrNotFound
	}
	return record, err
}

func (s *Store) ExecutionByIdempotencyKey(ctx context.Context, sessionID, key string) (execution.Record, error) {
	var record execution.Record
	err := s.database.Collection(ExecutionsCollection).FindOne(ctx, bson.M{"session_id": sessionID, "idempotency_key": key}).Decode(&record)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return execution.Record{}, execution.ErrNotFound
	}
	return record, err
}

func (s *Store) UpdateExecution(ctx context.Context, id string, from, to execution.State, fields map[string]any) (bool, error) {
	if from.Terminal() && from != to {
		return false, errors.New("terminal execution result is immutable")
	}
	set := bson.M{"status": to}
	for key, value := range fields {
		set[key] = value
	}
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	result, err := s.database.Collection(ExecutionsCollection).UpdateOne(ctx, bson.M{"_id": id, "status": from}, bson.M{"$set": set})
	return err == nil && result.MatchedCount == 1, err
}

func (s *Store) ListIncompleteExecutions(ctx context.Context) ([]execution.Record, error) {
	cursor, err := s.database.Collection(ExecutionsCollection).Find(ctx, bson.M{"status": bson.M{"$in": bson.A{
		execution.StateQueued, execution.StateDispatching, execution.StateRunning, execution.StateRetryWaiting, execution.StateCanceling,
	}}})
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	var records []execution.Record
	if err := cursor.All(ctx, &records); err != nil {
		return nil, err
	}
	return records, nil
}

func (s *Store) ListSessionExecutions(ctx context.Context, ownerID, sessionID string, before time.Time, beforeID string, limit int) ([]execution.Record, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	filter := bson.M{"owner_id": ownerID, "session_id": sessionID}
	if !before.IsZero() {
		filter["$or"] = bson.A{bson.M{"created_at": bson.M{"$lt": before}}, bson.M{"created_at": before, "_id": bson.M{"$lt": beforeID}}}
	}
	cursor, err := s.database.Collection(ExecutionsCollection).Find(ctx, filter,
		options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}, {Key: "_id", Value: -1}}).SetLimit(int64(limit)))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	var records []execution.Record
	if err := cursor.All(ctx, &records); err != nil {
		return nil, err
	}
	return records, nil
}

func serviceImageReportSchema() bson.M {
	return bson.M{"bsonType": "object", "required": bson.A{"instance_id", "updated_at", "images"}, "properties": bson.M{
		"instance_id": bson.M{"bsonType": "string", "minLength": 1}, "updated_at": bson.M{"bsonType": "date"},
		"images": bson.M{"bsonType": "array", "maxItems": tools.ServiceImageReportLimit, "items": bson.M{
			"bsonType": "object", "required": bson.A{"service", "version", "image", "platform", "state", "observed_at"},
			"properties": bson.M{
				"service": bson.M{"bsonType": "string", "minLength": 1}, "version": bson.M{"bsonType": "string"},
				"image": bson.M{"bsonType": "string", "minLength": 1}, "platform": bson.M{"bsonType": "string", "minLength": 1},
				"state": bson.M{"enum": bson.A{tools.ServiceImageAvailable, tools.ServiceImagePulling, tools.ServiceImageWaitingForDownload,
					tools.ServiceImageWaiting, tools.ServiceImageBlocked, tools.ServiceImageUnknown}},
				"reason_code": bson.M{"bsonType": "string"}, "reason": bson.M{"bsonType": "string"},
				"next_attempt_at": bson.M{"bsonType": "date"}, "observed_at": bson.M{"bsonType": "date"},
			},
		}},
	}}
}

func jsonSchema(required []string, properties bson.M) bson.M {
	return bson.M{"$jsonSchema": bson.M{"bsonType": "object", "required": required, "properties": properties}}
}

func lifecycleDeleteIntentSchema() bson.M {
	return bson.M{
		"bsonType": "object", "required": bson.A{"operation_id", "force", "requested_at"},
		"properties": bson.M{
			"operation_id": bson.M{"bsonType": "string", "minLength": 1},
			"force":        bson.M{"bsonType": "bool"},
			"requested_at": bson.M{"bsonType": "date"},
		},
	}
}

func lifecycleStepEnums() bson.A {
	return bson.A{
		string(session.StepResolveSpec), string(session.StepEnsureDownloadCache), string(session.StepEnsureWorkspace), string(session.StepWorkspaceRecorded),
		string(session.StepEnsureServiceNetwork), string(session.StepEnsureServiceImage), string(session.StepEnsureServiceVolume), string(session.StepEnsureServiceContainer), string(session.StepObserveService),
		string(session.StepInitialStart), string(session.StepVerifyRuntime), string(session.StepMaterializeWorkspace),
		string(session.StepPrepareRepository), string(session.StepVerifyPreparation), string(session.StepComplete),
		string(session.StepObserveReady), string(session.StepFailed), string(session.StepDeleteAccept),
		string(session.StepCloseAdmission), string(session.StepInspectClose), string(session.StepReopenAdmission),
		string(session.StepDeleteResources), string(session.StepConfirmDeleted), string(session.StepStopWorkspace), string(session.StepStopServices), string(session.StepRecoverStopped),
	}
}

func isNamespaceExists(err error) bool {
	var commandError mongo.CommandError
	return errors.As(err, &commandError) && commandError.Code == 48
}

func (s *Store) ensureIndexes(ctx context.Context) error {
	// Sandboxes share colors once there are more of them than colors.
	if err := s.dropIndexIfExists(ctx, SessionsCollection, "owner_display_color_unique"); err != nil {
		return err
	}
	return s.ensureIndexesOf(ctx, collectionNames[:])
}

// indexDefinitions are the indexes of every owned collection.
func indexDefinitions() map[string][]mongo.IndexModel {
	return map[string][]mongo.IndexModel{
		TabClosesCollection:    {{Keys: bson.D{{Key: "state", Value: 1}}}, {Keys: bson.D{{Key: "owner_id", Value: 1}, {Key: "session_id", Value: 1}, {Key: "state", Value: 1}}}},
		DeletedFilesCollection: {{Keys: bson.D{{Key: "installation_id", Value: 1}, {Key: "deleted_at", Value: 1}}}},
		OwnersCollection: {
			{Keys: bson.D{{Key: "username", Value: 1}}, Options: options.Index().SetName("username_unique").SetUnique(true)},
		},
		WebSessionsCollection: {
			{Keys: bson.D{{Key: "token_hash", Value: 1}}, Options: options.Index().SetName("token_hash_unique").SetUnique(true)},
			{Keys: bson.D{{Key: "expires_at", Value: 1}}, Options: options.Index().SetName("expires_at_ttl").SetExpireAfterSeconds(0)},
		},
		MobileDevicesCollection: {
			{Keys: bson.D{{Key: "owner_id", Value: 1}, {Key: "expires_at", Value: 1}}, Options: options.Index().SetName("owner_expires_at")},
			{Keys: bson.D{{Key: "expires_at", Value: 1}}, Options: options.Index().SetName("expires_at_ttl").SetExpireAfterSeconds(0)},
		},
		ServiceTokensCollection: {
			{Keys: bson.D{{Key: "name", Value: 1}}, Options: options.Index().SetName("name_unique").SetUnique(true)},
			{Keys: bson.D{{Key: "token_hash", Value: 1}}, Options: options.Index().SetName("token_hash_unique").SetUnique(true)},
		},
		CredentialsCollection: {
			{Keys: bson.D{{Key: "kind", Value: 1}, {Key: "name", Value: 1}}, Options: options.Index().SetName("kind_name_unique").SetUnique(true)},
		},
		SessionsCollection: {
			{Keys: bson.D{{Key: "idempotency_key", Value: 1}}, Options: options.Index().SetName("idempotency_key_unique").SetUnique(true)},
			{Keys: bson.D{{Key: "owner_id", Value: 1}, {Key: "namespace_slot", Value: 1}}, Options: options.Index().SetName("owner_namespace_slot_unique").SetUnique(true).SetPartialFilterExpression(bson.M{"namespace_slot": bson.M{"$exists": true}})},
			{Keys: bson.D{{Key: "owner_id", Value: 1}, {Key: "display_identity.name", Value: 1}}, Options: options.Index().SetName("owner_display_name_unique").SetUnique(true).SetPartialFilterExpression(bson.M{"namespace_slot": bson.M{"$exists": true}})},
			{Keys: bson.D{{Key: "owner_id", Value: 1}, {Key: "status", Value: 1}, {Key: "created_at", Value: -1}}, Options: options.Index().SetName("owner_status_created_at")},
			{Keys: bson.D{{Key: "lifecycle.next_attempt_at", Value: 1}, {Key: "_id", Value: 1}}, Options: options.Index().SetName("lifecycle_due")},
			{Keys: bson.D{{Key: "owner_id", Value: 1}, {Key: "first_ready_at", Value: -1}, {Key: "tools.name", Value: 1}, {Key: "tools.version", Value: 1}}, Options: options.Index().SetName("owner_tool_history")},
			{Keys: bson.D{{Key: "owner_id", Value: 1}, {Key: "repository_id", Value: 1}, {Key: "first_work_ready_at", Value: -1}}, Options: options.Index().SetName("owner_repository_work_history")},
			// The viewer's own sandboxes of one profile release, newest first,
			// for the profile's last-start marks.
			{Keys: bson.D{{Key: "owner_id", Value: 1}, {Key: "profile_id", Value: 1}, {Key: "release_id", Value: 1}, {Key: "created_at", Value: -1}}, Options: options.Index().SetName("owner_profile_release_history")},
		},
		TerminalsCollection: {
			{Keys: bson.D{{Key: "session_id", Value: 1}, {Key: "operation_id", Value: 1}}, Options: options.Index().SetName("session_operation_unique").SetUnique(true)},
			{Keys: bson.D{{Key: "owner_id", Value: 1}, {Key: "session_id", Value: 1}, {Key: "created_at", Value: 1}, {Key: "_id", Value: 1}}, Options: options.Index().SetName("owner_session_terminal_list")},
			{Keys: bson.D{{Key: "state", Value: 1}, {Key: "session_id", Value: 1}}, Options: options.Index().SetName("terminal_incomplete_state")},
		},
		ExecutionsCollection: {
			{Keys: bson.D{{Key: "owner_id", Value: 1}, {Key: "agent.model", Value: 1}, {Key: "created_at", Value: -1}, {Key: "_id", Value: -1}}, Options: options.Index().SetName(claudeWindowIndex).SetPartialFilterExpression(claudeWindowEvidenceFilter())},
			{Keys: bson.D{{Key: "session_id", Value: 1}, {Key: "idempotency_key", Value: 1}}, Options: options.Index().SetName("session_idempotency_unique").SetUnique(true)},
			{Keys: bson.D{{Key: "session_id", Value: 1}, {Key: "status", Value: 1}, {Key: "created_at", Value: -1}}, Options: options.Index().SetName("session_status_created_at")},
			{Keys: bson.D{{Key: "owner_id", Value: 1}, {Key: "session_id", Value: 1}, {Key: "created_at", Value: -1}, {Key: "_id", Value: -1}}, Options: options.Index().SetName("owner_session_execution_page")},
		},
		ResourceSamplesCollection: {
			{Keys: bson.D{{Key: "captured_at", Value: 1}}, Options: options.Index().SetName("captured_at")},
			{Keys: bson.D{{Key: "expires_at", Value: 1}}, Options: options.Index().SetName("expires_at_ttl").SetExpireAfterSeconds(0)},
		},
		CoarseResourceSamplesCollection: {
			{Keys: bson.D{{Key: "captured_at", Value: 1}}, Options: options.Index().SetName("captured_at")},
			{Keys: bson.D{{Key: "expires_at", Value: 1}}, Options: options.Index().SetName("expires_at_ttl").SetExpireAfterSeconds(0)},
		},
		StatisticsDiskCollection: {
			{Keys: bson.D{{Key: "stream", Value: 1}, {Key: "captured_at", Value: 1}}, Options: options.Index().SetName("stream_captured_at")},
			{Keys: bson.D{{Key: "stream", Value: 1}, {Key: "failed", Value: 1}, {Key: "captured_at", Value: 1}}, Options: options.Index().SetName("stream_failed_captured_at")},
			{Keys: bson.D{{Key: "expires_at", Value: 1}}, Options: options.Index().SetName("expires_at_ttl").SetExpireAfterSeconds(0)},
		},
		StatisticsComputeCollection: {
			{Keys: bson.D{{Key: "coarse", Value: 1}, {Key: "captured_at", Value: 1}}, Options: options.Index().SetName("coarse_captured_at")},
			{Keys: bson.D{{Key: "expires_at", Value: 1}}, Options: options.Index().SetName("expires_at_ttl").SetExpireAfterSeconds(0)},
		},
		SandboxPIDSamplesCollection: {
			{Keys: bson.D{{Key: "sandbox_id", Value: 1}, {Key: "observed_at", Value: -1}}, Options: options.Index().SetName("sandbox_observed_at")},
			{Keys: bson.D{{Key: "sandbox_id", Value: 1}, {Key: "runtime_incarnation", Value: 1}, {Key: "observed_bucket", Value: 1}}, Options: options.Index().SetName("sandbox_incarnation_bucket_unique").SetUnique(true)},
			{Keys: bson.D{{Key: "expires_at", Value: 1}}, Options: options.Index().SetName("expires_at_ttl").SetExpireAfterSeconds(0)},
		},
		InstallationsCollection: {},
		ConversationsCollection: {
			{Keys: bson.D{{Key: "owner_id", Value: 1}, {Key: "idempotency_key", Value: 1}}, Options: options.Index().SetName("owner_idempotency_unique").SetUnique(true)},
			{Keys: bson.D{{Key: "status", Value: 1}}, Options: options.Index().SetName("conversation_status")},
			// One open conversation per sandbox: an adoption claims it.
			{Keys: bson.D{{Key: "open_session", Value: 1}}, Options: options.Index().SetName(openSessionIndex).SetUnique(true).
				SetPartialFilterExpression(bson.M{"open_session": bson.M{"$type": "string"}})},
			{Keys: bson.D{{Key: "launch_session", Value: 1}}, Options: options.Index().SetName(launchSessionIndex).SetUnique(true).
				SetPartialFilterExpression(bson.M{"launch_session": bson.M{"$type": "string"}})},
			{Keys: bson.D{{Key: "session_id", Value: 1}, {Key: "status", Value: 1}}, Options: options.Index().SetName("session_status")},
			{Keys: bson.D{{Key: "session_id", Value: 1}, {Key: "owner_id", Value: 1}, {Key: "created_at", Value: -1}, {Key: "_id", Value: -1}}, Options: options.Index().SetName("session_conversation_history")},
			// The history limit removes the message sets of the conversations
			// that ended first, and finishes a removal it left marked.
			{Keys: bson.D{{Key: "stopped_at", Value: 1}, {Key: "_id", Value: 1}}, Options: options.Index().SetName("stopped_at_order").
				SetPartialFilterExpression(bson.M{"stopped_at": bson.M{"$exists": true}})},
			{Keys: bson.D{{Key: "messages_removed_at", Value: 1}}, Options: options.Index().SetName("messages_removed").
				SetPartialFilterExpression(bson.M{"messages_removed_at": bson.M{"$exists": true}})},
		},
		ConversationEventsCollection: {
			{Keys: bson.D{{Key: "conversation_id", Value: 1}, {Key: "seq", Value: 1}}, Options: options.Index().SetName("conversation_seq_unique").SetUnique(true)},
			// The history limit removes the oldest events first.
			{Keys: bson.D{{Key: "at", Value: 1}, {Key: "_id", Value: 1}}, Options: options.Index().SetName("at_order")},
		},
		ConversationRetentionCollection: {
			{Keys: bson.D{{Key: "kind", Value: 1}, {Key: "_id", Value: 1}}, Options: options.Index().SetName("kind_order")},
		},
		ConversationMessagesCollection: {
			// One message per key and conversation: the payload of the request
			// that created it carries the key.
			{Keys: bson.D{{Key: "conversation_id", Value: 1}, {Key: "idempotency_key", Value: 1}}, Options: options.Index().SetName("conversation_key_unique").SetUnique(true).
				SetPartialFilterExpression(bson.M{"idempotency_key": bson.M{"$type": "string"}})},
			{Keys: bson.D{{Key: "conversation_id", Value: 1}}, Options: options.Index().SetName("conversation")},
		},
		RecentConfigurationsCollection: {
			{Keys: append(bson.D{{Key: "owner_id", Value: 1}}, recentConfigurationsSort()...), Options: options.Index().SetName(recentConfigurationsOrder)},
		},
		MattermostLinksCollection: mattermostLinkIndexes(),
		TelegramLinksCollection:   telegramLinkIndexes(),
		ManagerLocksCollection: {
			{Keys: bson.D{{Key: "expires_at", Value: 1}}, Options: options.Index().SetName("expires_at")},
		},
		ToolReleasesCollection: {
			{Keys: bson.D{{Key: "tool", Value: 1}, {Key: "version", Value: 1}}, Options: options.Index().SetName("tool_version_unique").SetUnique(true)},
			{Keys: bson.D{{Key: "tool", Value: 1}, {Key: "published_at", Value: -1}, {Key: "version", Value: 1}}, Options: options.Index().SetName("tool_release_search")},
		},
		ToolCatalogsCollection: {
			{Keys: bson.D{{Key: "key.source", Value: 1}}, Options: options.Index().SetName("component_source_owner_unique").SetUnique(true).SetPartialFilterExpression(bson.M{"refresh.phase": tools.CatalogRunning})},
			{Keys: bson.D{{Key: "key.source", Value: 1}, {Key: "refresh.phase", Value: 1}, {Key: "refresh.next_attempt_at", Value: 1}, {Key: "refresh.started_at", Value: 1}}, Options: options.Index().SetName("component_refresh_due")},
		},
		ToolArtifactsCollection: {
			{Keys: bson.D{{Key: "status", Value: 1}, {Key: "priority", Value: -1}, {Key: "created_at", Value: 1}}, Options: options.Index().SetName("artifact_claim")},
			{Keys: bson.D{{Key: "status", Value: 1}, {Key: "recipe_revision", Value: 1}, {Key: "capability_retry_pending", Value: 1}, {Key: "capability_retry_next_attempt_at", Value: 1}}, Options: options.Index().SetName("artifact_capability_retry")},
			{Keys: bson.D{{Key: "status", Value: 1}, {Key: "cleanup_pending", Value: 1}, {Key: "cleanup_next_attempt_at", Value: 1}, {Key: "created_at", Value: 1}, {Key: "_id", Value: 1}}, Options: options.Index().SetName("artifact_cleanup")},
			{Keys: bson.D{{Key: "lease_expires_at", Value: 1}}, Options: options.Index().SetName("artifact_lease")},
			{Keys: bson.D{{Key: "admission_slot", Value: 1}}, Options: options.Index().SetName("active_artifact_slot_unique").SetUnique(true).SetPartialFilterExpression(bson.M{"status": bson.M{"$in": bson.A{tools.ArtifactReserved, tools.ArtifactQueued, tools.ArtifactBuilding}}, "admission_slot": bson.M{"$exists": true}})},
		},
		ToolUnitsCollection: {
			{Keys: bson.D{{Key: "status", Value: 1}, {Key: "next_attempt_at", Value: 1}, {Key: "created_at", Value: 1}}, Options: options.Index().SetName("tool_unit_due")},
			{Keys: bson.D{{Key: "source", Value: 1}, {Key: "next_attempt_at", Value: -1}}, Options: options.Index().SetName("tool_unit_source_wait")},
		},
		EnvironmentProfilesCollection: {
			{Keys: bson.D{{Key: "owner_id", Value: 1}, {Key: "name", Value: 1}}, Options: options.Index().SetName("active_owner_name_unique").SetUnique(true).SetPartialFilterExpression(bson.M{"active": true})},
			{Keys: bson.D{{Key: "owner_id", Value: 1}, {Key: "created_at", Value: 1}}, Options: options.Index().SetName("owner_created_at")},
		},
	}
}

// ensureIndexesOf builds the indexes of names; existing ones are kept.
func (s *Store) ensureIndexesOf(ctx context.Context, names []string) error {
	definitions := indexDefinitions()
	for _, collection := range names {
		if len(definitions[collection]) == 0 {
			continue
		}
		if err := s.checkMutation(); err != nil {
			return err
		}
		if _, err := s.database.Collection(collection).Indexes().CreateMany(ctx, definitions[collection]); err != nil {
			return fmt.Errorf("create indexes for %s: %w", collection, err)
		}
	}
	return nil
}

func (s *Store) Check(ctx context.Context) error {
	if s == nil || s.client == nil {
		return errors.New("MongoDB store is not initialized")
	}
	if ctx == nil {
		return errors.New("context is required")
	}
	if err := timedPing(ctx, slog.Default(), func(ctx context.Context) error { return s.client.Ping(ctx, readpref.Primary()) }); err != nil {
		return fmt.Errorf("ping MongoDB: %w", err)
	}
	return nil
}

func (s *Store) Close(ctx context.Context) error {
	if s == nil || s.client == nil {
		return nil
	}
	if ctx == nil {
		return errors.New("context is required")
	}
	if err := s.client.Disconnect(ctx); err != nil {
		return fmt.Errorf("disconnect MongoDB: %w", err)
	}
	return nil
}

func (s *Store) InstallationID(ctx context.Context) (string, error) {
	candidateBytes := make([]byte, 16)
	if _, err := rand.Read(candidateBytes); err != nil {
		return "", fmt.Errorf("generate installation ID: %w", err)
	}
	candidate := hex.EncodeToString(candidateBytes)
	_, err := s.database.Collection(InstallationsCollection).UpdateOne(ctx,
		bson.M{"_id": "installation"},
		bson.M{"$setOnInsert": bson.M{"installation_id": candidate, "created_at": time.Now().UTC()}},
		options.UpdateOne().SetUpsert(true),
	)
	if err != nil && !mongo.IsDuplicateKeyError(err) {
		return "", fmt.Errorf("persist installation ID: %w", err)
	}
	var record struct {
		InstallationID string `bson:"installation_id"`
	}
	if err := s.database.Collection(InstallationsCollection).FindOne(ctx, bson.M{"_id": "installation"}).Decode(&record); err != nil {
		return "", fmt.Errorf("read installation ID: %w", err)
	}
	if len(record.InstallationID) != 32 {
		return "", errors.New("stored installation ID is invalid")
	}
	// Bootstrap the singleton separately because MongoDB forbids $expr in an
	// upsert predicate. Every later acquire is a single server-time conditional
	// update against this durable, initially expired record.
	_, err = s.database.Collection(ManagerLocksCollection).UpdateOne(ctx,
		bson.M{"_id": "manager"},
		bson.M{"$setOnInsert": bson.M{"holder_id": record.InstallationID, "generation": int64(0), "revision": int64(0), "acquired_at": time.Unix(0, 0).UTC(), "confirmed_at": time.Unix(0, 0).UTC(), "expires_at": time.Unix(0, 0).UTC()}},
		options.UpdateOne().SetUpsert(true),
	)
	if err != nil && !mongo.IsDuplicateKeyError(err) {
		return "", fmt.Errorf("bootstrap manager lock: %w", err)
	}
	return record.InstallationID, nil
}

func (s *Store) ReadInstallationID(ctx context.Context) (string, error) {
	var record struct {
		InstallationID string `bson:"installation_id"`
	}
	err := s.database.Collection(InstallationsCollection).FindOne(ctx, bson.M{"_id": "installation"}).Decode(&record)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read installation ID: %w", err)
	}
	if len(record.InstallationID) != 32 {
		return "", errors.New("stored installation ID is invalid")
	}
	return record.InstallationID, nil
}

func (s *Store) AcquireManagerLock(ctx context.Context, holderID string, ttl time.Duration) (installation.LeaseGrant, bool, error) {
	if ttl <= 0 {
		return installation.LeaseGrant{}, false, errors.New("manager lock TTL must be positive")
	}
	var result struct {
		Generation  int64     `bson:"generation"`
		Revision    int64     `bson:"revision"`
		ConfirmedAt time.Time `bson:"confirmed_at"`
		ExpiresAt   time.Time `bson:"expires_at"`
	}
	err := s.database.Collection(ManagerLocksCollection).FindOneAndUpdate(ctx,
		bson.M{"_id": "manager", "$or": bson.A{
			bson.M{"$expr": bson.M{"$lte": bson.A{"$expires_at", "$$NOW"}}},
			bson.M{"holder_id": holderID},
		}},
		mongo.Pipeline{bson.D{{Key: "$set", Value: bson.D{
			{Key: "holder_id", Value: holderID},
			{Key: "generation", Value: bson.D{{Key: "$add", Value: bson.A{bson.D{{Key: "$ifNull", Value: bson.A{"$generation", 0}}}, 1}}}},
			{Key: "revision", Value: int64(1)},
			{Key: "acquired_at", Value: "$$NOW"},
			{Key: "confirmed_at", Value: "$$NOW"},
			{Key: "expires_at", Value: bson.D{{Key: "$add", Value: bson.A{"$$NOW", ttl.Milliseconds()}}}},
		}}}},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	).Decode(&result)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return installation.LeaseGrant{}, false, nil
	}
	if err != nil {
		return installation.LeaseGrant{}, false, err
	}
	return installation.LeaseGrant{Generation: uint64(result.Generation), Revision: uint64(result.Revision), ValidFor: result.ExpiresAt.Sub(result.ConfirmedAt)}, true, nil
}

func (s *Store) RenewManagerLock(ctx context.Context, holderID string, ttl time.Duration) (installation.LeaseGrant, bool, error) {
	if ttl <= 0 {
		return installation.LeaseGrant{}, false, errors.New("manager lock TTL must be positive")
	}
	var result struct {
		Generation  int64     `bson:"generation"`
		Revision    int64     `bson:"revision"`
		ConfirmedAt time.Time `bson:"confirmed_at"`
		ExpiresAt   time.Time `bson:"expires_at"`
	}
	err := s.database.Collection(ManagerLocksCollection).FindOneAndUpdate(ctx,
		bson.M{"_id": "manager", "holder_id": holderID, "$expr": bson.M{"$gt": bson.A{"$expires_at", "$$NOW"}}},
		mongo.Pipeline{bson.D{{Key: "$set", Value: bson.D{
			{Key: "revision", Value: bson.D{{Key: "$add", Value: bson.A{bson.D{{Key: "$ifNull", Value: bson.A{"$revision", 0}}}, 1}}}},
			{Key: "confirmed_at", Value: "$$NOW"},
			{Key: "expires_at", Value: bson.D{{Key: "$add", Value: bson.A{"$$NOW", ttl.Milliseconds()}}}},
		}}}},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	).Decode(&result)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return installation.LeaseGrant{}, false, nil
	}
	if err != nil {
		return installation.LeaseGrant{}, false, err
	}
	return installation.LeaseGrant{Generation: uint64(result.Generation), Revision: uint64(result.Revision), ValidFor: result.ExpiresAt.Sub(result.ConfirmedAt)}, true, nil
}

func (s *Store) ReleaseManagerLock(ctx context.Context, holderID string) error {
	_, err := s.database.Collection(ManagerLocksCollection).UpdateOne(ctx,
		bson.M{"_id": "manager", "holder_id": holderID},
		bson.M{"$set": bson.M{"expires_at": time.Unix(0, 0).UTC()}},
	)
	return err
}

func (s *Store) OwnerCount(ctx context.Context) (int64, error) {
	return s.database.Collection(OwnersCollection).CountDocuments(ctx, bson.M{})
}

func (s *Store) CreateOwner(ctx context.Context, owner auth.Owner) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.database.Collection(OwnersCollection).InsertOne(ctx, owner)
	if mongo.IsDuplicateKeyError(err) {
		return auth.ErrAlreadyConfigured
	}
	return err
}

func (s *Store) OwnerByUsername(ctx context.Context, username string) (auth.Owner, error) {
	var owner auth.Owner
	err := s.authCollection(OwnersCollection).FindOne(ctx, bson.M{"username": username}).Decode(&owner)
	if errors.Is(err, mongo.ErrNoDocuments) {
		// A definite absence, distinct from a storage failure.
		return owner, fmt.Errorf("%w: %w", auth.ErrNotFound, err)
	}
	return owner, err
}

func (s *Store) OwnerByID(ctx context.Context, id string) (auth.Owner, error) {
	var owner auth.Owner
	err := s.authCollection(OwnersCollection).FindOne(ctx, bson.M{"_id": id}).Decode(&owner)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return owner, fmt.Errorf("%w: %w", auth.ErrNotFound, err)
	}
	return owner, err
}

func (s *Store) ReplaceOwnerCAS(ctx context.Context, expectedRevision int64, owner auth.Owner) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	filter := bson.M{"_id": owner.ID, "revision": expectedRevision}
	if expectedRevision == 0 {
		filter["$or"] = bson.A{bson.M{"revision": 0}, bson.M{"revision": bson.M{"$exists": false}}}
		delete(filter, "revision")
	}
	result, err := s.authCollection(OwnersCollection).ReplaceOne(ctx, filter, owner)
	if err != nil {
		return &writeoutcome.UnconfirmedError{Err: err}
	}
	if result.MatchedCount != 1 {
		return auth.ErrConflict
	}
	return nil
}

func (s *Store) ResetOwnerPassword(ctx context.Context, ownerID, passwordHash string, now time.Time) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	result, err := s.authCollection(OwnersCollection).UpdateOne(ctx,
		bson.M{"_id": ownerID},
		bson.M{
			"$set": bson.M{"password_hash": passwordHash, "setup_state": auth.SetupActive, "updated_at": now},
			// revision too: a stale owner CAS must not undo the reset.
			"$inc": bson.M{"session_version": 1, "revision": 1},
		})
	if err == nil && result.MatchedCount != 1 {
		return mongo.ErrNoDocuments
	}
	return err
}

func (s *Store) CreateWebSession(ctx context.Context, session auth.WebSession) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.database.Collection(WebSessionsCollection).InsertOne(ctx, session)
	return err
}

func (s *Store) RotateWebSession(ctx context.Context, oldTokenHash string, session auth.WebSession) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	result, err := s.database.Collection(WebSessionsCollection).ReplaceOne(ctx, bson.M{"_id": session.ID, "token_hash": oldTokenHash, "owner_id": session.OwnerID, "session_version": session.SessionVersion}, session)
	if err == nil && result.MatchedCount != 1 {
		return auth.ErrInvalidSession
	}
	return err
}

func (s *Store) WebSessionByTokenHash(ctx context.Context, tokenHash string, now time.Time) (auth.WebSession, error) {
	var session auth.WebSession
	err := s.database.Collection(WebSessionsCollection).FindOne(ctx, bson.M{"token_hash": tokenHash, "expires_at": bson.M{"$gt": now}}).Decode(&session)
	return session, err
}

func (s *Store) DeleteWebSession(ctx context.Context, tokenHash string) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.database.Collection(WebSessionsCollection).DeleteOne(ctx, bson.M{"token_hash": tokenHash})
	return err
}

func (s *Store) DeleteWebSessionsForOwner(ctx context.Context, ownerID string) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.database.Collection(WebSessionsCollection).DeleteMany(ctx, bson.M{"owner_id": ownerID})
	return err
}

func (s *Store) CreateServiceToken(ctx context.Context, token auth.ServiceToken) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	if _, err := s.database.Collection(ServiceTokensCollection).InsertOne(ctx, token); err != nil {
		return &writeoutcome.UnconfirmedError{Err: err}
	}
	return nil
}

func (s *Store) ServiceTokenByHash(ctx context.Context, tokenHash string) (auth.ServiceToken, error) {
	var token auth.ServiceToken
	err := s.database.Collection(ServiceTokensCollection).FindOne(ctx, bson.M{"token_hash": tokenHash}).Decode(&token)
	return token, err
}

func (s *Store) TouchServiceToken(ctx context.Context, id string, now time.Time) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.database.Collection(ServiceTokensCollection).UpdateOne(ctx, bson.M{"_id": id, "revoked_at": bson.M{"$exists": false}}, bson.M{"$set": bson.M{"last_used_at": now}})
	return err
}

func (s *Store) ListServiceTokens(ctx context.Context) ([]auth.ServiceToken, error) {
	cursor, err := s.database.Collection(ServiceTokensCollection).Find(ctx, bson.M{}, options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}}))
	if err != nil {
		return nil, err
	}
	var tokens []auth.ServiceToken
	err = cursor.All(ctx, &tokens)
	return tokens, err
}

func (s *Store) RevokeServiceToken(ctx context.Context, id string, now time.Time) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.database.Collection(ServiceTokensCollection).UpdateOne(ctx, bson.M{"_id": id, "revoked_at": bson.M{"$exists": false}}, bson.M{"$set": bson.M{"revoked_at": now}})
	if err != nil {
		return &writeoutcome.UnconfirmedError{Err: err}
	}
	return nil
}

func (s *Store) InsertResourceSample(ctx context.Context, snapshot appRuntime.ResourceSnapshot, expiresAt time.Time) error {
	document := struct {
		appRuntime.ResourceSnapshot `bson:",inline"`
		ExpiresAt                   time.Time `bson:"expires_at"`
	}{ResourceSnapshot: snapshot, ExpiresAt: expiresAt}
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.database.Collection(ResourceSamplesCollection).InsertOne(ctx, document)
	return err
}

func (s *Store) ListResourceSamples(ctx context.Context, since time.Time) ([]appRuntime.ResourceSnapshot, error) {
	cursor, err := s.database.Collection(ResourceSamplesCollection).Find(ctx, bson.M{"captured_at": bson.M{"$gte": since}}, options.Find().SetSort(bson.D{{Key: "captured_at", Value: 1}}))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	var samples []appRuntime.ResourceSnapshot
	if err := cursor.All(ctx, &samples); err != nil {
		return nil, err
	}
	return samples, nil
}

func (s *Store) UpsertSandboxPIDSample(ctx context.Context, sample observability.PIDSample) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	filter := bson.M{"sandbox_id": sample.SandboxID, "runtime_incarnation": sample.RuntimeIncarnation, "observed_bucket": sample.ObservedBucket}
	_, err := s.database.Collection(SandboxPIDSamplesCollection).UpdateOne(ctx, filter, bson.M{"$setOnInsert": sample}, options.UpdateOne().SetUpsert(true))
	return err
}

func (s *Store) ListSandboxPIDSamples(ctx context.Context, sandboxID string, since time.Time, limit int) ([]observability.PIDSample, error) {
	if limit <= 0 || limit > observability.PIDHistoryMaxItems {
		limit = observability.PIDHistoryMaxItems
	}
	cursor, err := s.database.Collection(SandboxPIDSamplesCollection).Find(ctx,
		bson.M{"sandbox_id": sandboxID, "observed_at": bson.M{"$gte": since}},
		options.Find().SetSort(bson.D{{Key: "observed_at", Value: -1}}).SetLimit(int64(limit)))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	var samples []observability.PIDSample
	if err := cursor.All(ctx, &samples); err != nil {
		return nil, err
	}
	for left, right := 0, len(samples)-1; left < right; left, right = left+1, right-1 {
		samples[left], samples[right] = samples[right], samples[left]
	}
	return samples, nil
}

func (s *Store) LatestSandboxPIDSample(ctx context.Context, sandboxID string) (observability.PIDSample, bool, error) {
	var sample observability.PIDSample
	err := s.database.Collection(SandboxPIDSamplesCollection).FindOne(ctx, bson.M{"sandbox_id": sandboxID}, options.FindOne().SetSort(bson.D{{Key: "observed_at", Value: -1}})).Decode(&sample)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return observability.PIDSample{}, false, nil
	}
	return sample, err == nil, err
}

func (s *Store) UpsertCredential(ctx context.Context, record credentials.Record) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.database.Collection(CredentialsCollection).UpdateOne(ctx, bson.M{"_id": record.ID, "owner_id": record.OwnerID}, bson.M{
		"$set":         bson.M{"kind": record.Kind, "name": record.Name, "ciphertext": record.Ciphertext, "updated_at": record.UpdatedAt},
		"$setOnInsert": bson.M{"owner_id": record.OwnerID, "created_at": record.CreatedAt},
	}, options.UpdateOne().SetUpsert(true))
	if err != nil {
		return &writeoutcome.UnconfirmedError{Err: err}
	}
	return nil
}

func (s *Store) InsertCredential(ctx context.Context, record credentials.Record) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	_, err := s.database.Collection(CredentialsCollection).InsertOne(ctx, record)
	if mongo.IsDuplicateKeyError(err) {
		return false, nil
	}
	if err != nil {
		return false, &writeoutcome.UnconfirmedError{Err: err}
	}
	return true, nil
}

func (s *Store) ReplaceCredentialVersion(ctx context.Context, record credentials.Record, previousCiphertext []byte) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	result, err := s.database.Collection(CredentialsCollection).UpdateOne(ctx,
		bson.M{"_id": record.ID, "owner_id": record.OwnerID, "ciphertext": previousCiphertext},
		credentialVersionUpdate(record),
	)
	if err != nil {
		return false, credentialVersionWriteError(err)
	}
	return result.ModifiedCount == 1, nil
}

// credentialVersionWriteError tells the one failure that proves the version
// unchanged from every other, whose result is unknown.
func credentialVersionWriteError(err error) error {
	var rejected mongo.WriteException
	// A single validation error on UpdateOne, without a write-concern
	// error, proves the server rejected the update.
	if errors.As(err, &rejected) && rejected.WriteConcernError == nil &&
		len(rejected.WriteErrors) == 1 && rejected.WriteErrors[0].Code == 121 {
		return fmt.Errorf("%w: %w", credentials.ErrWriteRejected, err)
	}
	return &writeoutcome.UnconfirmedError{Err: err}
}

// credentialVersionUpdate changes the ciphertext and its open image binding
// in one write, so the binding always describes the stored version.
func credentialVersionUpdate(record credentials.Record) bson.M {
	update := bson.M{"$set": bson.M{"ciphertext": record.Ciphertext, "updated_at": record.UpdatedAt}}
	if record.ImageBinding != nil {
		update["$set"].(bson.M)["image_binding"] = record.ImageBinding
	} else {
		update["$unset"] = bson.M{"image_binding": ""}
	}
	return update
}

func (s *Store) CredentialByID(ctx context.Context, id string) (credentials.Record, error) {
	var record credentials.Record
	err := s.database.Collection(CredentialsCollection).FindOne(ctx, bson.M{"_id": id}).Decode(&record)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return credentials.Record{}, credentials.ErrNotFound
	}
	return record, err
}

func (s *Store) ListCredentials(ctx context.Context, ownerID string) ([]credentials.Record, error) {
	cursor, err := s.database.Collection(CredentialsCollection).Find(ctx, bson.M{"owner_id": ownerID}, options.Find().SetSort(bson.D{{Key: "kind", Value: 1}, {Key: "name", Value: 1}}))
	if err != nil {
		return nil, err
	}
	var records []credentials.Record
	err = cursor.All(ctx, &records)
	return records, err
}

func (s *Store) DeleteCredential(ctx context.Context, ownerID, id string) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.database.Collection(CredentialsCollection).DeleteOne(ctx, bson.M{"_id": id, "owner_id": ownerID})
	if err != nil {
		return &writeoutcome.UnconfirmedError{Err: err}
	}
	return nil
}

func (s *Store) DeleteCredentialVersion(ctx context.Context, ownerID, id string, ciphertext []byte) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	result, err := s.database.Collection(CredentialsCollection).DeleteOne(ctx, bson.M{"_id": id, "owner_id": ownerID, "ciphertext": ciphertext})
	if err != nil {
		return false, &writeoutcome.UnconfirmedError{Err: err}
	}
	return result.DeletedCount == 1, nil
}

func (s *Store) SessionByID(ctx context.Context, id string) (session.Record, error) {
	var record session.Record
	err := s.database.Collection(SessionsCollection).FindOne(ctx, bson.M{"_id": id}).Decode(&record)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return session.Record{}, session.ErrNotFound
	}
	return record, err
}

func (s *Store) ListSessions(ctx context.Context, ownerID string) ([]session.Record, error) {
	cursor, err := s.database.Collection(SessionsCollection).Find(ctx, bson.M{"owner_id": ownerID, "status": bson.M{"$ne": session.StateDeleted}}, options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}}))
	if err != nil {
		return nil, err
	}
	var records []session.Record
	err = cursor.All(ctx, &records)
	return records, err
}

func (s *Store) SetActiveExecutionsProjection(ctx context.Context, id string, count int, now time.Time) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	result, err := s.database.Collection(SessionsCollection).UpdateOne(ctx, bson.M{"_id": id, "status": bson.M{"$ne": session.StateDeleted}}, activeExecutionUpdate(count, now))
	return err == nil && result.MatchedCount == 1, err
}

func (s *Store) SetRuntimeActiveExecutionsProjection(ctx context.Context, id string, expected appRuntime.Sandbox, count int, now time.Time) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	filter := bson.M{
		"_id":                 id,
		"status":              bson.M{"$ne": session.StateDeleted},
		"runtime_reachable":   true,
		"container_id":        expected.ContainerID,
		"runtime_incarnation": expected.RuntimeIncarnation,
	}
	result, err := s.database.Collection(SessionsCollection).UpdateOne(ctx, filter, activeExecutionUpdate(count, now))
	return err == nil && result.MatchedCount == 1, err
}

func (s *Store) ListRecoverableSessions(ctx context.Context) ([]session.Record, error) {
	cursor, err := s.database.Collection(SessionsCollection).Find(ctx, bson.M{"status": bson.M{"$ne": session.StateDeleted}})
	if err != nil {
		return nil, err
	}
	var records []session.Record
	err = cursor.All(ctx, &records)
	return records, err
}

func (s *Store) CatalogState(ctx context.Context, tool string, config tools.ServiceConfig) (tools.CatalogState, error) {
	c, err := s.ReadComponentCatalog(ctx, config.ComponentKey("tools", tool))
	if err != nil {
		return tools.CatalogState{}, err
	}
	state := tools.CatalogState{Tool: tool, Revision: c.Revision, Stable: []string{}}
	if c.Latest != nil {
		state.LatestVersion = c.Latest.Release.Version
		state.CheckedAt = c.Latest.ObservedAt
		state.ValidUntil = c.Latest.ValidUntil
	}
	for _, release := range c.Releases {
		if !strings.ContainsAny(release.Version, "-+") {
			state.Stable = append(state.Stable, release.Version)
		}
		if len(state.Stable) == 3 {
			break
		}
	}
	return state, nil
}

func (s *Store) MiseRegistry(ctx context.Context) (tools.MiseRegistryState, error) {
	var state tools.MiseRegistryState
	err := s.database.Collection(ToolCatalogsCollection).FindOne(ctx, bson.M{"_id": tools.MiseRegistryID}).Decode(&state)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return tools.MiseRegistryState{}, tools.ErrCatalogUnavailable
	}
	return state, err
}

func (s *Store) PublishMiseRegistry(ctx context.Context, entries []tools.MiseRegistryEntry, checkedAt time.Time) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.database.Collection(ToolCatalogsCollection).UpdateOne(ctx,
		bson.M{"_id": tools.MiseRegistryID, "$or": bson.A{bson.M{"checked_at": bson.M{"$lt": checkedAt}}, bson.M{"checked_at": bson.M{"$exists": false}}}},
		bson.M{"$set": bson.M{"entries": entries, "checked_at": checkedAt.UTC()}, "$inc": bson.M{"revision": 1}},
		options.UpdateOne().SetUpsert(true))
	if mongo.IsDuplicateKeyError(err) {
		return nil
	}
	return err
}

func (s *Store) Release(ctx context.Context, tool, version string) (tools.Release, error) {
	var release tools.Release
	err := s.database.Collection(ToolReleasesCollection).FindOne(ctx, bson.M{"tool": tool, "version": version}).Decode(&release)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return tools.Release{}, session.ErrToolUnavailable
	}
	return release, err
}

func (s *Store) SearchReleases(ctx context.Context, tool, query string, page, perPage int) ([]tools.Release, bool, error) {
	if page < 1 || perPage < 1 || perPage > 100 {
		return nil, false, session.ErrInvalidInput
	}
	filter := bson.M{"tool": tool}
	if query != "" {
		filter["version"] = bson.M{"$regex": "^" + regexp.QuoteMeta(query), "$options": "i"}
	}
	cursor, err := s.database.Collection(ToolReleasesCollection).Find(ctx, filter, options.Find().SetSort(bson.D{{Key: "published_at", Value: -1}, {Key: "version", Value: -1}}).SetSkip(int64((page-1)*perPage)).SetLimit(int64(perPage+1)))
	if err != nil {
		return nil, false, err
	}
	defer cursor.Close(ctx)
	var releases []tools.Release
	if err := cursor.All(ctx, &releases); err != nil {
		return nil, false, err
	}
	more := len(releases) > perPage
	if more {
		releases = releases[:perPage]
	}
	return releases, more, nil
}

func (s *Store) RecentToolVersions(ctx context.Context, ownerID, tool string, excluded []string, limit int) ([]string, error) {
	if limit <= 0 || limit > 20 {
		limit = 2
	}
	cursor, err := s.database.Collection(SessionsCollection).Find(ctx, bson.M{"owner_id": ownerID, "first_ready_at": bson.M{"$exists": true}, "tools": bson.M{"$elemMatch": bson.M{"name": tool}}}, options.Find().SetSort(bson.D{{Key: "first_ready_at", Value: -1}}).SetLimit(200).SetProjection(bson.M{"tools": 1}))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	exclude := map[string]bool{}
	for _, version := range excluded {
		exclude[version] = true
	}
	seen := map[string]bool{}
	result := make([]string, 0, limit)
	for cursor.Next(ctx) {
		var row struct {
			Tools []session.Tool `bson:"tools"`
		}
		if err := cursor.Decode(&row); err != nil {
			return nil, err
		}
		for _, item := range row.Tools {
			if item.Name == tool && !exclude[item.Version] && !seen[item.Version] {
				seen[item.Version] = true
				result = append(result, item.Version)
				if len(result) == limit {
					return result, nil
				}
			}
		}
	}
	return result, cursor.Err()
}

func (s *Store) EnsureArtifact(ctx context.Context, artifact tools.Artifact, maxQueued int) (tools.Artifact, bool, error) {
	var existing tools.Artifact
	err := s.database.Collection(ToolArtifactsCollection).FindOne(ctx, bson.M{"_id": artifact.BuildKey}).Decode(&existing)
	if err == nil {
		if existing.Evicted() {
			// The caller is a root asking for a released artifact: prepare it
			// again now instead of reporting an ordinary failure.
			requeued, requeueErr := s.RequeueEvictedArtifact(ctx, existing.BuildKey, existing.Generation, maxQueued)
			if requeueErr == nil {
				return requeued, true, nil
			}
			if !errors.Is(requeueErr, tools.ErrRetryConflict) {
				return tools.Artifact{}, false, requeueErr
			}
			if lookupErr := s.database.Collection(ToolArtifactsCollection).FindOne(ctx, bson.M{"_id": artifact.BuildKey}).Decode(&existing); lookupErr != nil {
				return tools.Artifact{}, false, lookupErr
			}
		}
		return existing, false, nil
	}
	if !errors.Is(err, mongo.ErrNoDocuments) {
		return tools.Artifact{}, false, err
	}
	if err := s.checkMutation(); err != nil {
		return tools.Artifact{}, false, err
	}
	now := time.Now().UTC()
	artifact.CreatedAt, artifact.UpdatedAt, artifact.Generation = now, now, 0
	// Provisional dates keep untouched rows readable by the previous worker.
	// The predecessor may use them when it claims the row.
	artifact.CycleStartedAt, artifact.CycleDeadline = now, now.Add(tools.ArtifactCycleBudget)
	artifact.ExecutionAttempts, artifact.DependencyChecks = 0, 0
	artifact.Progress = &tools.ArtifactProgress{Stage: "queued", StageStartedAt: now, LastProgressAt: now, Revision: 0}
	for slot := 0; slot < maxQueued; slot++ {
		artifact.AdmissionSlot = &slot
		_, err = s.database.Collection(ToolArtifactsCollection).InsertOne(ctx, artifact)
		if err == nil {
			slog.Info("Preparation queued", "event", "preparation_enqueue", "artifact_key", artifact.BuildKey, "artifact_generation", artifact.Generation, "priority", artifact.Priority, "enqueued_at", artifact.CreatedAt)
			return artifact, true, nil
		}
		if !mongo.IsDuplicateKeyError(err) {
			return tools.Artifact{}, false, err
		}
		lookupErr := s.database.Collection(ToolArtifactsCollection).FindOne(ctx, bson.M{"_id": artifact.BuildKey}).Decode(&existing)
		if lookupErr == nil {
			return existing, false, nil
		}
		if !errors.Is(lookupErr, mongo.ErrNoDocuments) {
			return tools.Artifact{}, false, lookupErr
		}
	}
	return tools.Artifact{}, false, tools.ErrPreparationCapacity
}

func (s *Store) Artifact(ctx context.Context, key string) (tools.Artifact, error) {
	var artifact tools.Artifact
	err := s.database.Collection(ToolArtifactsCollection).FindOne(ctx, bson.M{"_id": key}).Decode(&artifact)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return tools.Artifact{}, session.ErrToolUnavailable
	}
	return artifact, err
}

func (s *Store) PublishCoreMetadata(ctx context.Context, tool string, releases []tools.Release) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	collection := s.database.Collection(ToolReleasesCollection)
	for _, release := range releases {
		var existing tools.Release
		lookupErr := collection.FindOne(ctx, bson.M{"tool": tool, "version": release.Version}).Decode(&existing)
		if lookupErr == nil && (existing.SourceIdentity != release.SourceIdentity || existing.Integrity != release.Integrity || existing.SourceURL != release.SourceURL) {
			return fmt.Errorf("tool release %s %s changed immutable source identity", tool, release.Version)
		}
		if lookupErr != nil && !errors.Is(lookupErr, mongo.ErrNoDocuments) {
			return lookupErr
		}
		filter := bson.M{"tool": tool, "version": release.Version, "source_identity": release.SourceIdentity, "source_url": release.SourceURL, "integrity": release.Integrity}
		update := bson.M{"$setOnInsert": release}
		if _, err := collection.UpdateOne(ctx, filter, update, options.UpdateOne().SetUpsert(true)); mongo.IsDuplicateKeyError(err) {
			return fmt.Errorf("tool release %s %s changed immutable source identity", tool, release.Version)
		} else if err != nil {
			return err
		}
	}
	return nil
}

func artifactClaimCandidates(now time.Time) bson.M {
	return bson.M{"$or": bson.A{
		bson.M{"status": tools.ArtifactQueued, "$or": bson.A{bson.M{"next_attempt_at": bson.M{"$exists": false}}, bson.M{"next_attempt_at": bson.M{"$lte": now}}}},
		bson.M{"status": tools.ArtifactBuilding, "lease_expires_at": bson.M{"$lte": now}},
	}}
}

// ClaimArtifact takes over only the legacy operation selected by the reservation
// planner. The new Worker never claims fresh image preparation.
func (s *Store) ClaimArtifact(ctx context.Context, claimant string, lease time.Duration) (tools.Artifact, bool, error) {
	if err := s.checkMutation(); err != nil {
		return tools.Artifact{}, false, err
	}
	slot := tools.PreparationRecoveryTarget(ctx)
	if !slot.Recovery || slot.BuildKey == "" || slot.WorkerID != claimant {
		return tools.Artifact{}, false, nil
	}
	now := time.Now().UTC()
	filter := bson.M{"_id": slot.BuildKey, "status": tools.ArtifactBuilding, "lease_expires_at": bson.M{"$lte": now}}
	if slot.RecoveryClaimant != "" {
		if slot.RecoveryAttempt == nil {
			return tools.Artifact{}, false, nil
		}
		if err := s.confirmPreparationRecoverySlot(ctx, slot); err != nil {
			if errors.Is(err, tools.ErrWorkerOwnership) {
				return tools.Artifact{}, false, nil
			}
			return tools.Artifact{}, false, err
		}
		filter = bson.M{"_id": slot.BuildKey, "status": tools.ArtifactBuilding, "claimant": slot.RecoveryClaimant,
			"generation": slot.Generation, "lease_expires_at": slot.RecoveryLease, "attempt.id": slot.RecoveryAttempt.ID,
			"attempt.builder_container_id": slot.RecoveryAttempt.BuilderContainerID, "attempt.engine_id": slot.RecoveryAttempt.EngineID,
			"attempt.dispatched": true, "attempt.finished": bson.M{"$ne": true},
			"attempt.candidate": bson.M{"$exists": false}, "attempt.output": bson.M{"$exists": false}}
	} else if slot.RecoveryAttempt != nil {
		// Retry or a completed failure can invalidate a resumable attempt.
		filter = artifactClaimCandidates(now)
		filter["_id"] = slot.BuildKey
		filter["attempt.id"] = slot.RecoveryAttempt.ID
		filter["attempt.dispatched"] = true
		filter["$and"] = bson.A{bson.M{"$or": bson.A{
			bson.M{"attempt.finished": bson.M{"$ne": true}},
			bson.M{"attempt.candidate": bson.M{"$type": "object"}},
			bson.M{"attempt.output": bson.M{"$type": "object"}},
		}}}
	}
	var artifact tools.Artifact
	err := s.database.Collection(ToolArtifactsCollection).FindOneAndUpdate(ctx, filter, bson.M{
		"$set": bson.M{"status": tools.ArtifactBuilding, "stage": "claimed", "claimant": claimant,
			"lease_expires_at": now.Add(lease), "updated_at": now},
		"$inc": bson.M{"generation": 1}, "$unset": bson.M{"next_attempt_at": ""},
	}, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&artifact)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return tools.Artifact{}, false, nil
	}
	return artifact, err == nil, err
}

func (s *Store) ArtifactCleanupCandidate(ctx context.Context) (tools.Artifact, bool, error) {
	if err := s.checkMutation(); err != nil {
		return tools.Artifact{}, false, err
	}
	// A pre-upgrade worker parked unresolved work until the quiet period.
	// Discover an exact-drain candidate once, even if the slot was lost.
	legacyQuiet := bson.M{
		"attempt.builder_container_id": bson.M{"$regex": "^[0-9a-f]{64}$"},
		"attempt.dispatched":           true, "attempt.finished": bson.M{"$ne": true},
		"attempt.candidate": bson.M{"$exists": false}, "attempt.output": bson.M{"$exists": false},
		"cleanup_failure": bson.M{"$ne": tools.ManagedCleanupDrainUnconfirmed},
		"$expr": bson.M{"$gt": bson.A{"$cleanup_next_attempt_at",
			bson.M{"$dateAdd": bson.M{"startDate": "$$NOW", "unit": "millisecond", "amount": tools.ArtifactCleanupMaxBackoff.Milliseconds()}}}},
	}
	var artifact tools.Artifact
	err := s.database.Collection(ToolArtifactsCollection).FindOne(ctx,
		bson.M{"status": tools.ArtifactFailed, "cleanup_pending": true, "$or": bson.A{
			bson.M{"cleanup_next_attempt_at": bson.M{"$exists": false}},
			bson.M{"$expr": bson.M{"$lte": bson.A{"$cleanup_next_attempt_at", "$$NOW"}}},
			legacyQuiet,
		}},
		options.FindOne().SetSort(bson.D{{Key: "cleanup_next_attempt_at", Value: 1}, {Key: "created_at", Value: 1}, {Key: "_id", Value: 1}}),
	).Decode(&artifact)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return tools.Artifact{}, false, nil
	}
	return artifact, err == nil, err
}

func (s *Store) DeferArtifactCleanup(ctx context.Context, key string, generation, expectedAttempts int64, delay time.Duration, failure string) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	if delay < 0 {
		return false, errors.New("artifact cleanup retry delay must not be negative")
	}
	filter := cleanupAttemptFilter(key, generation, expectedAttempts)
	update := mongo.Pipeline{bson.D{{Key: "$set", Value: bson.M{
		"cleanup_attempts":        bson.M{"$add": bson.A{bson.M{"$ifNull": bson.A{"$cleanup_attempts", int64(0)}}, int64(1)}},
		"cleanup_next_attempt_at": bson.M{"$dateAdd": bson.M{"startDate": "$$NOW", "unit": "millisecond", "amount": delay.Milliseconds()}},
		"cleanup_failure":         failure,
	}}}}
	result, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, filter, update)
	return err == nil && result.MatchedCount == 1, err
}

func (s *Store) CompleteArtifactCleanup(ctx context.Context, key string, generation int64) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	// Completion also closes the attempt: a resolved interrupted attempt must
	// never authorize a later import or cleanup of the same outcome. Cleanup of
	// an eviction of this generation also records the release: Mongo no longer
	// names an image V1 has removed.
	evicting := bson.M{"$and": bson.A{bson.M{"$eq": bson.A{"$eviction.phase", tools.EvictionRemoving}}, bson.M{"$eq": bson.A{"$eviction.generation", "$generation"}}, bson.M{"$eq": bson.A{"$eviction.attempt_id", "$attempt.id"}}}}
	keep := func(field string) bson.M { return bson.M{"$cond": bson.A{evicting, "$$REMOVE", "$" + field}} }
	update := mongo.Pipeline{
		bson.D{{Key: "$set", Value: bson.M{
			"attempt": bson.M{"$cond": bson.A{
				bson.M{"$eq": bson.A{bson.M{"$type": "$attempt"}, "object"}},
				bson.M{"$mergeObjects": bson.A{"$attempt", bson.M{"finished": true}}},
				"$$REMOVE",
			}},
			"eviction":    bson.M{"$cond": bson.A{evicting, bson.M{"$mergeObjects": bson.A{"$eviction", bson.M{"phase": tools.EvictionEvicted, "evicted_at": "$$NOW"}}}, "$eviction"}},
			"stage":       bson.M{"$cond": bson.A{evicting, "evicted", "$stage"}},
			"local_image": keep("local_image"), "image": keep("image"), "evidence": keep("evidence"),
		}}},
		bson.D{{Key: "$unset", Value: bson.A{"cleanup_pending", "cleanup_attempts", "cleanup_next_attempt_at", "cleanup_failure", "cleanup_blocked", "cleanup_blocked_at"}}},
	}
	result, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx,
		bson.M{"_id": key, "status": tools.ArtifactFailed, "generation": generation, "cleanup_pending": true},
		update,
	)
	return err == nil && result.MatchedCount == 1, err
}

// BlockArtifactCleanup makes cleanup terminal after its retry limit. Unsetting
// cleanup_pending removes the artifact from ArtifactCleanupCandidate and lets an
// explicit or scheduled Retry requeue it. The observed artifact supplies the
// key, generation and attempt count that fence the transition.
func (s *Store) BlockArtifactCleanup(ctx context.Context, artifact tools.Artifact, failure string) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	update := mongo.Pipeline{
		bson.D{{Key: "$set", Value: bson.M{
			"cleanup_attempts":   bson.M{"$add": bson.A{bson.M{"$ifNull": bson.A{"$cleanup_attempts", int64(0)}}, int64(1)}},
			"cleanup_blocked":    true,
			"cleanup_blocked_at": "$$NOW",
			"cleanup_failure":    failure,
		}}},
		bson.D{{Key: "$unset", Value: bson.A{"cleanup_pending", "cleanup_next_attempt_at"}}},
	}
	result, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, cleanupAttemptFilter(artifact.BuildKey, artifact.Generation, artifact.CleanupAttempts), update)
	return err == nil && result.MatchedCount == 1, err
}

func cleanupAttemptFilter(key string, generation, expectedAttempts int64) bson.M {
	attemptFilter := bson.A{bson.M{"cleanup_attempts": expectedAttempts}}
	if expectedAttempts == 0 {
		attemptFilter = append(attemptFilter, bson.M{"cleanup_attempts": bson.M{"$exists": false}})
	}
	return bson.M{"_id": key, "status": tools.ArtifactFailed, "generation": generation, "cleanup_pending": true, "$or": attemptFilter}
}

func (s *Store) CompleteArtifact(ctx context.Context, key, claimant string, generation int64, image, evidence string) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	now := time.Now().UTC()
	set := bson.M{"progress.stage": "ready", "progress.stage_started_at": now, "progress.last_progress_at": now, "status": tools.ArtifactReady, "stage": "verified", "image": image, "local_image": proofLocal(evidence), "evidence": evidence, "updated_at": now}
	unset := bson.M{"claimant": "", "lease_expires_at": "", "next_attempt_at": "", "failure": "", "last_failure": "", "capability_retry_claimant": "", "capability_retry_lease_expires_at": "", "capability_retry_failure": "", "capability_retry_attempts": ""}
	filter := bson.M{"_id": key, "claimant": claimant, "generation": generation, "status": tools.ArtifactBuilding, "lease_expires_at": bson.M{"$gt": now}, "cycle_deadline": bson.M{"$gt": now}}
	proof, parseErr := tools.ParseArtifactEvidence(evidence)
	filter["$and"] = bson.A{bson.M{"$or": bson.A{bson.M{"attempt": bson.M{"$exists": false}}, bson.M{"attempt.engine_id": proof.LocalImage.EngineID, "attempt.candidate": proof.LocalImage}}}}
	if parseErr != nil || proof.SchemaVersion != tools.CapabilityEvidenceVersion {
		return false, errors.New("artifact capability evidence is invalid")
	}
	{
		if proof.BuildKey != key || proof.Image != image || proof.LocalImage.Validate() != nil || proof.LocalImage.ImageID != image || proof.LocalImage.Platform != proof.Platform {
			return false, errors.New("artifact capability evidence does not match publication")
		}
		if proof.Kind == tools.ArtifactWorkspaceEnvironment {
			filter["kind"] = tools.ArtifactWorkspaceEnvironment
			filter["platform"] = proof.Platform
			filter["base_image"] = proof.BaseImage
			filter["environment.build_contract"] = proof.BuildContract
			filter["environment.environment_fingerprint"] = proof.EnvironmentFingerprint
			filter["build_input_digest"] = proof.BuildInputDigest
			if proof.Codex != nil {
				set["probe_profile"] = proof.ProbeProfile
				set["codex_capabilities"] = proof.Codex
				if tools.CapabilityReportNeedsRetry(proof.Codex) {
					set["capability_retry_pending"] = true
					set["capability_retry_next_attempt_at"] = now.Add(time.Second)
				}
			}
			result, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, filter, bson.M{"$set": set, "$unset": unset, "$inc": bson.M{"progress.revision": 1}})
			return s.confirmArtifactCompletion(ctx, key, generation, image, evidence, result, err)
		}
		// Bind typed evidence to the frozen build identity in the same CAS that
		// publishes it. A stale worker cannot attach valid evidence from another
		// platform, recipe, source, or immutable build input.
		filter["tool"] = proof.Tool
		filter["version"] = proof.Version
		filter["platform"] = proof.Platform
		filter["base_image"] = proof.BaseImage
		filter["recipe_revision"] = proof.RecipeRevision
		filter["source_identity"] = proof.SourceIdentity
		filter["integrity"] = proof.SourceIntegrity
		if proof.BuildInputDigest != "" {
			filter["build_input_digest"] = proof.BuildInputDigest
		} else {
			filter["$or"] = bson.A{bson.M{"build_input_digest": bson.M{"$exists": false}}, bson.M{"build_input_digest": ""}}
		}
		// Non-Codex artifacts use the same typed identity envelope but do not
		// have a Codex probe profile. Omitting the optional field keeps the
		// document valid instead of publishing an empty value that violates the
		// collection's minLength contract.
		if proof.ProbeProfile != "" {
			set["probe_profile"] = proof.ProbeProfile
		}
		if proof.Codex != nil {
			set["codex_capabilities"] = proof.Codex
			if tools.CapabilityReportNeedsRetry(proof.Codex) {
				set["capability_retry_pending"] = true
				set["capability_retry_next_attempt_at"] = now.Add(time.Second)
			} else {
				unset["capability_retry_pending"] = ""
				unset["capability_retry_next_attempt_at"] = ""
			}
		}
	}
	result, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, filter, bson.M{"$set": set, "$unset": unset, "$inc": bson.M{"progress.revision": 1}})
	if err == nil && result.MatchedCount == 1 {
		_, _ = s.database.Collection(ToolWorkerStateCollection).UpdateOne(ctx, bson.M{"_id": tools.WorkerStateID}, bson.M{"$set": bson.M{"last_successful_build": now, "updated_at": now}})
	}
	return s.confirmArtifactCompletion(ctx, key, generation, image, evidence, result, err)
}

// A lost acknowledgement is resolved from the same immutable outcome. It
// cannot authorize a second execution or a different generation's result.
func (s *Store) confirmArtifactCompletion(ctx context.Context, key string, generation int64, image, evidence string, result *mongo.UpdateResult, err error) (bool, error) {
	if err == nil && result.MatchedCount == 1 {
		return true, nil
	}
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	stored, readErr := s.Artifact(readCtx, key)
	if readErr == nil && stored.Status == tools.ArtifactReady && stored.Generation == generation && stored.Image == image && stored.Evidence == evidence {
		return true, nil
	}
	return false, err
}

func (s *Store) FailArtifact(ctx context.Context, key, claimant string, generation int64, failure string) (bool, error) {
	return s.RecordArtifactFailure(ctx, key, claimant, generation, tools.Failure{Class: tools.FailureBuild, Code: "build_failed", Stage: "build", Message: failure})
}

func (s *Store) RecordArtifactFailure(ctx context.Context, key, claimant string, generation int64, failure tools.Failure) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	var artifact tools.Artifact
	if err := s.database.Collection(ToolArtifactsCollection).FindOne(ctx, bson.M{"_id": key, "claimant": claimant, "generation": generation, "status": tools.ArtifactBuilding, "lease_expires_at": bson.M{"$gt": time.Now().UTC()}}).Decode(&artifact); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return false, nil
		}
		return false, err
	}
	now := time.Now().UTC()
	failure.OccurredAt = now
	if len(failure.Details) > 4096 {
		failure.Details = failure.Details[:4096]
	}
	history := append(append([]tools.Failure(nil), artifact.FailureHistory...), failure)
	if len(history) > 5 {
		history = history[len(history)-5:]
	}
	set := bson.M{"last_failure": failure, "failure_history": history, "failure": failure.Message, "updated_at": now}
	unset := bson.M{"claimant": "", "lease_expires_at": ""}
	filter := artifactClaimFilter(artifact, now)
	update := bson.M{"$set": set, "$unset": unset, "$inc": bson.M{"progress.revision": 1}}
	if artifact.CleanupBlocked {
		// A new failed cycle owns a fresh cleanup budget.
		unset["cleanup_blocked"], unset["cleanup_blocked_at"] = "", ""
	}
	if !now.Before(artifact.CycleDeadline) || artifact.ExecutionAttempts >= tools.ArtifactMaxAttempts || failure.Class == tools.FailureInfrastructure && artifact.InfrastructureRetries >= tools.ArtifactMaxAttempts-1 {
		set["status"], set["stage"], set["cleanup_pending"], set["cleanup_attempts"] = tools.ArtifactFailed, "failed", true, int64(0)
		if failure.Class == tools.FailureInfrastructure {
			set["infrastructure_retries"] = artifact.InfrastructureRetries + 1
		}
		unset["next_attempt_at"] = ""
	} else {
		switch failure.Class {
		case tools.FailureInfrastructure:
			retries := artifact.InfrastructureRetries + 1
			delay := time.Second * time.Duration(1<<minInt64(retries-1, 5))
			if delay > 30*time.Second {
				delay = 30 * time.Second
			}
			set["status"], set["stage"], set["infrastructure_retries"], set["next_attempt_at"] = tools.ArtifactQueued, "retry_wait", retries, now.Add(delay)
		case tools.FailureIntegrity, tools.FailureConfiguration, tools.FailureCompatibility:
			set["status"], set["stage"], set["cleanup_pending"], set["cleanup_attempts"] = tools.ArtifactFailed, "failed", true, int64(0)
			unset["next_attempt_at"] = ""
		default:
			failures := artifact.BuildFailureCount + 1
			set["build_failure_count"] = failures
			if failures >= 3 {
				set["status"], set["stage"], set["cleanup_pending"], set["cleanup_attempts"] = tools.ArtifactFailed, "failed", true, int64(0)
				unset["next_attempt_at"] = ""
			} else {
				set["status"], set["stage"], set["next_attempt_at"] = tools.ArtifactQueued, "retry_wait", now.Add(time.Second*time.Duration(1<<(failures-1)))
			}
		}
	}
	set["progress.stage"], set["progress.stage_started_at"], set["progress.last_progress_at"] = set["stage"], now, now
	result, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, filter, update)
	return err == nil && result.MatchedCount == 1, err
}

func (s *Store) WorkerState(ctx context.Context) (tools.WorkerState, error) {
	var state tools.WorkerState
	err := s.database.Collection(ToolWorkerStateCollection).FindOne(ctx, bson.M{"_id": tools.WorkerStateID}).Decode(&state)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return tools.WorkerState{ID: tools.WorkerStateID, Status: "blocked"}, nil
	}
	if err != nil {
		return state, err
	}
	if time.Since(state.HeartbeatAt) > workerHeartbeatLease {
		state.Status = "unavailable"
	}
	state.QueuedCount, err = s.database.Collection(ToolArtifactsCollection).CountDocuments(ctx, bson.M{"status": bson.M{"$in": bson.A{tools.ArtifactReserved, tools.ArtifactQueued, tools.ArtifactBuilding}}})
	if err != nil {
		return state, err
	}
	// A released artifact waits for demand; it is not a failure.
	state.FailedCount, err = s.database.Collection(ToolArtifactsCollection).CountDocuments(ctx, bson.M{"status": tools.ArtifactFailed, "$nor": bson.A{bson.M{"eviction.phase": tools.EvictionEvicted, "$expr": bson.M{"$eq": bson.A{"$eviction.generation", "$generation"}}}}})
	if err != nil {
		return state, err
	}
	state.Metadata = state.Metadata.PublicAt(time.Now())
	state.Builder = state.Builder.PublicAt(time.Now())
	state.Materializer = state.Materializer.PublicAt(time.Now())
	if state.RequestedRevision > state.CompletedRevision {
		// The profile is the authority for unit targets. The worker document's
		// legacy image keys keep their two-entry limit for the rollback Worker.
		var profile environment.Profile
		err := s.profileCollection().FindOne(ctx, bson.M{"_id": environment.DefaultProfileID, "active": true}).Decode(&profile)
		if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
			return state, err
		}
		if target := profile.DesiredComposition(); target != nil && (!profile.TargetDefinition().HasLatest() ||
			time.Now().Before(target.ValidUntil) || tools.ShippedDefaultTarget(profile, target, tools.ServiceConfig{DefaultPins: s.defaultPins})) {
			units, err := s.ListToolUnits(ctx, target.Composition.Keys)
			if err != nil {
				return state, err
			}
			for _, key := range target.Composition.Keys {
				if unit, exists := units[key]; exists {
					state.Targets = append(state.Targets, tools.Artifact{BuildKey: key, Generation: unit.Generation, Tool: unit.Input.Tool,
						Version: unit.Input.Version, Status: unit.Status, Stage: unit.Stage, LastFailure: unit.LastFailure, NextAttemptAt: unit.NextAttempt})
				}
			}
		}
	}
	return state, nil
}

func (s *Store) RecordWorkerState(ctx context.Context, state tools.WorkerState) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	now := time.Now().UTC()
	_, err := s.database.Collection(ToolWorkerStateCollection).UpdateOne(ctx, bson.M{"_id": tools.WorkerStateID}, bson.M{"$setOnInsert": bson.M{"instance_id": "pending", "configuration_fingerprint": strings.Repeat("0", 64), "status": "blocked", "heartbeat_at": time.Unix(0, 0), "requested_revision": int64(0), "completed_revision": int64(0), "target_build_keys": bson.A{}, "updated_at": now}}, options.UpdateOne().SetUpsert(true))
	if err != nil {
		return err
	}
	set := bson.M{"instance_id": state.InstanceID, "configuration_fingerprint": state.ConfigurationFingerprint, "status": state.Status, "heartbeat_at": now, "updated_at": now}
	if state.LastFailure != nil {
		set["last_failure"] = state.LastFailure
	}
	update := bson.M{"$set": set}
	if state.Metadata != nil {
		set["metadata"] = state.Metadata
	}
	if state.Builder != nil {
		set["builder"] = state.Builder
	}
	if state.Materializer != nil {
		set["materializer"] = state.Materializer
	}
	result, err := s.database.Collection(ToolWorkerStateCollection).UpdateOne(ctx, bson.M{"_id": tools.WorkerStateID, "$or": bson.A{
		bson.M{"instance_id": state.InstanceID}, bson.M{"instance_id": "pending"}, bson.M{"$expr": bson.M{"$lte": bson.A{"$heartbeat_at", bson.M{"$dateSubtract": bson.M{"startDate": "$$NOW", "unit": "second", "amount": workerHeartbeatSeconds}}}}},
	}}, update)
	if err == nil && result.MatchedCount == 0 {
		return tools.ErrWorkerOwnership
	}
	return err
}

// RecordServiceImageReport stores the Worker's display-only service image
// observation. Only the live Worker instance can replace it.
func (s *Store) RecordServiceImageReport(ctx context.Context, report tools.ServiceImageReport) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	result, err := s.database.Collection(ToolWorkerStateCollection).UpdateOne(ctx,
		bson.M{"_id": tools.WorkerStateID, "instance_id": report.InstanceID}, bson.M{"$set": bson.M{"service_images": report}})
	if err == nil && result.MatchedCount == 0 {
		return tools.ErrWorkerOwnership
	}
	return err
}

// readWorkerObservation reads the Worker state and its optional service image
// report in one read. The predecessor decodes the same document as WorkerState.
func (s *Store) readWorkerObservation(ctx context.Context) (tools.WorkerState, *tools.ServiceImageReport, error) {
	var state tools.WorkerState
	var extra struct {
		ServiceImages *tools.ServiceImageReport `bson:"service_images"`
	}
	raw, err := s.database.Collection(ToolWorkerStateCollection).FindOne(ctx, bson.M{"_id": tools.WorkerStateID}).Raw()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return state, nil, nil
	}
	if err != nil {
		return state, nil, err
	}
	if err := bson.Unmarshal(raw, &state); err != nil {
		return state, nil, err
	}
	// A malformed display field must not hide the Worker state.
	if bson.Unmarshal(raw, &extra) != nil {
		extra.ServiceImages = nil
	}
	return state, extra.ServiceImages, nil
}

func (s *Store) TouchWorkerHeartbeat(ctx context.Context, instanceID, fingerprint string, heartbeat time.Time) error {
	if err := s.ensurePreparationPool(ctx); err != nil {
		return err
	}
	if err := s.checkMutation(); err != nil {
		return err
	}
	result, err := s.database.Collection(ToolWorkerStateCollection).UpdateOne(ctx, bson.M{"_id": tools.WorkerStateID, "$or": bson.A{
		bson.M{"instance_id": instanceID}, bson.M{"instance_id": "pending"}, bson.M{"$expr": bson.M{"$lte": bson.A{"$heartbeat_at", bson.M{"$dateSubtract": bson.M{"startDate": "$$NOW", "unit": "second", "amount": workerHeartbeatSeconds}}}}},
	}}, bson.M{"$set": bson.M{"instance_id": instanceID, "configuration_fingerprint": fingerprint, "heartbeat_at": heartbeat, "updated_at": heartbeat}})
	if err == nil && result.MatchedCount == 0 {
		return tools.ErrWorkerOwnership
	}
	return err
}

func (s *Store) RequestToolsReconcile(ctx context.Context) (int64, error) {
	if err := s.checkMutation(); err != nil {
		return 0, err
	}
	var state tools.WorkerState
	err := s.database.Collection(ToolWorkerStateCollection).FindOneAndUpdate(ctx, bson.M{"_id": tools.WorkerStateID}, bson.M{
		"$inc": bson.M{"requested_revision": 1}, "$set": bson.M{"updated_at": time.Now().UTC(), "target_build_keys": bson.A{}}, "$setOnInsert": bson.M{"instance_id": "pending", "configuration_fingerprint": strings.Repeat("0", 64), "status": "blocked", "heartbeat_at": time.Unix(0, 0), "completed_revision": int64(0)},
	}, options.FindOneAndUpdate().SetUpsert(true).SetReturnDocument(options.After)).Decode(&state)
	return state.RequestedRevision, err
}

func (s *Store) CompleteReconcile(ctx context.Context, instanceID string, revision int64, completed time.Time) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	result, err := s.database.Collection(ToolWorkerStateCollection).UpdateOne(ctx, bson.M{"_id": tools.WorkerStateID, "instance_id": instanceID, "requested_revision": revision}, bson.M{"$max": bson.M{"completed_revision": revision}, "$set": bson.M{"last_successful_refresh": completed, "updated_at": completed}})
	if err == nil && result.MatchedCount == 0 {
		return tools.ErrWorkerOwnership
	}
	return err
}

func (s *Store) RetryArtifact(ctx context.Context, key string, expectedGeneration int64, operationID string, _ int) (tools.Artifact, error) {
	if err := s.checkMutation(); err != nil {
		return tools.Artifact{}, err
	}
	var artifact tools.Artifact
	if err := s.database.Collection(ToolArtifactsCollection).FindOne(ctx, bson.M{"_id": key}).Decode(&artifact); err != nil {
		return tools.Artifact{}, err
	}
	if receipt := artifact.RetryReceipt; receipt != nil && receipt.OperationID == operationID {
		if receipt.ExpectedGeneration != expectedGeneration {
			return tools.Artifact{}, tools.ErrRetryConflict
		}
		return artifact, nil
	}
	if artifact.Status != tools.ArtifactFailed || artifact.Generation != expectedGeneration {
		return tools.Artifact{}, tools.ErrRetryConflict
	}
	if !artifact.EvictionRemoving() {
		return tools.Artifact{}, tools.ErrLegacyImageRetry
	}
	if artifact.CleanupPending || time.Since(artifact.UpdatedAt) < tools.ArtifactRetryCooldown {
		return tools.Artifact{}, tools.ErrRetryConflict
	}
	return s.reopenEvictionCleanup(ctx, artifact, operationID)
}

// reopenEvictionCleanup answers a Retry of a release whose cleanup is blocked
// or was interrupted. It reopens cleanup of the same attempt with a fresh
// bounded budget and keeps the generation, attempt and locator; the artifact
// is prepared again only after the removal is confirmed and a root asks for
// it. The receipt makes a repeated request a no-op.
func (s *Store) reopenEvictionCleanup(ctx context.Context, a tools.Artifact, operationID string) (tools.Artifact, error) {
	if a.Attempt == nil || a.Attempt.ID == "" {
		return tools.Artifact{}, tools.ErrRetryConflict
	}
	now := time.Now().UTC()
	receipt := tools.RetryReceipt{OperationID: operationID, ExpectedGeneration: a.Generation, AppliedGeneration: a.Generation, CreatedAt: now}
	filter := bson.M{
		"_id": a.BuildKey, "status": tools.ArtifactFailed, "generation": a.Generation, "attempt.id": a.Attempt.ID,
		"eviction.phase": tools.EvictionRemoving, "eviction.generation": a.Generation, "eviction.attempt_id": a.Attempt.ID,
		"cleanup_pending": bson.M{"$ne": true}, "updated_at": bson.M{"$lte": now.Add(-tools.ArtifactRetryCooldown)},
	}
	update := bson.M{
		"$set":   bson.M{"cleanup_pending": true, "retry_receipt": receipt, "updated_at": now},
		"$unset": bson.M{"cleanup_attempts": "", "cleanup_next_attempt_at": "", "cleanup_failure": "", "cleanup_blocked": "", "cleanup_blocked_at": ""},
	}
	var updated tools.Artifact
	err := s.database.Collection(ToolArtifactsCollection).FindOneAndUpdate(ctx, filter, update, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&updated)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return tools.Artifact{}, tools.ErrRetryConflict
	}
	return updated, err
}

func minInt64(left, right int64) int64 {
	if left < right {
		return left
	}
	return right
}

func (s *Store) InsertTerminal(ctx context.Context, record terminal.Record) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	_, err := s.database.Collection(TerminalsCollection).InsertOne(ctx, record)
	if mongo.IsDuplicateKeyError(err) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) TerminalByID(ctx context.Context, id string) (terminal.Record, error) {
	var record terminal.Record
	err := s.database.Collection(TerminalsCollection).FindOne(ctx, bson.M{"_id": id}).Decode(&record)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return terminal.Record{}, terminal.ErrNotFound
	}
	return record, err
}

func (s *Store) TerminalByOperation(ctx context.Context, sessionID, operationID string) (terminal.Record, error) {
	var record terminal.Record
	err := s.database.Collection(TerminalsCollection).FindOne(ctx, bson.M{"session_id": sessionID, "operation_id": operationID}).Decode(&record)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return terminal.Record{}, terminal.ErrNotFound
	}
	return record, err
}

func (s *Store) ListTerminals(ctx context.Context, sessionID string) ([]terminal.Record, error) {
	cursor, err := s.database.Collection(TerminalsCollection).Find(ctx, bson.M{"session_id": sessionID, "open_outcome": bson.M{"$ne": terminal.OpenOutcomeRejectedBeforeAcceptance}}, options.Find().SetSort(bson.D{{Key: "created_at", Value: 1}, {Key: "_id", Value: 1}}))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	var records []terminal.Record
	if err := cursor.All(ctx, &records); err != nil {
		return nil, err
	}
	return records, nil
}

func (s *Store) ListTerminalsPage(ctx context.Context, ownerID, sessionID, after string, limit int, includeClosed bool) ([]terminal.Record, string, error) {
	base := bson.M{"owner_id": ownerID, "session_id": sessionID, "open_outcome": bson.M{"$ne": terminal.OpenOutcomeRejectedBeforeAcceptance}}
	if !includeClosed {
		base["closed_at"] = bson.M{"$exists": false}
	}
	active := []terminal.Record(nil)
	if after == "" {
		activeFilter := cloneBSONMap(base)
		activeFilter["$or"] = bson.A{
			bson.M{"state": bson.M{"$ne": terminal.StateEnded}},
			bson.M{"state": terminal.StateEnded, "close_operation_id": bson.M{"$exists": true}, "closed_at": bson.M{"$exists": false}},
		}
		activeCursor, err := s.database.Collection(TerminalsCollection).Find(ctx, activeFilter, options.Find().SetSort(bson.D{{Key: "created_at", Value: 1}, {Key: "_id", Value: 1}}).SetLimit(1025))
		if err != nil {
			return nil, "", err
		}
		if err := activeCursor.All(ctx, &active); err != nil {
			activeCursor.Close(ctx)
			return nil, "", err
		}
		activeCursor.Close(ctx)
		if len(active) > 1024 {
			return nil, "", errors.New("active terminal inventory exceeds configured maximum")
		}
	}
	filter := cloneBSONMap(base)
	filter["state"] = terminal.StateEnded
	if includeClosed {
		filter["$or"] = bson.A{
			bson.M{"close_operation_id": bson.M{"$exists": false}},
			bson.M{"closed_at": bson.M{"$exists": true}},
		}
	} else {
		filter["close_operation_id"] = bson.M{"$exists": false}
	}
	if after != "" {
		var cursorRecord terminal.Record
		err := s.database.Collection(TerminalsCollection).FindOne(ctx, bson.M{"_id": after, "owner_id": ownerID, "session_id": sessionID}).Decode(&cursorRecord)
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, "", terminal.ErrConflict
		}
		if err != nil {
			return nil, "", err
		}
		if cursorRecord.State != terminal.StateEnded {
			return nil, "", terminal.ErrConflict
		}
		filter["$or"] = bson.A{
			bson.M{"created_at": bson.M{"$gt": cursorRecord.CreatedAt}},
			bson.M{"created_at": cursorRecord.CreatedAt, "_id": bson.M{"$gt": cursorRecord.ID}},
		}
	}
	cursor, err := s.database.Collection(TerminalsCollection).Find(ctx, filter, options.Find().SetSort(bson.D{{Key: "created_at", Value: 1}, {Key: "_id", Value: 1}}).SetLimit(int64(limit+1)))
	if err != nil {
		return nil, "", err
	}
	defer cursor.Close(ctx)
	var records []terminal.Record
	if err := cursor.All(ctx, &records); err != nil {
		return nil, "", err
	}
	next := ""
	if len(records) > limit {
		next = records[limit-1].ID
		records = records[:limit]
	}
	return append(active, records...), next, nil
}

func cloneBSONMap(source bson.M) bson.M {
	result := make(bson.M, len(source))
	for key, value := range source {
		result[key] = value
	}
	return result
}

func (s *Store) TransitionTerminal(ctx context.Context, id string, from, to terminal.State, fields map[string]any) (bool, error) {
	if !terminal.CanTransition(from, to) {
		return false, fmt.Errorf("invalid terminal transition %s -> %s", from, to)
	}
	set := bson.M{"state": to}
	unset := bson.M{}
	for key, value := range fields {
		if value == nil {
			unset[key] = ""
		} else {
			set[key] = value
		}
	}
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	update := terminalFieldsUpdate(set, unset)
	result, err := s.database.Collection(TerminalsCollection).UpdateOne(ctx, bson.M{"_id": id, "state": from}, update)
	return err == nil && result.ModifiedCount == 1, err
}

func (s *Store) UpdateTerminal(ctx context.Context, id string, state terminal.State, fields map[string]any) (bool, error) {
	set := bson.M{}
	unset := bson.M{}
	for key, value := range fields {
		if value == nil {
			unset[key] = ""
		} else {
			set[key] = value
		}
	}
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	update := terminalFieldsUpdate(set, unset)
	result, err := s.database.Collection(TerminalsCollection).UpdateOne(ctx, bson.M{"_id": id, "state": state}, update)
	return err == nil && result.MatchedCount == 1, err
}

// RenameTerminal commits the title, its display timestamp, and its ordering
// revision in one MongoDB operation. The revision orders accepted writes;
// wall-clock timestamps are display metadata only.
func (s *Store) RenameTerminal(ctx context.Context, expected terminal.Record, title string, changedAt time.Time) (terminal.Record, bool, error) {
	if err := s.checkMutation(); err != nil {
		return terminal.Record{}, false, err
	}
	filter := bson.M{
		"_id": expected.ID, "owner_id": expected.OwnerID, "state": expected.State,
		"generation": expected.Generation, "runtime_incarnation": expected.RuntimeIncarnation,
	}
	update := bson.M{
		"$set": bson.M{"title": title, "title_updated_at": changedAt},
		"$inc": bson.M{"title_revision": 1},
	}
	result := s.database.Collection(TerminalsCollection).FindOneAndUpdate(ctx, filter, update, options.FindOneAndUpdate().SetReturnDocument(options.After))
	if errors.Is(result.Err(), mongo.ErrNoDocuments) {
		return terminal.Record{}, false, nil
	}
	if result.Err() != nil {
		return terminal.Record{}, false, result.Err()
	}
	var record terminal.Record
	if err := result.Decode(&record); err != nil {
		return terminal.Record{}, false, err
	}
	return record, true, nil
}

// UpdateTerminalAgent performs the ordering check in the same Mongo operation
// that stores the snapshot. Observer revisions are global for a terminal, so a
// different binding must still advance the revision to establish a new epoch.
func (s *Store) UpdateTerminalAgent(ctx context.Context, id string, state terminal.State, generation int64, runtimeIncarnation string, metadata terminal.AgentMetadata) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	newer := bson.A{
		bson.M{"agent": bson.M{"$exists": false}},
		bson.M{"agent.revision": bson.M{"$exists": false}},
		bson.M{"agent.revision": bson.M{"$lt": metadata.Revision}},
	}
	if metadata.ObservedAt != nil {
		newer = append(newer, bson.M{
			"agent.revision": metadata.Revision,
			"agent.binding":  metadata.Binding,
			"$or": bson.A{
				bson.M{"agent.observed_at": bson.M{"$exists": false}},
				bson.M{"agent.observed_at": bson.M{"$lte": *metadata.ObservedAt}},
			},
		})
	}
	filter := bson.M{"_id": id, "state": state, "generation": generation, "runtime_incarnation": runtimeIncarnation, "$or": newer}
	fields := bson.M{
		"agent":          bson.M{"$literal": metadata},
		"recap_revision": bson.M{"$add": bson.A{bson.M{"$ifNull": bson.A{"$recap_revision", 0}}, bson.M{"$cond": bson.A{bson.M{"$eq": bson.A{"$agent.binding", bson.M{"$literal": metadata.Binding}}}, 0, 1}}}},
		"recap":          bson.M{"$cond": bson.A{bson.M{"$eq": bson.A{"$agent.binding", bson.M{"$literal": metadata.Binding}}}, "$recap", "$$REMOVE"}},
	}
	if state == terminal.StateRunning && metadata.ConfirmedBinding() {
		fields["first_agent_bound_at"] = bson.M{"$ifNull": bson.A{"$first_agent_bound_at", *metadata.ObservedAt}}
	}
	result, err := s.database.Collection(TerminalsCollection).UpdateOne(ctx, filter, mongo.Pipeline{{{Key: "$set", Value: fields}}})
	return err == nil && result.ModifiedCount == 1, err
}

func (s *Store) ListIncompleteTerminals(ctx context.Context) ([]terminal.Record, error) {
	cursor, err := s.database.Collection(TerminalsCollection).Find(ctx, bson.M{"state": bson.M{"$in": bson.A{terminal.StateStarting, terminal.StateRunning, terminal.StateStopping}}})
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	var records []terminal.Record
	if err := cursor.All(ctx, &records); err != nil {
		return nil, err
	}
	return records, nil
}

func (s *Store) SetRuntimeExecutionObservationProjection(ctx context.Context, id string, expected appRuntime.Sandbox, count int, observation *appRuntime.ExecutionObservation, now time.Time) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	changed := bson.M{"$or": bson.A{bson.M{"$ne": bson.A{bson.M{"$ifNull": bson.A{"$active_executions", 0}}, count}}, bson.M{"$ne": bson.A{bson.M{"$ifNull": bson.A{"$execution_observation", nil}}, bson.M{"$literal": observation}}}}}
	revision := bson.M{"$ifNull": bson.A{"$view_revision", 0}}
	update := mongo.Pipeline{{{Key: "$set", Value: bson.M{"active_executions": count, "execution_observation": bson.M{"$literal": observation}, "view_revision": bson.M{"$cond": bson.A{changed, bson.M{"$add": bson.A{revision, 1}}, revision}}, "updated_at": bson.M{"$cond": bson.A{changed, now, "$updated_at"}}}}}}
	result, err := s.database.Collection(SessionsCollection).UpdateOne(ctx, bson.M{"_id": id, "status": bson.M{"$ne": session.StateDeleted}, "runtime_reachable": true, "container_id": expected.ContainerID, "runtime_incarnation": expected.RuntimeIncarnation}, update)
	return err == nil && result.MatchedCount == 1, err
}

func agentEnum(extra ...string) bson.A {
	result := bson.A{}
	for _, value := range extra {
		result = append(result, value)
	}
	for _, kind := range agents.Kinds() {
		result = append(result, kind)
	}
	return result
}

// closed_at is write-once even when reconciliation raced an accepted close.
// Other metadata still updates atomically with that first confirmed timestamp.
func terminalFieldsUpdate(set, unset bson.M) any {
	delete(unset, "closed_at")
	if closed, ok := set["closed_at"]; ok {
		expressions := bson.M{}
		for key, value := range set {
			expressions[key] = bson.M{"$literal": value}
		}
		expressions["closed_at"] = bson.M{"$ifNull": bson.A{"$closed_at", bson.M{"$literal": closed}}}
		pipeline := mongo.Pipeline{{{Key: "$set", Value: expressions}}}
		if len(unset) > 0 {
			keys := bson.A{}
			for key := range unset {
				keys = append(keys, key)
			}
			pipeline = append(pipeline, bson.D{{Key: "$unset", Value: keys}})
		}
		return pipeline
	}
	update := bson.M{}
	if len(set) > 0 {
		update["$set"] = set
	}
	if len(unset) > 0 {
		update["$unset"] = unset
	}
	return update
}
