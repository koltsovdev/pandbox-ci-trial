package tools

import (
	"encoding/hex"
	"errors"
	"net/url"
	"regexp"
	"strings"

	"github.com/koltsovdev/pandbox/internal/environment"
)

func validateMisePythonArtifactLock(lock []byte, selection environment.Tool, platform string) error {
	issue, err := miseArtifactLockIssue(lock, "python", selection, platform)
	if err != nil {
		return err
	}
	if issue != "" {
		return &MiseCommandError{Stage: "lock", Backend: selection.Backend, Kind: miseFailureUnsupported, Version: selection.Version, TargetPlatform: platform, LockIssue: issue, Err: errors.New("no verified Python artifact was recorded")}
	}
	return nil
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
	platformKey := ""
	switch platform {
	case "linux/amd64":
		platformKey = "linux-x64"
	case "linux/arm64":
		platformKey = "linux-arm64"
	default:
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
