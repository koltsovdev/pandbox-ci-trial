package mobileview

import (
	"testing"

	"github.com/koltsovdev/pandbox/internal/environment"
)

const (
	readyBuild  = "1111aaaa2222bbbb"
	targetBuild = "3333cccc4444dddd"
)

// updatingProfile runs on one build while another with the same components
// is being prepared.
func updatingProfile() environment.Profile {
	build := func(fingerprint string) *environment.Resolution {
		return &environment.Resolution{EnvironmentFingerprint: fingerprint, Tools: []environment.Tool{{ID: "go", Version: "1.26.1"}},
			Services: []environment.Service{{ID: "mongo", Version: "8.0.4"}}, Browser: &environment.BrowserChoice{ID: "chromium", Version: "140"}}
	}
	return environment.Profile{ID: "p", Status: "ready", Ready: build(readyBuild), Desired: build(targetBuild),
		Preparation: &environment.Preparation{Identity: "prep", State: "running", Stage: "building", DesiredFingerprint: targetBuild}}
}

func TestPreparationNamesItsBuilds(t *testing.T) {
	for name, tc := range map[string]struct {
		change     func(*environment.Profile)
		target     string
		rebuilding bool
	}{
		"same components":                 {func(*environment.Profile) {}, "3333cccc", true},
		"absent mongo mode is standalone": {func(p *environment.Profile) { p.Desired.Services[0].MongoMode = "standalone" }, "3333cccc", true},
		"another mongo mode":              {func(p *environment.Profile) { p.Desired.Services[0].MongoMode = "replica_set" }, "3333cccc", false},
		"new version":                     {func(p *environment.Profile) { p.Desired.Tools[0].Version = "1.26.2" }, "3333cccc", false},
		"removed component":               {func(p *environment.Profile) { p.Desired.Browser = nil }, "3333cccc", false},
		"edited profile":                  {func(p *environment.Profile) { p.Candidate = &environment.Candidate{State: "verifying"} }, "3333cccc", false},
		"unread target":                   {func(p *environment.Profile) { p.Desired.EnvironmentFingerprint = "5555" }, "3333cccc", false},
		"no ready build":                  {func(p *environment.Profile) { p.Ready, p.Status = nil, "preparing" }, "3333cccc", false},
		"unresolved target":               {func(p *environment.Profile) { p.Preparation.DesiredFingerprint, p.Desired = "", nil }, "", false},
		"ready target":                    {func(p *environment.Profile) { p.Preparation.DesiredFingerprint = readyBuild }, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			profile := updatingProfile()
			tc.change(&profile)
			view, card := FromProfile(profile), NewProfileCard(profile)
			if view.Preparation.TargetBuild != tc.target || card.Preparation.TargetBuild != tc.target || view.Preparation.Rebuilding != tc.rebuilding {
				t.Fatalf("preparation = %+v, card = %+v", view.Preparation, card.Preparation)
			}
		})
	}
	view := FromProfile(updatingProfile())
	if view.Ready.Build != "1111aaaa" || view.Desired.Build != "3333cccc" {
		t.Fatalf("builds = %q, %q", view.Ready.Build, view.Desired.Build)
	}
}

func TestPreparationReasonsHaveGroups(t *testing.T) {
	for code, want := range map[string]string{
		// The codes for which the browser offers another version.
		"invalid_metadata": "version", "unsupported_platform": "version", "catalog_incomplete": "version", "upstream_denied": "version",
		"service_identity_incomplete": "version", "invalid_version_selector": "version",
		"unit_freeze_unsupported": "version", "upstream_timeout": "provider", "deadline": "provider", "unit_probe_failed": "check", "worker_unavailable": "server",
		"platform_unsupported": "server", "catalog_target_limit": "server", "unit_probe_state_unavailable": "server", "default_pins_invalid": "server",
		"profile_preparation_failed": "", "canceled": "", "upstream_something_new": "", "": "",
	} {
		profile := updatingProfile()
		profile.Preparation.ReasonCode = code
		if got := FromProfile(profile).Preparation.ReasonGroup; got != want {
			t.Errorf("%q is %q, want %q", code, got, want)
		}
	}
}
