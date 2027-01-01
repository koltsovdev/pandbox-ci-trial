package httpapi

import (
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// A device may use exactly the routes api/openapi.yaml describes with
// mobileBearer.
func TestMobileOpenRoutesMatchTheContract(t *testing.T) {
	data, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Paths map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	described := map[string]bool{}
	for path, item := range document.Paths {
		for method, node := range item {
			if !slices.Contains([]string{"get", "put", "post", "patch", "delete", "head", "options"}, method) {
				continue // the parameters or the text of the path
			}
			var operation struct {
				Security []map[string][]string `yaml:"security"`
			}
			if err := node.Decode(&operation); err != nil {
				t.Fatalf("%s %s: %v", method, path, err)
			}
			for _, credential := range operation.Security {
				if _, ok := credential["mobileBearer"]; ok {
					described[strings.ToUpper(method)+" "+path] = true
				}
			}
		}
	}
	open := map[string]bool{}
	for pattern, access := range mobileRoutePolicy {
		if access == mobileOpen {
			open[pattern] = true
		}
	}
	if maps.Equal(open, described) {
		return
	}
	for _, pattern := range slices.Sorted(maps.Keys(open)) {
		if !described[pattern] {
			t.Errorf("%s is open to a device, and api/openapi.yaml has no mobileBearer for it", pattern)
		}
	}
	for _, pattern := range slices.Sorted(maps.Keys(described)) {
		if !open[pattern] {
			t.Errorf("api/openapi.yaml has mobileBearer for %s, which is closed to a device", pattern)
		}
	}
}
