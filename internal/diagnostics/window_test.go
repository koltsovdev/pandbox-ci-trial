package diagnostics

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

func TestDiagnosticWindowBoundsAndPeriodicConfirmations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var window Window
		if emit, _, _ := window.Allow("owner", "connected"); !emit {
			t.Fatal("first observation missing")
		}
		for range 10 {
			if emit, _, _ := window.Allow("owner", "connected"); emit {
				t.Fatal("unchanged cycle logged")
			}
		}
		time.Sleep(31 * time.Second)
		if emit, count, _ := window.Allow("owner", "connected"); !emit || count != 10 {
			t.Fatal("periodic summary lost")
		}
		if emit, _, previous := window.Allow("owner", "unavailable"); !emit || previous != "connected" {
			t.Fatal("transition hidden")
		}
		for i := range 150 {
			window.Allow(fmt.Sprint(i), "state")
		}
		if len(window.entries) > 128 {
			t.Fatal("unbounded diagnostic state")
		}
	})
}

func TestDiagnosticWindowConfiguredCatalogPolicy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		window := Window{QuietPeriod: 10 * time.Minute, MaxKeys: 2}
		window.Allow("python", "generation:1/failure")
		time.Sleep(time.Minute)
		if emit, _, _ := window.Allow("python", "generation:1/failure"); emit {
			t.Fatal("default background interval replaced the catalog policy")
		}
		time.Sleep(9 * time.Minute)
		if emit, count, _ := window.Allow("python", "generation:1/failure"); !emit || count != 1 {
			t.Fatal("catalog confirmation lost suppressed observations")
		}
		window.Allow("go", "failure")
		window.Allow("node", "failure")
		if len(window.entries) != 2 {
			t.Fatal("configured key bound exceeded")
		}
	})
}
