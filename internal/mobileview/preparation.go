package mobileview

import (
	"maps"

	"github.com/koltsovdev/pandbox/internal/environment"
)

// buildDigits is how much of a build's fingerprint a user is shown.
const buildDigits = 8

func buildNumber(fingerprint string) string {
	return fingerprint[:min(len(fingerprint), buildDigits)]
}

// targetFingerprint is the build being prepared; empty when it is the ready
// one or not known yet.
func targetFingerprint(profile environment.Profile) string {
	target := ""
	if profile.Desired != nil {
		target = profile.Desired.EnvironmentFingerprint
	}
	if p := profile.Preparation; p != nil && p.DesiredFingerprint != "" {
		target = p.DesiredFingerprint
	}
	if profile.Ready != nil && target == profile.Ready.EnvironmentFingerprint {
		return ""
	}
	return target
}

// rebuilding: another build replaces the ready one, and the user would find
// the same components in it. The browser client decides the same.
func rebuilding(profile environment.Profile) bool {
	target := targetFingerprint(profile)
	return target != "" && profile.Status == "ready" && profile.Ready != nil && profile.Candidate == nil &&
		profile.Desired != nil && profile.Desired.EnvironmentFingerprint == target &&
		maps.Equal(componentVersions(profile.Ready), componentVersions(profile.Desired))
}

func componentVersions(resolution *environment.Resolution) map[string]string {
	versions := map[string]string{}
	for _, tool := range resolution.Tools {
		versions["tools:"+tool.ID] = tool.Version
	}
	for _, service := range resolution.Services {
		mode := ""
		if service.ID == "mongo" && service.MongoMode != "standalone" {
			mode = service.MongoMode // absent is standalone
		}
		versions["services:"+service.ID] = service.Version + " " + mode
	}
	if browser := resolution.Browser; browser != nil {
		versions["browser:"+browser.ID] = browser.Version
	}
	return versions
}
