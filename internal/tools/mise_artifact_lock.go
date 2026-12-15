package tools

import (
	"encoding/hex"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/koltsovdev/pandbox/internal/environment"
)

// validateMisePythonArtifactLock accepts only a lock that records the
// verified archive for the platform. diagnostics is mise's debug log of the
// lock, which tells why a platform has no entry: a source that did not
// answer is a wait, a platform mise found nothing to lock for has no build,
// and anything else, including output it does not recognize, is the
// selection's own failure.
func validateMisePythonArtifactLock(lock []byte, selection environment.Tool, platform string, diagnostics []byte) error {
	issue, err := miseArtifactLockIssue(lock, "python", selection, platform)
	if err != nil {
		return err
	}
	if issue == "" {
		return nil
	}
	failure := &MiseCommandError{Stage: "lock", Backend: selection.Backend, Kind: miseFailureUnsupported, Version: selection.Version, TargetPlatform: platform, LockIssue: issue, Err: errors.New("no verified Python artifact was recorded")}
	key, _ := misePlatformKey(platform)
	reason, skipped := misePythonLockSkip(diagnostics, key)
	switch {
	case skipped:
		if status, unavailable := miseSourceUnavailable(reason); unavailable {
			failure.Kind, failure.HTTPStatus, failure.Transient, failure.Source = miseFailureUpstream, status, true, miseBackendSource(selection.Backend)
			failure.Err = errors.New("mise could not reach the Python release or its GitHub attestation")
		}
	case (issue == "selection_missing" || issue == "platform_missing") && misePythonLockedNothing(diagnostics, selection.Version, key):
		failure.Kind, failure.Err = miseFailureNoBuild, errors.New("mise found no Python build for the platform")
	}
	return failure
}

// mise 2026.9.16 (miseInstallerVersion) skips a platform it cannot resolve,
// exits 0 and says why only in its debug log: "failed to resolve python for
// linux-arm64: <reason>". The GitHub attestation lookup reports "API error:
// GitHub API returned 403 Forbidden: ..." when the anonymous rate limit is
// spent, and "HTTP error: error sending request ..." when GitHub cannot be
// reached. Both runs end with the lock line "lock python@3.15.2 linux-arm64"
// and "0 platform entries"; a Python with no build for the platform shows
// only those two lines, and names python@3.15.2 nowhere else.
var miseGitHubAPIStatus = regexp.MustCompile(`GitHub API returned ([1-5][0-9]{2})\b`)

// misePythonLockSkip returns the reason mise logged for skipping the
// platform with this mise key.
func misePythonLockSkip(diagnostics []byte, key string) (reason string, skipped bool) {
	if key == "" {
		return "", false
	}
	for line := range strings.Lines(string(diagnostics)) {
		if _, reason, found := strings.Cut(line, "failed to resolve python for "+key+": "); found {
			return reason, true
		}
	}
	return "", false
}

// misePythonLockedNothing is the positive sign that a Python has no build for
// the platform: mise's lock line for this version and platform key is
// followed by "0 platform entries", and no other line names the version, as
// every failed lookup or download does. Any other output is not this sign.
func misePythonLockedNothing(diagnostics []byte, version, key string) bool {
	selection := "python@" + version
	lines := slices.Collect(strings.Lines(string(diagnostics)))
	locked := false
	for i, line := range lines {
		fields := strings.Fields(line)
		switch {
		case slices.Equal(fields, []string{"INFO", "lock", selection, key}):
			locked = i+1 < len(lines) && miseLockedNoEntries(lines[i+1])
		case strings.Contains(line, selection):
			return false
		}
	}
	return locked
}

func miseLockedNoEntries(line string) bool {
	fields := strings.Fields(line)
	if len(fields) > 2 && fields[2] == "✓" {
		fields = slices.Delete(fields, 2, 3)
	}
	return slices.Equal(fields, []string{"INFO", "lock", "0", "platform", "entries"})
}

// miseSourceUnavailable reports whether a skip reason says a source did not
// answer: a rate limit (403, 429), a server error or a failed connection. A
// failed or absent attestation is not a wait.
func miseSourceUnavailable(reason string) (status int, unavailable bool) {
	status = miseHTTPCode([]byte(reason))
	if match := miseGitHubAPIStatus.FindStringSubmatch(reason); match != nil {
		status, _ = strconv.Atoi(match[1])
	}
	if status == 403 || retryableMiseHTTP(status) {
		return status, true
	}
	return 0, miseNetworkFailure(reason)
}

func validateMiseGitHubCLIArtifactLock(lock []byte, selection environment.Tool, platform string) error {
	issue, err := miseArtifactLockIssue(lock, `"aqua:cli/cli"`, selection, platform)
	if err != nil {
		return err
	}
	if issue != "" {
		return invalidMiseResponse("lock", selection.Backend, errors.New("no verified GitHub CLI archive was recorded for the target platform"))
	}
	return nil
}

// miseArtifactLockIssue returns a fixed code for the first unusable field.
func miseArtifactLockIssue(lock []byte, table string, selection environment.Tool, platform string) (string, error) {
	platformKey, ok := misePlatformKey(platform)
	if !ok {
		return "", errors.New("unsupported mise lock platform")
	}
	entry, found := miseArtifactLockEntry(string(lock), table, selection)
	if !found {
		return "selection_missing", nil
	}
	return misePlatformArtifactIssue(entry, table, platformKey), nil
}

// Select only the exact frozen version/backend before inspecting its platform.
func miseArtifactLockEntry(lock, table string, selection environment.Tool) (string, bool) {
	marker := "[[tools." + table + "]]"
	for remainder := lock; remainder != ""; {
		index := strings.Index(remainder, marker)
		if index < 0 {
			break
		}
		entry := remainder[index+len(marker):]
		remainder = ""
		if end := strings.Index(entry, "\n[[tools."); end >= 0 {
			entry, remainder = entry[:end], entry[end+1:]
		}
		version, hasVersion := miseLockString(entry, "version")
		backend, hasBackend := miseLockString(entry, "backend")
		if hasVersion && hasBackend && version == selection.Version && backend == selection.Backend {
			return entry, true
		}
	}
	return "", false
}

func misePlatformArtifactIssue(entry, table, platformKey string) string {
	platformTable := `[tools.` + table + `."platforms.` + platformKey + `"]`
	index := strings.Index(entry, platformTable)
	if index < 0 {
		return "platform_missing"
	}
	artifact := entry[index+len(platformTable):]
	if nextTable := strings.Index(artifact, "\n["); nextTable >= 0 {
		artifact = artifact[:nextTable]
	}
	source, hasURL := miseLockString(artifact, "url")
	if !hasURL || source == "" {
		return "url_missing"
	}
	download, err := url.Parse(source)
	if err != nil || download.Scheme != "https" || download.Hostname() == "" {
		return "url_invalid"
	}
	checksum, hasChecksum := miseLockString(artifact, "checksum")
	if !hasChecksum || checksum == "" {
		return "checksum_missing"
	}
	digest, hasSHA256 := strings.CutPrefix(checksum, "sha256:")
	if _, err := hex.DecodeString(digest); !hasSHA256 || len(digest) != 64 || err != nil {
		return "checksum_invalid"
	}
	return ""
}

func miseLockString(block, key string) (string, bool) {
	pattern := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(key) + ` = "([^"\r\n]*)"$`)
	match := pattern.FindStringSubmatch(block)
	if len(match) != 2 {
		return "", false
	}
	return match[1], true
}
