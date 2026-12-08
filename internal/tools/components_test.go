package tools

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestComponentSearchRanksEntireRegistryBeforePaging(t *testing.T) {
	entries := []MiseRegistryEntry{}
	for i := 0; i < 100; i++ {
		entries = append(entries, MiseRegistryEntry{ID: strings.Repeat("x", i+1) + "go", Description: "uncommon helper"})
	}
	entries = append(entries, MiseRegistryEntry{ID: "go"}, MiseRegistryEntry{ID: "psql"})
	service := &Service{now: time.Now, repository: &demandCatalogFixture{registry: MiseRegistryState{Entries: entries}}}
	for _, query := range []string{"go", "golang", " Go "} {
		t.Run(query, func(t *testing.T) {
			result, err := service.SearchComponents(context.Background(), query, 1, 1)
			if err != nil || len(result.Components) != 1 || result.Components[0].ID != "go" || result.Components[0].Kind != "tools" {
				t.Fatalf("first result = %+v, %v", result, err)
			}
		})
	}
	result, err := service.SearchComponents(context.Background(), "postgres", 1, 20)
	if err != nil || len(result.Components) != 2 || result.Components[0].Kind != "services" || result.Components[1].Name != "psql" {
		t.Fatalf("server/client = %+v, %v", result, err)
	}
	result, err = service.SearchComponents(context.Background(), "chromium", 1, 20)
	if err != nil || len(result.Components) != 1 || result.Components[0].Kind != "browser" {
		t.Fatalf("browser = %+v, %v", result, err)
	}
	result, err = service.SearchComponents(context.Background(), "", 1, 100)
	if err != nil || len(result.Components) != 5 {
		t.Fatalf("suggested = %+v, %v", result, err)
	}
}
func TestComponentVersionsNormalizeBranchWithoutInventingVersions(t *testing.T) {
	input := []MiseVersion{{Version: "1.16.15"}, {Version: "1.6.3"}, {Version: "1.6"}, {Version: "1.6.4"}, {Version: "1.10.8"}, {Version: "1.9.7"}, {Version: "1.26rc1"}, {Version: "1.26.2"}, {Version: "1.6.4"}}
	service := &Service{now: time.Now, repository: &demandCatalogFixture{versions: map[string]testVersionSnapshot{"go": {Versions: input, Latest: "1.26.2"}}}}
	for _, query := range []string{"go1.6", "Go 1.6", "golang: v1.6", "v1.6", "1.6"} {
		t.Run(query, func(t *testing.T) {
			result, err := service.SearchComponentVersions(context.Background(), "tools", "go", query, 1, 20)
			want := []MiseVersion{{Version: "1.6"}, {Version: "1.6.4"}, {Version: "1.6.3"}}
			if err != nil || !reflect.DeepEqual(result.Versions, want) {
				t.Fatalf("got %+v, %v", result, err)
			}
		})
	}
	result, _ := service.SearchComponentVersions(context.Background(), "tools", "go", "", 1, 3)
	if result.Versions[0].Version != "1.26.2" || result.Versions[1].Version != "1.16.15" || result.Versions[2].Version != "1.10.8" || result.NextPage == nil {
		t.Fatalf("numeric ranking = %+v", result)
	}
	result, _ = service.SearchComponentVersions(context.Background(), "tools", "go", "0.1.6.0", 1, 20)
	if len(result.Versions) != 0 {
		t.Fatalf("invented match: %+v", result)
	}
	if _, err := service.SearchComponentVersions(context.Background(), "services", "unknown", "", 1, 20); !errors.Is(err, ErrComponentUnsupported) {
		t.Fatal(err)
	}
}
func TestUpstreamVersionPrefixesAndExclusionsRemainExact(t *testing.T) {
	service := &Service{now: time.Now, repository: &demandCatalogFixture{registry: MiseRegistryState{Entries: []MiseRegistryEntry{{ID: "go"}}}, versions: map[string]testVersionSnapshot{"go": {Versions: []MiseVersion{{Version: "v1.6"}, {Version: "v1.6.4"}, {Version: "v1.16.15"}}, Latest: "v1.6.4"}}}}
	result, err := service.SearchComponentVersions(context.Background(), "tools", "go", "Go v1.6", 1, 20)
	if err != nil || !reflect.DeepEqual(result.Versions, []MiseVersion{{Version: "v1.6"}, {Version: "v1.6.4"}}) {
		t.Fatalf("unchanged upstream versions = %+v,%v", result, err)
	}
	found, err := service.SearchComponents(context.Background(), "go", 1, 20, "tools:go")
	if err != nil || len(found.Components) != 1 || found.Total != 1 || found.Components[0].Kind != "services" || found.Components[0].ID != "mongo" {
		t.Fatalf("excluded component = %+v,%v", found, err)
	}
}
