package httpapi

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/session"
)

type pidHistorySessionRepository struct {
	session.Repository
	record session.Record
}

func (r *pidHistorySessionRepository) SessionByID(_ context.Context, id string) (session.Record, error) {
	if r.record.ID != id {
		return session.Record{}, session.ErrNotFound
	}
	return r.record, nil
}

type pidHistoryStore struct {
	samples []observability.PIDSample
}

func (*pidHistoryStore) UpsertSandboxPIDSample(context.Context, observability.PIDSample) error {
	return nil
}
func (s *pidHistoryStore) ListSandboxPIDSamples(_ context.Context, sandboxID string, _ time.Time, _ int) ([]observability.PIDSample, error) {
	result := make([]observability.PIDSample, 0, len(s.samples))
	for _, sample := range s.samples {
		if sample.SandboxID == sandboxID {
			result = append(result, sample)
		}
	}
	return result, nil
}
func (*pidHistoryStore) LatestSandboxPIDSample(context.Context, string) (observability.PIDSample, bool, error) {
	return observability.PIDSample{}, false, nil
}

func TestPIDHistoryEndpointIsOwnerScopedAndBounded(t *testing.T) {
	now := time.Now().UTC()
	store := &pidHistoryStore{samples: []observability.PIDSample{{SandboxID: "sandbox", ContainerID: "container", RuntimeIncarnation: "runtime", ObservedAt: now, PIDsCurrent: 146, PIDsUnlimited: true}}}
	history, err := observability.NewPIDHistory(t.Context(), store, "installation", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer history.Close()
	sessions, err := session.NewService(&pidHistorySessionRepository{record: session.Record{ID: "sandbox", OwnerID: "owner", Status: session.StateReady}}, &unusedSandboxRuntime{}, unusedProvisioner{}, unavailableVersionResolver{})
	if err != nil {
		t.Fatal(err)
	}
	api := pidHistoryAPI{history: history, sessions: sessionAPI{service: sessions}}
	request := httptest.NewRequest(http.MethodGet, "/v1/sessions/sandbox/metrics/pids?window=3h", nil)
	request.SetPathValue("id", "sandbox")
	response := httptest.NewRecorder()
	api.list(response, request, "owner")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"pids_current":146`) || strings.Contains(response.Body.String(), "installation") {
		t.Fatalf("history response = %d %s", response.Code, response.Body.String())
	}

	request = httptest.NewRequest(http.MethodGet, "/v1/sessions/sandbox/metrics/pids?window=24h", nil)
	request.SetPathValue("id", "sandbox")
	response = httptest.NewRecorder()
	api.list(response, request, "owner")
	if response.Code != http.StatusBadRequest {
		t.Fatalf("invalid window response = %d %s", response.Code, response.Body.String())
	}

	request = httptest.NewRequest(http.MethodGet, "/v1/sessions/sandbox/metrics/pids", nil)
	request.SetPathValue("id", "sandbox")
	response = httptest.NewRecorder()
	api.list(response, request, "other-owner")
	if response.Code != http.StatusNotFound {
		t.Fatalf("foreign owner response = %d %s", response.Code, response.Body.String())
	}
}
