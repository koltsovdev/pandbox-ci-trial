package credentials

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
)

func TestServiceEncryptsAndBindsCredentialToOwner(t *testing.T) {
	repository := &memoryRepo{records: map[string]Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	service, _ := NewService(repository, vault)
	record, err := service.Put(context.Background(), "owner", "gitlab", "default", []byte("glpat-secret"))
	if err != nil {
		t.Fatal(err)
	}
	if string(record.Ciphertext) == "glpat-secret" || string(repository.records[record.ID].Ciphertext) == "glpat-secret" {
		t.Fatal("credential stored in plaintext")
	}
	value, err := service.Get(context.Background(), "owner", "gitlab", "default")
	if err != nil || string(value) != "glpat-secret" {
		t.Fatalf("Get = %q, %v", value, err)
	}
	if _, err := service.Get(context.Background(), "other", "gitlab", "default"); err == nil {
		t.Fatal("other owner accessed credential")
	}
}

func TestServiceValidatesProviderPayload(t *testing.T) {
	repository := &memoryRepo{records: map[string]Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	service, _ := NewService(repository, vault)
	for _, test := range []struct {
		kind, value string
	}{
		{kind: "unknown", value: "secret"},
		{kind: "gitlab", value: "token with spaces"},
		{kind: "openai", value: "sk key with spaces"},
		{kind: "openai", value: "sk-key\n"},
		{kind: "codex", value: "not-json"},
	} {
		if _, err := service.Put(context.Background(), "owner", test.kind, "default", []byte(test.value)); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("Put(%q) error = %v, want invalid input", test.kind, err)
		}
	}
	if _, err := service.Put(context.Background(), "owner", "codex", "default", []byte(`{"tokens":{"access_token":"secret"}}`)); err != nil {
		t.Fatalf("valid Codex JSON rejected: %v", err)
	}
	record, err := service.Put(context.Background(), "owner", "openai", "default", []byte("sk-proj-secret"))
	if err != nil || record.ID != "openai:default" {
		t.Fatalf("OpenAI key = %+v, %v", record, err)
	}
	if _, ok := repository.records["codex:default"]; !ok {
		t.Fatal("openai:default replaced codex:default")
	}
}

func TestDeleteIfCurrentDoesNotDeleteNewerCredential(t *testing.T) {
	repository := &memoryRepo{records: map[string]Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	service, _ := NewService(repository, vault)
	older, err := service.Put(context.Background(), "owner", "gitlab", "default", []byte("glpat-older"))
	if err != nil {
		t.Fatal(err)
	}
	newer, err := service.Put(context.Background(), "owner", "gitlab", "default", []byte("glpat-newer"))
	if err != nil {
		t.Fatal(err)
	}
	if deleted, err := service.DeleteIfCurrent(context.Background(), "owner", older); err != nil || deleted {
		t.Fatalf("older revision deletion = %t, %v", deleted, err)
	}
	if deleted, err := service.DeleteIfCurrent(context.Background(), "owner", newer); err != nil || !deleted {
		t.Fatalf("current revision deletion = %t, %v", deleted, err)
	}
}

func TestCreateAndReplaceIfCurrentFenceLifecycleWriters(t *testing.T) {
	repository := &memoryRepo{records: map[string]Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	service, _ := NewService(repository, vault)
	created, outcome, err := service.Create(context.Background(), "owner", "codex", "connection", []byte(`{"revision":1}`))
	if err != nil || outcome != WriteApplied {
		t.Fatalf("Create() = %v, %v", outcome, err)
	}
	if _, outcome, err = service.Create(context.Background(), "owner", "codex", "connection", []byte(`{"revision":99}`)); err != nil || outcome != WriteConflict {
		t.Fatalf("duplicate Create() = %v, %v", outcome, err)
	}
	replaced, outcome, err := service.ReplaceIfCurrent(context.Background(), "owner", created, []byte(`{"revision":2}`))
	if err != nil || outcome != WriteApplied {
		t.Fatalf("ReplaceIfCurrent() = %v, %v", outcome, err)
	}
	if _, outcome, err = service.ReplaceIfCurrent(context.Background(), "owner", created, []byte(`{"revision":3}`)); err != nil || outcome != WriteConflict {
		t.Fatalf("stale ReplaceIfCurrent() = %v, %v", outcome, err)
	}
	value, record, err := service.GetRecord(context.Background(), "owner", "codex", "connection")
	if err != nil || string(value) != `{"revision":2}` || !bytes.Equal(record.Ciphertext, replaced.Ciphertext) {
		t.Fatalf("current record = %s, %+v, %v", value, record, err)
	}
}

type memoryRepo struct{ records map[string]Record }

func TestNotifierPublishesOnlyCommittedCredentialMutations(t *testing.T) {
	for _, kind := range []string{"gitlab", "codex", "claude"} {
		t.Run(kind, func(t *testing.T) {
			repo := &memoryRepo{records: map[string]Record{}}
			vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
			service, _ := NewService(repo, vault)
			value := []byte(`{"revision":1}`)
			if kind == "gitlab" {
				value = []byte("token")
			}
			count := 0
			service.SetChangeNotifier(func(owner string) {
				if owner != "owner" {
					t.Errorf("owner=%q", owner)
				}
				count++
			})
			first, outcome, err := service.Create(t.Context(), "owner", kind, "default", value)
			if err != nil || outcome != WriteApplied || count != 1 {
				t.Fatal("create was not published", outcome, err, count)
			}
			_, outcome, err = service.Create(t.Context(), "owner", kind, "default", value)
			if err != nil || outcome != WriteConflict || count != 1 {
				t.Fatal("conflicting create published", outcome, err, count)
			}
			second, outcome, err := service.ReplaceIfCurrent(t.Context(), "owner", first, value)
			if err != nil || outcome != WriteApplied || count != 2 {
				t.Fatal("replace was not published", outcome, err, count)
			}
			_, outcome, err = service.ReplaceIfCurrent(t.Context(), "owner", first, value)
			if err != nil || outcome != WriteConflict || count != 2 {
				t.Fatal("stale replace published", outcome, err, count)
			}
			if deleted, err := service.DeleteIfCurrent(t.Context(), "owner", first); err != nil || deleted || count != 2 {
				t.Fatal("stale deletion published", deleted, err, count)
			}
			if deleted, err := service.DeleteIfCurrent(t.Context(), "owner", second); err != nil || !deleted || count != 3 {
				t.Fatal("deletion was not published", deleted, err, count)
			}
			if _, err := service.Put(t.Context(), "owner", kind, "default", value); err != nil || count != 4 {
				t.Fatal("put was not published", err, count)
			}
			if err := service.Delete(t.Context(), "owner", kind+":default"); err != nil || count != 5 {
				t.Fatal("delete was not published", err, count)
			}
			if _, err := service.Put(t.Context(), "owner", kind, "default", nil); err == nil || count != 5 {
				t.Fatal("invalid write published", err, count)
			}
		})
	}
}

type failingRepo struct {
	Repository
	err error
}

func (r failingRepo) UpsertCredential(context.Context, Record) error { return r.err }
func (r failingRepo) InsertCredential(context.Context, Record) (bool, error) {
	return false, r.err
}
func (r failingRepo) ReplaceCredentialVersion(context.Context, Record, []byte) (bool, error) {
	return false, r.err
}
func (r failingRepo) DeleteCredential(context.Context, string, string) error { return r.err }
func (r failingRepo) DeleteCredentialVersion(context.Context, string, string, []byte) (bool, error) {
	return false, r.err
}

// A write whose answer was lost may have been saved: whoever shows it reads
// again. A write that was refused or never attempted is silent.
func TestNotifierHearsOfUnconfirmedWrites(t *testing.T) {
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	for _, test := range []struct {
		err  error
		want int
	}{{&writeoutcome.UnconfirmedError{Err: errors.New("the answer was lost")}, 1}, {ErrWriteRejected, 0}, {errors.New("the store is fenced"), 0}} {
		service, _ := NewService(failingRepo{err: test.err}, vault)
		heard := 0
		service.SetChangeNotifier(func(string) { heard++ })
		record := Record{ID: "gitlab:default", OwnerID: "owner", Kind: "gitlab", Name: "default"}
		for name, write := range map[string]func() error{
			"put": func() error {
				_, err := service.Put(t.Context(), "owner", "gitlab", "default", []byte("token"))
				return err
			},
			"create": func() error {
				_, _, err := service.Create(t.Context(), "owner", "gitlab", "default", []byte("token"))
				return err
			},
			"replace": func() error {
				_, _, err := service.ReplaceIfCurrent(t.Context(), "owner", record, []byte("token"))
				return err
			},
			"delete":            func() error { return service.Delete(t.Context(), "owner", record.ID) },
			"delete if current": func() error { _, err := service.DeleteIfCurrent(t.Context(), "owner", record); return err },
		} {
			heard = 0
			if err := write(); !errors.Is(err, test.err) || heard != test.want {
				t.Errorf("%s: %v, heard %d times, want %d", name, err, heard, test.want)
			}
		}
	}
}

func (m *memoryRepo) UpsertCredential(_ context.Context, record Record) error {
	m.records[record.ID] = record
	return nil
}

func (m *memoryRepo) InsertCredential(_ context.Context, record Record) (bool, error) {
	if _, exists := m.records[record.ID]; exists {
		return false, nil
	}
	m.records[record.ID] = record
	return true, nil
}

func (m *memoryRepo) ReplaceCredentialVersion(_ context.Context, record Record, previous []byte) (bool, error) {
	current, exists := m.records[record.ID]
	if !exists || current.OwnerID != record.OwnerID || !bytes.Equal(current.Ciphertext, previous) {
		return false, nil
	}
	m.records[record.ID] = record
	return true, nil
}
func (m *memoryRepo) CredentialByID(_ context.Context, id string) (Record, error) {
	record, ok := m.records[id]
	if !ok {
		return Record{}, errors.New("not found")
	}
	return record, nil
}
func (m *memoryRepo) ListCredentials(_ context.Context, owner string) ([]Record, error) {
	var result []Record
	for _, record := range m.records {
		if record.OwnerID == owner {
			result = append(result, record)
		}
	}
	return result, nil
}
func (m *memoryRepo) DeleteCredential(_ context.Context, owner, id string) error {
	record, ok := m.records[id]
	if ok && record.OwnerID == owner {
		delete(m.records, id)
	}
	return nil
}

func (m *memoryRepo) DeleteCredentialVersion(_ context.Context, owner, id string, ciphertext []byte) (bool, error) {
	record, ok := m.records[id]
	if !ok || record.OwnerID != owner || !bytes.Equal(record.Ciphertext, ciphertext) {
		return false, nil
	}
	delete(m.records, id)
	return true, nil
}
