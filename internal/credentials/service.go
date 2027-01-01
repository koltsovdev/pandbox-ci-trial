package credentials

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/koltsovdev/pandbox/internal/artifact"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
)

type Record struct {
	ID         string    `bson:"_id" json:"id"`
	OwnerID    string    `bson:"owner_id" json:"-"`
	Kind       string    `bson:"kind" json:"kind"`
	Name       string    `bson:"name" json:"name"`
	Ciphertext []byte    `bson:"ciphertext" json:"-"`
	CreatedAt  time.Time `bson:"created_at" json:"created_at"`
	UpdatedAt  time.Time `bson:"updated_at" json:"updated_at"`
	// ImageBinding is an open projection of the managed image the sealed
	// value currently binds. It is written in the same version write as the
	// ciphertext and never exposed through the API.
	ImageBinding *ImageBinding `bson:"image_binding,omitempty" json:"-"`
}

// ImageBinding names the artifact generation a credential lifecycle holds and
// the holder generation that stored it. It contains no secret.
type ImageBinding struct {
	Artifact artifact.Ref         `bson:"artifact" json:"-"`
	Holder   string               `bson:"holder" json:"-"`
	Unit     *artifact.ToolUnit   `bson:"unit,omitempty" json:"-"`
	Base     *artifact.LocalImage `bson:"base,omitempty" json:"-"`
}

// Repository stores the encrypted records. A write whose result is unknown
// returns a *writeoutcome.UnconfirmedError; any other error of a write means
// that nothing was saved.
type Repository interface {
	UpsertCredential(context.Context, Record) error
	InsertCredential(context.Context, Record) (bool, error)
	ReplaceCredentialVersion(context.Context, Record, []byte) (bool, error)
	CredentialByID(context.Context, string) (Record, error)
	ListCredentials(context.Context, string) ([]Record, error)
	DeleteCredential(context.Context, string, string) error
	DeleteCredentialVersion(context.Context, string, string, []byte) (bool, error)
}

type WriteOutcome uint8

const (
	WriteConflict WriteOutcome = iota
	WriteApplied
)

type Service struct {
	notifyMu    sync.RWMutex
	onChange    func(string)
	onKind      func(ownerID, kind string)
	repository  Repository
	vault       *cryptoutil.AEAD
	mutationCtx context.Context
	now         func() time.Time
}

var ErrInvalidInput = errors.New("invalid credential input")
var ErrNotFound = errors.New("credential not found")

// ErrWriteRejected identifies a store response that proves the version write did not apply.
var ErrWriteRejected = errors.New("credential write rejected")

var componentPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

func NewService(repository Repository, vault *cryptoutil.AEAD) (*Service, error) {
	return NewServiceWithMutationContext(context.Background(), repository, vault)
}

func NewServiceWithMutationContext(mutationCtx context.Context, repository Repository, vault *cryptoutil.AEAD) (*Service, error) {
	if mutationCtx == nil {
		return nil, errors.New("mutation context is required")
	}
	if repository == nil {
		return nil, errors.New("credential repository is required")
	}
	if vault == nil {
		return nil, errors.New("credential cipher is required")
	}
	return &Service{repository: repository, vault: vault, mutationCtx: mutationCtx, now: time.Now}, nil
}

// Fingerprint is a keyed proof for comparing credential values without exporting them.
func (s *Service) Fingerprint(domain string, value []byte) string {
	return s.vault.Digest(domain, value)
}

func (s *Service) checkMutation() error {
	if err := s.mutationCtx.Err(); err != nil {
		return fmt.Errorf("credential mutation is fenced: %w", err)
	}
	return nil
}

func (s *Service) Put(ctx context.Context, ownerID, kind, name string, value []byte) (Record, error) {
	record, err := s.seal(ownerID, kind, name, value, time.Time{})
	if err != nil {
		return Record{}, err
	}
	if err := s.checkMutation(); err != nil {
		return Record{}, err
	}
	if err := s.repository.UpsertCredential(ctx, record); err != nil {
		s.notifyUnconfirmed(ownerID, record.Kind, err)
		return Record{}, fmt.Errorf("store credential: %w", err)
	}
	s.notifyChange(ownerID, record.Kind)
	return record, nil
}

func (s *Service) seal(ownerID, kind, name string, value []byte, createdAt time.Time) (Record, error) {
	kind, name = strings.ToLower(strings.TrimSpace(kind)), strings.ToLower(strings.TrimSpace(name))
	if !componentPattern.MatchString(kind) || !componentPattern.MatchString(name) {
		return Record{}, ErrInvalidInput
	}
	if len(value) == 0 || len(value) > 1<<20 {
		return Record{}, ErrInvalidInput
	}
	switch {
	case kind == "gitlab" || kind == "github" || kind == "openai":
		if strings.ContainsAny(string(value), "\r\n \t") {
			return Record{}, ErrInvalidInput
		}
	case kind == MattermostKind:
		if name != MattermostName || !validMattermostConfig(value) {
			return Record{}, ErrInvalidInput
		}
	case kind == TelegramKind:
		if _, err := ParseTelegramConfig(value); name != TelegramName || err != nil {
			return Record{}, ErrInvalidInput
		}
	case agents.IsAgent(kind):
		var document map[string]any
		if json.Unmarshal(value, &document) != nil || document == nil {
			return Record{}, ErrInvalidInput
		}
	default:
		return Record{}, ErrInvalidInput
	}
	id := kind + ":" + name
	ciphertext, err := s.vault.Seal(value, []byte("credential:"+ownerID+":"+id))
	if err != nil {
		return Record{}, err
	}
	now := s.now().UTC()
	if createdAt.IsZero() {
		createdAt = now
	}
	return Record{ID: id, OwnerID: ownerID, Kind: kind, Name: name, Ciphertext: ciphertext, CreatedAt: createdAt, UpdatedAt: now}, nil
}

func (s *Service) Create(ctx context.Context, ownerID, kind, name string, value []byte) (Record, WriteOutcome, error) {
	return s.CreateWithBinding(ctx, ownerID, kind, name, value, nil)
}

// CreateWithBinding stores value together with its open image binding.
func (s *Service) CreateWithBinding(ctx context.Context, ownerID, kind, name string, value []byte, binding *ImageBinding) (Record, WriteOutcome, error) {
	record, err := s.seal(ownerID, kind, name, value, time.Time{})
	if err != nil {
		return Record{}, WriteConflict, err
	}
	record.ImageBinding = binding
	if err := s.checkMutation(); err != nil {
		return Record{}, WriteConflict, err
	}
	applied, err := s.repository.InsertCredential(ctx, record)
	if err != nil {
		s.notifyUnconfirmed(ownerID, record.Kind, err)
		return Record{}, WriteConflict, fmt.Errorf("create credential: %w", err)
	}
	if !applied {
		return Record{}, WriteConflict, nil
	}
	s.notifyChange(ownerID, record.Kind)
	return record, WriteApplied, nil
}

func (s *Service) ReplaceIfCurrent(ctx context.Context, ownerID string, previous Record, value []byte) (Record, WriteOutcome, error) {
	return s.ReplaceIfCurrentWithBinding(ctx, ownerID, previous, value, nil)
}

// ReplaceIfCurrentWithBinding replaces the version and its open image binding
// in the same compare-and-set. A nil binding removes it.
func (s *Service) ReplaceIfCurrentWithBinding(ctx context.Context, ownerID string, previous Record, value []byte, binding *ImageBinding) (Record, WriteOutcome, error) {
	if previous.OwnerID != ownerID {
		return Record{}, WriteConflict, ErrNotFound
	}
	record, err := s.seal(ownerID, previous.Kind, previous.Name, value, previous.CreatedAt)
	if err != nil {
		return Record{}, WriteConflict, err
	}
	record.ImageBinding = binding
	if err := s.checkMutation(); err != nil {
		return Record{}, WriteConflict, err
	}
	applied, err := s.repository.ReplaceCredentialVersion(ctx, record, previous.Ciphertext)
	if err != nil {
		s.notifyUnconfirmed(ownerID, record.Kind, err)
		return Record{}, WriteConflict, fmt.Errorf("replace credential: %w", err)
	}
	if !applied {
		return Record{}, WriteConflict, nil
	}
	s.notifyChange(ownerID, record.Kind)
	return record, WriteApplied, nil
}

func (s *Service) Get(ctx context.Context, ownerID, kind, name string) ([]byte, error) {
	value, _, err := s.GetRecord(ctx, ownerID, kind, name)
	return value, err
}

// GetRecord returns the owner's plaintext and encrypted durable version.
// It returns the version even if decryption fails so DeleteIfCurrent can
// remove that exact record without deleting a replacement credential.
func (s *Service) GetRecord(ctx context.Context, ownerID, kind, name string) ([]byte, Record, error) {
	id := strings.ToLower(strings.TrimSpace(kind)) + ":" + strings.ToLower(strings.TrimSpace(name))
	record, err := s.repository.CredentialByID(ctx, id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, Record{}, ErrNotFound
		}
		return nil, Record{}, fmt.Errorf("load credential: %w", err)
	}
	if record.OwnerID != ownerID {
		return nil, Record{}, ErrNotFound
	}
	value, err := s.vault.Open(record.Ciphertext, []byte("credential:"+ownerID+":"+id))
	if err != nil {
		return nil, record, err
	}
	return value, record, nil
}

// GetRecordByID is used by singleton lifecycle coordinators during startup,
// before an HTTP request supplies the installation owner ID.
func (s *Service) GetRecordByID(ctx context.Context, id string) ([]byte, Record, error) {
	record, err := s.repository.CredentialByID(ctx, strings.ToLower(strings.TrimSpace(id)))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, Record{}, ErrNotFound
		}
		return nil, Record{}, fmt.Errorf("load credential: %w", err)
	}
	value, err := s.vault.Open(record.Ciphertext, []byte("credential:"+record.OwnerID+":"+record.ID))
	if err != nil {
		return nil, Record{}, err
	}
	return value, record, nil
}

func (s *Service) List(ctx context.Context, ownerID string) ([]Record, error) {
	return s.repository.ListCredentials(ctx, ownerID)
}
func (s *Service) Delete(ctx context.Context, ownerID, id string) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	if err := s.repository.DeleteCredential(ctx, ownerID, id); err != nil {
		s.notifyUnconfirmed(ownerID, kindOf(id), err)
		return err
	}
	s.notifyChange(ownerID, kindOf(id))
	return nil
}

func (s *Service) DeleteIfCurrent(ctx context.Context, ownerID string, record Record) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	deleted, err := s.repository.DeleteCredentialVersion(ctx, ownerID, record.ID, record.Ciphertext)
	if err != nil {
		s.notifyUnconfirmed(ownerID, record.Kind, err)
	} else if deleted {
		s.notifyChange(ownerID, record.Kind)
	}
	return deleted, err
}

func (s *Service) SetChangeNotifier(notify func(string)) {
	s.notifyMu.Lock()
	defer s.notifyMu.Unlock()
	s.onChange = notify
}

// SetKindNotifier installs what hears of the same changes with the kind of the
// credential.
func (s *Service) SetKindNotifier(notify func(ownerID, kind string)) {
	s.notifyMu.Lock()
	defer s.notifyMu.Unlock()
	s.onKind = notify
}

func kindOf(id string) string {
	kind, _, _ := strings.Cut(id, ":")
	return kind
}

// notifyUnconfirmed follows a failed write. It may have been saved, and then
// whoever shows it reads again.
func (s *Service) notifyUnconfirmed(ownerID, kind string, err error) {
	if writeoutcome.MayHaveSaved(err) {
		s.notifyChange(ownerID, kind)
	}
}

func (s *Service) notifyChange(ownerID, kind string) {
	s.notifyMu.RLock()
	notify, notifyKind := s.onChange, s.onKind
	s.notifyMu.RUnlock()
	if notify != nil {
		notify(ownerID)
	}
	if notifyKind != nil {
		notifyKind(ownerID, kind)
	}
}
