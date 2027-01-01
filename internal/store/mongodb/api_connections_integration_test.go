//go:build integration

package mongodb

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/apiconnections"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/environment"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func runAPIConnectionsDurableAtomicCASAndProfileMetadata(t *testing.T) {
	base := os.Getenv("MONGO_TEST_URI")
	if base == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("MONGO_TEST_URI required")
		}
		t.Skip("MONGO_TEST_URI not set")
	}
	uri, database := isolatedIntegrationURI(t, base)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, database) })
	store, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close(context.Background())
	cipher, _ := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	service := apiconnections.NewService(store, cipher, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	token := "mongo-canary"
	input := apiconnections.Input{Name: "Same name", BaseURL: "https://api.example/api/", Documentation: "full documentation", Token: &token}
	first, err := service.Save(ctx, apiconnections.Browser(), "", input)
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.Save(ctx, apiconnections.Browser(), "", input)
	if err != nil || first.ID == second.ID {
		t.Fatal("non-unique ID", err)
	}
	now := time.Now().UTC()
	profile := environment.Profile{ID: "profile-api", OwnerID: "owner", Name: "API profile", Revision: 1, Definition: environment.DefaultDefinition(), CreatedAt: now, UpdatedAt: now}
	if err = store.CreateEnvironmentProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{environment.DefaultProfileID, profile.ID} {
		_, err = store.profileCollection().UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": bson.M{"status": "ready", "ready": bson.M{"workspace_build_key": "build-unchanged", "environment_fingerprint": "fingerprint-unchanged"}, "desired": bson.M{"workspace_build_key": "build-unchanged"}, "frozen_input": []byte("input-unchanged")}})
		if err != nil {
			t.Fatal(err)
		}
		before, e := store.EnvironmentProfile(ctx, "owner", id)
		if e != nil {
			t.Fatal(e)
		}
		updated, e := store.UpdateProfileAPIConnectionsCAS(ctx, "owner", id, 0, []string{first.ID, second.ID})
		if e != nil {
			t.Fatal(e)
		}
		if updated.APIConnectionsRevision != 1 || len(updated.APIConnectionIDs) != 2 {
			t.Fatal("assignment not durable")
		}
		updated.APIConnectionsRevision = before.APIConnectionsRevision
		updated.APIConnectionIDs = before.APIConnectionIDs
		if !reflect.DeepEqual(updated, before) {
			t.Fatal("assignment touched build/preparation or readiness")
		}
		if _, e = store.UpdateProfileAPIConnectionsCAS(ctx, "owner", id, 0, nil); !errors.Is(e, environment.ErrProfileConflict) {
			t.Fatal("stale assignment CAS accepted", e)
		}
	}
	if _, err = store.UpdateEnvironmentProfileCAS(ctx, "owner", environment.DefaultProfileID, 1, "Edited", environment.DefaultDefinition(), now); !errors.Is(err, environment.ErrProfileConflict) {
		t.Fatal("system definition became editable")
	}
	// URL, documentation and encrypted token are one CAS document: only one edit
	// can win, with no mixed old/new metadata or credential.
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, name := range []string{"A", "B"} {
		wg.Go(func() {
			value := name + "-token"
			_, e := service.Save(ctx, apiconnections.Browser(), first.ID, apiconnections.Input{Name: name, BaseURL: "https://api.example/" + name + "/", Documentation: name, Token: &value, ExpectedRevision: 1})
			results <- e
		})
	}
	wg.Wait()
	close(results)
	success, conflict := 0, 0
	for e := range results {
		if e == nil {
			success++
		} else if errors.Is(e, apiconnections.ErrConflict) {
			conflict++
		} else {
			t.Fatal(e)
		}
	}
	if success != 1 || conflict != 1 {
		t.Fatal("atomic CAS failed", success, conflict)
	}
	current, err := store.APIConnection(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	plaintext, err := cipher.Open(current.TokenCiphertext, []byte("pandbox:api-connection:token:"+current.ID))
	if err != nil || string(plaintext) != current.Name+"-token" || current.Documentation != current.Name || current.BaseURL != "https://api.example/"+current.Name+"/" {
		t.Fatal("mixed document after concurrent edit", err)
	}
	reopened, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close(context.Background())
	durable, err := reopened.EnvironmentProfile(ctx, "owner", environment.DefaultProfileID)
	if err != nil || durable.APIConnectionsRevision != 1 || len(durable.APIConnectionIDs) != 2 {
		t.Fatal("restart lost assignment", err)
	}
	// A legacy document has encrypted token bytes but no stored state field.
	var legacy bson.Raw
	if err = reopened.database.Collection(APIConnectionsCollection).FindOne(ctx, bson.M{"_id": first.ID}).Decode(&legacy); err != nil {
		t.Fatal(err)
	}
	if _, err = legacy.LookupErr("state"); err == nil {
		t.Fatal("connection state must be derived at read time")
	}
	descriptions, err := service.Describe(ctx, durable.APIConnectionIDs)
	if err != nil || len(descriptions) != 2 || descriptions[0].State != apiconnections.Connected {
		t.Fatal("legacy record did not load as connected", err)
	}

	disconnected, err := service.Disconnect(ctx, apiconnections.Browser(), first.ID, current.Revision)
	if err != nil || disconnected.State != apiconnections.Disconnected || disconnected.ID != current.ID ||
		disconnected.Name != current.Name || disconnected.BaseURL != current.BaseURL || disconnected.Documentation != current.Documentation {
		t.Fatalf("disconnection changed metadata or failed: %v", err)
	}
	var cleared bson.Raw
	if err = reopened.database.Collection(APIConnectionsCollection).FindOne(ctx, bson.M{"_id": first.ID}).Decode(&cleared); err != nil {
		t.Fatal(err)
	}
	if _, binary, ok := cleared.Lookup("token_ciphertext").BinaryOK(); !ok || len(binary) != 0 {
		t.Fatal("disconnection must leave a present, empty BSON binary for the previous Manager")
	}
	// The deployed Manager uses this same required-binary contract in Initialize.
	if err := reopened.Initialize(ctx); err != nil {
		t.Fatalf("Manager could not initialize after disconnection: %v", err)
	}
	relay := apiconnections.HTTP{
		Connections: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Authority: func() bool { t.Error("disconnected request reached dispatch"); return false },
	}
	refused := relay.Do(ctx, apiconnections.RequestIdentity{}, []string{first.ID},
		apiconnections.Request{ConnectionID: first.ID, Method: "GET", Target: "/status"})
	if refused.Status != http.StatusConflict || refused.Reason != "connection_disconnected" || refused.Outcome != "not_dispatched" {
		t.Fatalf("unexpected disconnected response: %d %s", refused.Status, refused.Reason)
	}
	for _, id := range []string{environment.DefaultProfileID, profile.ID} {
		assignment, err := reopened.EnvironmentProfile(ctx, "owner", id)
		if err != nil || assignment.APIConnectionsRevision != 1 || !reflect.DeepEqual(assignment.APIConnectionIDs, []string{first.ID, second.ID}) {
			t.Fatal("disconnect changed profile assignments", err)
		}
	}
	restored, err := service.Save(ctx, apiconnections.Browser(), first.ID, apiconnections.Input{
		Name: disconnected.Name, BaseURL: disconnected.BaseURL, Documentation: disconnected.Documentation,
		Token: new("replacement-mongo-canary"), ExpectedRevision: disconnected.Revision,
	})
	if err != nil || restored.ID != first.ID || restored.State != apiconnections.Connected {
		t.Fatalf("reconnection did not restore the original ID: %v", err)
	}
	if err = service.Delete(ctx, apiconnections.Browser(), first.ID, restored.Revision); err != nil {
		t.Fatal(err)
	}
	descriptions, err = service.Describe(ctx, durable.APIConnectionIDs)
	if err != nil || len(descriptions) != 1 || descriptions[0].ID != second.ID {
		t.Fatal("stale ID advertised", err)
	}
}
