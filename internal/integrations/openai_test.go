package integrations

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
)

func TestOpenAIKeyIsStatusOnlyAndDisconnects(t *testing.T) {
	repository := &credentialRepository{records: map[string]credentials.Record{}}
	vault, _ := cryptoutil.NewAEAD(make([]byte, 32))
	credentialService, _ := credentials.NewService(repository, vault)
	service, err := NewService(context.Background(), credentialService, acceptingGitLab{}, fixedOwnerVersions(1), &fakeRuntime{}, "base-image", "codex-image", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if status, err := service.Status(context.Background(), "owner"); err != nil || status.OpenAI {
		t.Fatalf("OpenAI connected before a key was saved: %+v %v", status, err)
	}
	if _, err := credentialService.Put(context.Background(), "owner", "openai", "default", []byte("sk-test-canary")); err != nil {
		t.Fatal(err)
	}
	status, err := service.Status(context.Background(), "owner")
	if err != nil || !status.OpenAI || status.GitLab {
		t.Fatalf("status = %+v, %v", status, err)
	}
	encoded, _ := json.Marshal(status)
	if strings.Contains(string(encoded), "sk-test-canary") || !strings.Contains(string(encoded), `"openai":true`) ||
		!strings.Contains(string(encoded), `"voice_max_seconds":900`) {
		t.Fatalf("status DTO = %s", encoded)
	}
	if err := service.Disconnect(context.Background(), "owner", "openai"); err != nil {
		t.Fatal(err)
	}
	if _, ok := repository.records["openai:default"]; ok {
		t.Fatal("disconnect kept the OpenAI key")
	}
	if status, err := service.Status(context.Background(), "owner"); err != nil || status.OpenAI {
		t.Fatalf("status after disconnect = %+v, %v", status, err)
	}
}
