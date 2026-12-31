package session

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/apiconnections"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/projectsetup"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type sessionAPIStore struct {
	apiconnections.Repository
	records map[string]apiconnections.Connection
}

func (s *sessionAPIStore) ListAPIConnections(context.Context) ([]apiconnections.Connection, error) {
	all := []apiconnections.Connection{}
	for _, c := range s.records {
		all = append(all, c)
	}
	return all, nil
}
func (s *sessionAPIStore) APIConnection(_ context.Context, id string) (apiconnections.Connection, error) {
	c, ok := s.records[id]
	if !ok {
		return c, apiconnections.ErrNotFound
	}
	return c, nil
}
func TestSessionFreezesAPIGrantsAndRefreshesDocumentationOnly(t *testing.T) {
	a := "api-" + strings.Repeat("a", 32)
	b := "api-" + strings.Repeat("b", 32)
	deleted := "api-" + strings.Repeat("d", 32)
	apiStore := &sessionAPIStore{records: map[string]apiconnections.Connection{a: {ID: a, Name: "A", BaseURL: "https://api.example/", Documentation: "Full A", Revision: 1}, b: {ID: b, Name: "B", BaseURL: "https://api.example/", Documentation: "Full B", Revision: 1}}}
	cipher, _ := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	connections := apiconnections.NewService(apiStore, cipher, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	runtime := &fakeRuntime{repository: repository}
	service, _ := NewService(repository, runtime, passProvisioner{}, fixedImages("image"))
	service.SetAPIConnections(connections)
	resolution := environment.Resolution{Platform: "linux/amd64", BaseImage: "sha256:base", BuildContract: environment.LegacyWorkspaceBuildContract, InstallerIdentity: "mise", BuildInputDigest: "lock", Tools: []environment.Tool{{ID: "go", Version: "1.19.13", Backend: "core:go", SourceIdentity: "core:go@1.19.13"}}, Services: []environment.Service{}, WorkspaceImage: "sha256:" + strings.Repeat("a", 64), LocalImage: sessionTestLocalImage(), ValidUntil: time.Now().Add(time.Hour)}
	resolution.WorkspaceBuildKey, resolution.EnvironmentFingerprint, _ = resolution.Identity()
	profiles := &profileRepositoryFixture{profile: environment.Profile{ID: "profile", OwnerID: "owner", Revision: 1, Status: "ready", Definition: environment.Definition{Tools: []environment.ToolChoice{{ID: "go", Selector: environment.Selector{Kind: environment.SelectLatest}}}, Services: []environment.ServiceChoice{}}, Ready: &resolution, Desired: &resolution, APIConnectionIDs: []string{a, deleted}}}
	profiles.profile.PublishedDefinition = profiles.profile.Definition.PublicationDefinition()
	service.SetEnvironmentProfiles(profiles)
	request := CreateRequest{OwnerID: "owner", IdempotencyKey: "first", ProfileID: "profile", ProfileRevision: 1}
	first, err := service.Create(t.Context(), request)
	if err != nil || !reflect.DeepEqual(first.APIConnectionIDs, []string{a}) {
		t.Fatal("invalid frozen grants", err)
	}
	profiles.profile.APIConnectionIDs = []string{b}
	profiles.profile.APIConnectionsRevision++
	retried, err := service.Create(t.Context(), request)
	if err != nil || !reflect.DeepEqual(retried.APIConnectionIDs, []string{a}) {
		t.Fatal("idempotent retry changed grants", err)
	}
	request.IdempotencyKey = "second"
	second, err := service.Create(t.Context(), request)
	if err != nil || !reflect.DeepEqual(second.APIConnectionIDs, []string{b}) {
		t.Fatal("new Sandbox missed assignment", err)
	}
	controller := &Controller{apiRelay: &sessionAPIRelay{connections: connections}}
	initial, err := controller.apiContext(t.Context(), first)
	if err != nil || len(initial) != 1 || string(initial[0].Documentation) != "Full A" {
		t.Fatal("wrong documentation", err)
	}
	dto := appRuntime.EnvironmentContext{APIConnections: initial}
	payload, _ := json.Marshal(dto)
	preparation := projectsetup.Preparation{ContextRevision: 1, ContextConfirmed: true, ContextPayload: payload}
	current := apiStore.records[a]
	current.Documentation = "Changed in full"
	current.Revision++
	apiStore.records[a] = current
	if err = controller.refreshAPIContext(t.Context(), first, &preparation); err != nil || preparation.ContextConfirmed || preparation.ContextRevision != 2 || len(preparation.ContextPayload) != 0 {
		t.Fatal("context did not refresh", err)
	}
	delete(apiStore.records, a)
	after, err := controller.apiContext(t.Context(), first)
	if err != nil || len(after) != 0 {
		t.Fatal("deleted documentation retained", err)
	}
	if !reflect.DeepEqual(first.APIConnectionIDs, []string{a}) {
		t.Fatal("documentation refresh changed grants")
	}
}
