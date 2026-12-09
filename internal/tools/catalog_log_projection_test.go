package tools

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestCatalogLogProjectionPreservesPublicationFencesAndRedaction(t *testing.T) {
	for _, publication := range []string{"applied", "stale", "unknown"} {
		t.Run(publication, func(t *testing.T) {
			var output bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&output, nil)))
			defer slog.SetDefault(previous)
			now := time.Now()
			projection := catalogLogProjection{claim: ComponentCatalog{Key: ServiceConfig{}.ComponentKey("tools", "go"), Refresh: CatalogRefresh{Generation: 7, Fence: 11}}, chunk: CatalogChunk{Complete: true}, started: now, finished: now.Add(time.Second), revision: 9, publication: publication}
			projection.result()
			var failure error
			if publication == "unknown" {
				failure = errors.New("PRIVATE_CANARY")
			}
			projection.publish(failure, publication == "applied")
			var record map[string]any
			if err := json.Unmarshal(bytes.Split(output.Bytes(), []byte("\n"))[0], &record); err != nil {
				t.Fatal(err)
			}
			for key, want := range map[string]any{"publication_outcome": publication, "generation": float64(7), "fence": float64(11), "snapshot_revision": float64(9), "duration_ms": float64(1000)} {
				if record[key] != want {
					t.Fatalf("%s: %+v", key, record)
				}
			}
			if strings.Contains(output.String(), "PRIVATE_CANARY") {
				t.Fatal("raw publication error escaped")
			}
		})
	}
}
