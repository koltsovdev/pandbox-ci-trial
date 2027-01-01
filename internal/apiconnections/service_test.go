package apiconnections

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"

	"github.com/koltsovdev/pandbox/internal/cryptoutil"
)

type memoryRepository struct {
	mu      sync.Mutex
	records map[string]Connection
}

func (m *memoryRepository) CreateAPIConnection(_ context.Context, c Connection) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records[c.ID] = c
	return nil
}
func (m *memoryRepository) APIConnection(_ context.Context, id string) (Connection, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.records[id]
	if !ok {
		return c, ErrNotFound
	}
	return c, nil
}
func (m *memoryRepository) ListAPIConnections(context.Context) ([]Connection, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	all := []Connection{}
	for _, c := range m.records {
		all = append(all, c)
	}
	return all, nil
}
func (m *memoryRepository) UpdateAPIConnectionCAS(_ context.Context, c Connection, revision int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.records[c.ID].Revision != revision {
		return ErrConflict
	}
	m.records[c.ID] = c
	return nil
}
func (m *memoryRepository) DeleteAPIConnectionCAS(_ context.Context, id string, revision int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.records[id].Revision != revision {
		return ErrConflict
	}
	delete(m.records, id)
	return nil
}
func fixtureService(t *testing.T) (*Service, *memoryRepository) {
	t.Helper()
	cipher, err := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	store := &memoryRepository{records: map[string]Connection{}}
	return NewService(store, cipher, slog.New(slog.NewJSONHandler(io.Discard, nil))), store
}
func savedConnection(t *testing.T, s *Service, base string) Connection {
	t.Helper()
	token := "secret-canary-1235-$()-{{TOKEN}}"
	c, err := s.Save(t.Context(), Browser(), "", Input{Name: "Example", BaseURL: base, Documentation: "API documentation", Token: &token})
	if err != nil {
		t.Fatal(err)
	}
	return c
}
func TestEncryptedAtomicCRUDAndWriteOnlyDTO(t *testing.T) {
	s, store := fixtureService(t)
	first := savedConnection(t, s, "https://api.example/api/")
	second := savedConnection(t, s, "https://api.example/api/")
	if first.ID == second.ID || !ValidID(first.ID) || !first.TokenConfigured {
		t.Fatal("invalid identity or configuration")
	}
	all, err := s.List(t.Context())
	if err != nil || len(all) != 2 {
		t.Fatal(all, err)
	}
	payload, _ := json.Marshal(all)
	if bytes.Contains(payload, []byte("ciphertext")) || bytes.Contains(payload, []byte("secret-canary")) {
		t.Fatal("public DTO contains credential")
	}
	stored, _ := store.APIConnection(t.Context(), first.ID)
	if bytes.Contains(stored.TokenCiphertext, []byte("secret-canary")) {
		t.Fatal("plaintext storage")
	}
	if _, err := s.cipher.Open(stored.TokenCiphertext, aad(second.ID)); err == nil {
		t.Fatal("ciphertext accepted under another connection")
	}
	update := Input{Name: "Renamed", BaseURL: "https://other.example/v2/", Documentation: "new documentation", ExpectedRevision: first.Revision}
	updated, err := s.Save(t.Context(), Browser(), first.ID, update)
	if err != nil || updated.ID != first.ID || updated.Revision != 2 {
		t.Fatal(updated, err)
	}
	_, token, err := s.current(t.Context(), first.ID)
	if err != nil || token != "secret-canary-1235-$()-{{TOKEN}}" {
		t.Fatal("edit lost credential", err)
	}
	if _, err = s.Save(t.Context(), Browser(), first.ID, update); !errors.Is(err, ErrConflict) {
		t.Fatal("stale CAS accepted", err)
	}
	replacement := "rotated-canary"
	update.Token = &replacement
	update.ExpectedRevision = 2
	if _, err = s.Save(t.Context(), Browser(), first.ID, update); err != nil {
		t.Fatal(err)
	}
	if err = s.Delete(t.Context(), Browser(), first.ID, 3); err != nil {
		t.Fatal(err)
	}
	descriptions, err := s.Describe(t.Context(), []string{first.ID, second.ID})
	if err != nil || len(descriptions) != 1 || descriptions[0].ID != second.ID {
		t.Fatal("deleted grant advertised", descriptions, err)
	}
	third := savedConnection(t, s, "https://api.example/")
	if third.ID == first.ID {
		t.Fatal("deleted ID reused")
	}
}
func TestInputLimitsAndAssignments(t *testing.T) {
	s, _ := fixtureService(t)
	token := "token"
	for _, input := range []Input{
		{Name: "Test", BaseURL: "http://example.com", Token: &token},
		{Name: "Test", BaseURL: "https://example.com", Documentation: string(bytes.Repeat([]byte("x"), MaxDocumentationBytes+1)), Token: &token},
		{Name: "Test", BaseURL: "https://example.com"},
	} {
		if _, err := s.Save(t.Context(), Browser(), "", input); err == nil {
			t.Fatal("invalid input accepted")
		}
	}
	if ValidateAssignments([]string{"../escape"}) == nil {
		t.Fatal("unsafe assignment accepted")
	}
	c := savedConnection(t, s, "https://api.example/")
	if ValidateAssignments([]string{c.ID, c.ID}) == nil {
		t.Fatal("duplicate assignment accepted")
	}
}
