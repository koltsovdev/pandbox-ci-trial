package session

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"

	"github.com/koltsovdev/pandbox/internal/agents"
)

const (
	LaunchInteractive = "interactive"
	LaunchHeadless    = "headless"
)

// AgentSelection describes client-selected parameters, not provider observations.
// It does not launch a process or change an accepted execution's frozen argv.
type AgentSelection struct {
	Kind   string `bson:"kind" json:"kind"`
	Model  string `bson:"model" json:"model"`
	Effort string `bson:"effort" json:"effort"`
}

// RecentAgentModel is the latest successful create using a model on this account.
type RecentAgentModel struct {
	AgentSelection `bson:",inline"`
	SucceededAt    time.Time `bson:"succeeded_at" json:"succeeded_at"`
	SourceID       string    `bson:"source_id" json:"-"`
}

func (s AgentSelection) Valid() bool {
	if !agents.IsAgent(s.Kind) {
		return false
	}
	for i, value := range []string{s.Kind, s.Model, s.Effort} {
		limit := 128
		if i != 1 {
			limit = 64
		}
		if value == "" || len(value) > limit || value != strings.TrimSpace(value) || strings.IndexFunc(value, unicode.IsControl) >= 0 {
			return false
		}
	}
	return true
}

// UnsupportedSelectionError rejects a new selection whose model or effort is
// not offered in the V1 agent catalog (GET /v1/agents). V1 never substitutes a
// default for it.
type UnsupportedSelectionError struct {
	Kind  string
	Field string // "model" or "effort"
	Value string
}

func (e *UnsupportedSelectionError) Error() string {
	label := e.Kind
	if agent, ok := agents.Lookup(e.Kind); ok {
		label = agent.Label
	}
	return fmt.Sprintf("%s %s %q is not offered; choose one from GET /v1/agents", label, e.Field, e.Value)
}

// Offered checks a new selection against the V1 catalog. Persisted selections
// are only shape-checked by Valid, so sessions and pairs created with a model
// that was later retired keep working.
func (s AgentSelection) Offered() error {
	if !s.Valid() {
		return ErrInvalidInput
	}
	agent, _ := agents.Lookup(s.Kind)
	if _, ok := agent.Model(s.Model); !ok {
		return &UnsupportedSelectionError{Kind: s.Kind, Field: "model", Value: s.Model}
	}
	if _, ok := agent.Effort(s.Effort); !ok {
		return &UnsupportedSelectionError{Kind: s.Kind, Field: "effort", Value: s.Effort}
	}
	return nil
}

func cloneAgentSelection(value *AgentSelection) *AgentSelection {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func (r Record) IsHeadless() bool { return r.LaunchMode == LaunchHeadless }

func SafeRepositoryPath(value string) string {
	if value == "" || len(value) > 1024 {
		return ""
	}
	for _, segment := range strings.Split(value, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return ""
		}
		for _, char := range segment {
			if !unicode.IsLetter(char) && !unicode.IsDigit(char) && char != '_' && char != '-' && char != '.' {
				return ""
			}
		}
	}
	return value
}

var ErrSelectionConflict = errors.New("agent selection revision conflict")

type AgentSelectionRepository interface {
	UpdateSessionAgentSelection(context.Context, string, string, AgentSelection, int64, time.Time) (Record, error)
}

func (s *Service) UpdateAgentSelection(ctx context.Context, ownerID, id string, selection AgentSelection, expectedRevision int64) (Record, error) {
	if expectedRevision < 0 || expectedRevision == math.MaxInt64 {
		return Record{}, ErrInvalidInput
	}
	if err := selection.Offered(); err != nil {
		accepted, ok, readErr := s.acceptedSelection(ctx, ownerID, id, selection, expectedRevision)
		if readErr != nil {
			// Without the stored session the replay is undecided; a catalog
			// refusal here would be read as final for a committed change.
			return Record{}, readErr
		}
		if ok {
			return accepted, nil
		}
		return Record{}, err
	}
	ctx, release := s.guardMutation(ctx)
	defer release()
	store, ok := s.repository.(AgentSelectionRepository)
	if !ok {
		return Record{}, errors.New("agent selection repository is unavailable")
	}
	record, err := store.UpdateSessionAgentSelection(ctx, ownerID, id, selection, expectedRevision, s.now().UTC())
	return publicRecord(record), err
}

// acceptedSelection replays an update the store already acknowledged — the
// unchanged value at the caller's revision, or the exact committed transition
// from it — so a retry after V1 retired the selection still succeeds. A new
// transition to a value outside the catalog is never accepted here. A failed
// read is returned as an error, distinct from "read, and not a replay".
func (s *Service) acceptedSelection(ctx context.Context, ownerID, id string, selection AgentSelection, expected int64) (Record, bool, error) {
	if !selection.Valid() {
		return Record{}, false, nil
	}
	record, err := s.repository.SessionByID(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, err
	}
	if record.OwnerID != ownerID || record.AgentSelection == nil || *record.AgentSelection != selection {
		return Record{}, false, nil
	}
	if record.Status == StateDeleted || record.Status == StateDeleting || record.Lifecycle.PendingDelete != nil || record.Lifecycle.Delete != nil {
		return Record{}, false, nil
	}
	unchanged := record.AgentSelectionRevision == expected
	committed := record.AgentSelectionRevision == expected+1 && record.AgentSelectionUpdateBase != nil && *record.AgentSelectionUpdateBase == expected
	if !unchanged && !committed {
		return Record{}, false, nil
	}
	return publicRecord(record), true, nil
}

func (s *Service) InstallationID(ctx context.Context) (string, error) {
	store, ok := s.repository.(interface {
		InstallationID(context.Context) (string, error)
	})
	if !ok {
		return "", errors.New("installation identity is unavailable")
	}
	return store.InstallationID(ctx)
}

type RecentRepository struct {
	RepositoryID     string    `bson:"_id"`
	FirstWorkReadyAt time.Time `bson:"first_work_ready_at"`
}

type RecentRepositoryStore interface {
	RecentRepositories(context.Context, string, *RecentRepository, int) ([]RecentRepository, error)
}

func (s *Service) RecentRepositories(ctx context.Context, ownerID string, after *RecentRepository, limit int) ([]RecentRepository, error) {
	store, ok := s.repository.(RecentRepositoryStore)
	if !ok {
		return nil, errors.New("repository history is unavailable")
	}
	return store.RecentRepositories(ctx, ownerID, after, limit)
}
