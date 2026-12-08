//go:build linux

package supervisor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/processpolicy"
	"github.com/koltsovdev/pandbox/internal/runtimewire"
)

const (
	ProcessSpecVersion = 1
	ProcessProfileV1   = "sandbox-user-v1"
	processSpecTimeout = 10 * time.Second
)

var environmentName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type ProcessSpec struct {
	Version              int      `json:"version"`
	ProfileID            string   `json:"profile_id"`
	ProfileDigest        string   `json:"profile_digest"`
	Mode                 Mode     `json:"mode"`
	ResourceID           string   `json:"resource_id"`
	OperationFingerprint string   `json:"operation_fingerprint"`
	Argv                 []string `json:"argv"`
	Cwd                  string   `json:"cwd"`
	Environment          []string `json:"environment"`
	UID                  uint32   `json:"uid"`
	GID                  uint32   `json:"gid"`
	Groups               []uint32 `json:"groups"`
	Digest               string   `json:"digest"`
	raw                  []byte
}

func WriteProcessSpec(writer io.Writer, spec ProcessSpec) error {
	contents, err := spec.MarshalJSON()
	if err != nil {
		return fmt.Errorf("encode process specification: %w", err)
	}
	if len(contents) == 0 || len(contents) > runtimewire.MaxFrameBytes {
		return errors.New("process specification frame exceeds limit")
	}
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(contents)))
	if _, err := writer.Write(header[:]); err != nil {
		return err
	}
	_, err = writer.Write(contents)
	return err
}

type processSpecJSON ProcessSpec

// UnmarshalJSON retains the producer's exact bytes. ProcessSpec identity is a
// wire-level guarantee; re-encoding with another language's JSON serializer
// is not a valid way to reconstruct those bytes.
func (s *ProcessSpec) UnmarshalJSON(contents []byte) error {
	var decoded processSpecJSON
	if err := json.Unmarshal(contents, &decoded); err != nil {
		return err
	}
	*s = ProcessSpec(decoded)
	s.raw = bytes.Clone(contents)
	return nil
}

func (s ProcessSpec) MarshalJSON() ([]byte, error) {
	if len(s.raw) > 0 {
		return bytes.Clone(s.raw), nil
	}
	return json.Marshal(processSpecJSON(s))
}

func ReadProcessSpec(socketPath string, mode Mode, resourceID string) (ProcessSpec, error) {
	return ReadProcessSpecContext(context.Background(), socketPath, mode, resourceID)
}
func ReadProcessSpecContext(parent context.Context, socketPath string, mode Mode, resourceID string) (ProcessSpec, error) {
	ctx, cancel := context.WithTimeout(parent, processSpecTimeout)
	defer cancel()
	if !filepath.IsAbs(socketPath) {
		return ProcessSpec{}, errors.New("absolute process spec socket is required")
	}
	connection, err := (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
	if err != nil {
		return ProcessSpec{}, fmt.Errorf("connect process spec channel: %w", err)
	}
	defer connection.Close()
	deadline, _ := ctx.Deadline()
	_ = connection.SetDeadline(deadline)
	var spec ProcessSpec
	if err := runtimewire.ReadFrame(connection, &spec); err != nil {
		return ProcessSpec{}, fmt.Errorf("read process spec: %w", err)
	}
	if err := spec.Validate(mode, resourceID); err != nil {
		return ProcessSpec{}, err
	}
	if _, err := connection.Write([]byte("accepted\n")); err != nil {
		return ProcessSpec{}, fmt.Errorf("acknowledge process spec: %w", err)
	}
	return spec, nil
}

func (s ProcessSpec) Validate(mode Mode, resourceID string) error {
	if s.Version != ProcessSpecVersion || s.ProfileID != ProcessProfileV1 ||
		!validDigest(s.ProfileDigest) || s.Mode != mode || s.ResourceID != resourceID ||
		!validDigest(s.OperationFingerprint) || s.UID != 1000 || s.GID != 1000 || len(s.Groups) != 0 {
		return errors.New("process specification identity is invalid")
	}
	if len(s.Argv) == 0 || len(s.Argv) > 256 || !filepath.IsAbs(s.Cwd) || len(s.Environment) > 256 {
		return errors.New("process specification payload is invalid")
	}
	for index, value := range s.Argv {
		if (index == 0 && value == "") || strings.ContainsRune(value, 0) {
			return errors.New("process specification argv is invalid")
		}
	}
	seen := make(map[string]bool, len(s.Environment))
	totalEnvironmentBytes := 0
	for _, entry := range s.Environment {
		name, value, ok := strings.Cut(entry, "=")
		totalEnvironmentBytes += len(entry)
		trustedRuntimeEnvironment := processpolicy.Allows(name, string(s.Mode))
		if strings.HasPrefix(name, "PANDBOX_") && !trustedRuntimeEnvironment {
			if environmentName.MatchString(name) && len(name) <= 128 {
				return fmt.Errorf("process specification reserved environment is not allowed: %s", name)
			}
			return errors.New("process specification environment name is invalid")
		}
		if !ok || !environmentName.MatchString(name) || (strings.HasPrefix(name, "PANDBOX_") && !trustedRuntimeEnvironment) ||
			strings.ContainsRune(value, 0) || seen[name] || len(entry) > 4096 || totalEnvironmentBytes > 64<<10 {
			return errors.New("process specification environment is invalid")
		}
		seen[name] = true
	}
	if !seen["HOME"] || !seen["USER"] || !seen["LOGNAME"] || !seen["SHELL"] || !seen["PATH"] || !seen["XDG_CONFIG_HOME"] {
		return errors.New("process specification environment is incomplete")
	}
	digest, err := s.computedDigest()
	if err != nil || digest != s.Digest {
		return errors.New("process specification digest mismatch")
	}
	return nil
}

func (s ProcessSpec) computedDigest() (string, error) {
	if len(s.raw) > 0 {
		const marker = `,"digest":"`
		start := bytes.LastIndex(s.raw, []byte(marker))
		if start < 0 {
			return "", errors.New("process specification digest field is missing")
		}
		valueStart := start + len(marker)
		valueEnd := bytes.IndexByte(s.raw[valueStart:], '"')
		if valueEnd < 0 {
			return "", errors.New("process specification digest field is invalid")
		}
		valueEnd += valueStart
		if valueEnd+2 != len(s.raw) || s.raw[valueEnd+1] != '}' {
			return "", errors.New("process specification digest must be the final field")
		}
		contents := make([]byte, 0, len(s.raw)-(valueEnd-valueStart))
		contents = append(contents, s.raw[:valueStart]...)
		contents = append(contents, s.raw[valueEnd:]...)
		digest := sha256.Sum256(contents)
		return hex.EncodeToString(digest[:]), nil
	}
	s.Digest = ""
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(s); err != nil {
		return "", err
	}
	contents := bytes.TrimSuffix(encoded.Bytes(), []byte{'\n'})
	digest := sha256.Sum256(contents)
	return hex.EncodeToString(digest[:]), nil
}

func validDigest(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}
