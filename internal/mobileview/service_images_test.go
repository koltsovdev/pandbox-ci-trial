package mobileview

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
)

func imagesProfile() environment.Profile {
	at, next, code := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC), time.Date(2026, 12, 2, 12, 10, 0, 0, time.UTC), 1
	return environment.Profile{ID: "p1", Name: "Main", Revision: 3, Status: "ready", ServiceImages: []environment.ServiceImageStatus{
		{ID: "mongo", Version: "8.0.4", Image: "registry.example/" + secret, State: "waiting", ReasonCode: "service_registry_unavailable",
			Reason: secret, NextAttemptAt: &next, ObservedAt: &at,
			LastStart: &environment.ServiceStartMark{Outcome: "failed", Stage: "exited", ReasonCode: "service_exited", ExitCode: &code, At: &at}},
		{ID: "redis", Version: "8.2", Image: secret, State: "available", ObservedAt: &at},
	}}
}

func TestServiceImagesAreAnAllowlist(t *testing.T) {
	view := FromProfile(imagesProfile())
	if body := encoded(t, view); strings.Contains(body, secret) || strings.Contains(body, "registry.example") || strings.Contains(body, "observed_at") {
		t.Fatalf("a hidden field reached the view: %s", body)
	}
	mongo := view.ServiceImages[0]
	if got, want := keys(t, mongo), []string{"id", "last_start", "next_attempt_at", "reason_code", "state", "version"}; !slices.Equal(got, want) {
		t.Fatalf("fields = %q, want %q", got, want)
	}
	if got, want := keys(t, mongo.LastStart), []string{"at", "exit_code", "outcome", "reason_code", "stage"}; !slices.Equal(got, want) {
		t.Fatalf("last start = %q, want %q", got, want)
	}
	if got, want := keys(t, view.ServiceImages[1]), []string{"id", "state", "version"}; !slices.Equal(got, want) {
		t.Fatalf("an available image = %q, want %q", got, want)
	}
}

// The card's revision follows what the device reads in the profile and
// ignores what it does not.
func TestServiceImagesRevision(t *testing.T) {
	revision := func(change func(*environment.ServiceImageStatus)) string {
		profile := imagesProfile()
		change(&profile.ServiceImages[0])
		return NewProfileCard(profile).ServiceImagesRevision
	}
	before := revision(func(*environment.ServiceImageStatus) {})
	later := time.Date(2026, 12, 2, 13, 0, 0, 0, time.UTC)
	for name, change := range map[string]func(*environment.ServiceImageStatus){
		"version":      func(i *environment.ServiceImageStatus) { i.Version = "8.0.5" },
		"state":        func(i *environment.ServiceImageStatus) { i.State = "blocked" },
		"reason":       func(i *environment.ServiceImageStatus) { i.ReasonCode = "service_registry_rate_limited" },
		"next attempt": func(i *environment.ServiceImageStatus) { i.NextAttemptAt = &later },
		"last start":   func(i *environment.ServiceImageStatus) { i.LastStart.At = &later },
	} {
		if after := revision(change); after == before || after == "" {
			t.Errorf("%s did not change the revision %q", name, before)
		}
	}
	if after := revision(func(i *environment.ServiceImageStatus) {
		i.Image, i.Reason, i.ObservedAt = "other", "other", &later
	}); after != before || len(before) != 16 {
		t.Errorf("hidden fields changed the revision from %q to %q", before, after)
	}
	plain := imagesProfile()
	plain.ServiceImages = nil
	if body := encoded(t, NewProfileCard(plain)) + encoded(t, FromProfile(plain)); strings.Contains(body, "service_images") {
		t.Errorf("a profile without services = %s", body)
	}
}
