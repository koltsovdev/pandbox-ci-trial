// Package diagnostics carries metadata only; it cannot carry process output,
// credentials, environment or arbitrary exception messages.
package diagnostics

import (
	"log/slog"
	"path"
	"regexp"
	"strings"
)

var identifier = regexp.MustCompile(`^[A-Za-z0-9_.:@/-]{1,128}$`)

func ID(s string) string {
	if identifier.MatchString(s) {
		return s
	}
	return ""
}
func ManagedPath(s string) string {
	// Node reports this trusted executable as a PATH lookup name, not a resolved
	// filesystem path. Retain it without admitting arbitrary relative paths.
	if s == "script" {
		return s
	}
	if len(s) > 512 || strings.ContainsAny(s, "\x00\r\n") {
		return ""
	}
	s = path.Clean(s)
	for _, root := range []string{"/opt/pandbox", "/bundle", "/tmp/pandbox", "/tmp/.pandbox-codex", "/run/pandbox", "/var/lib/pandbox", "/usr/bin", "/bin", "/workspace/.pandbox"} {
		if s == root || strings.HasPrefix(s, root+"/") || ((root == "/tmp/pandbox" || root == "/tmp/.pandbox-codex") && strings.HasPrefix(s, root+"-")) {
			return s
		}
	}
	return "redacted"
}

type FileMetadata struct {
	Path          string `json:"path"`
	UID           *int   `json:"uid,omitempty"`
	GID           *int   `json:"gid,omitempty"`
	Mode          string `json:"mode,omitempty"`
	Kind          string `json:"kind,omitempty"`
	SymlinkTarget string `json:"symlink_target,omitempty"`
	StatError     string `json:"stat_error,omitempty"`
}
type Failure struct {
	PayloadStarted      *bool          `json:"payload_started,omitempty"`
	EnvironmentName     string         `json:"environment_name,omitempty"`
	Stage               string         `json:"stage,omitempty"`
	ErrorCode           string         `json:"error_code,omitempty"`
	Errno               *int           `json:"errno,omitempty"`
	Syscall             string         `json:"syscall,omitempty"`
	Path                string         `json:"path,omitempty"`
	CWD                 string         `json:"cwd,omitempty"`
	UID                 *int           `json:"uid,omitempty"`
	EUID                *int           `json:"euid,omitempty"`
	GID                 *int           `json:"gid,omitempty"`
	EGID                *int           `json:"egid,omitempty"`
	RequestedUID        *int           `json:"requested_uid,omitempty"`
	RequestedGID        *int           `json:"requested_gid,omitempty"`
	Files               []FileMetadata `json:"files,omitempty"`
	MetadataUnavailable bool           `json:"metadata_unavailable,omitempty"`
	MountFlags          string         `json:"mount_flags,omitempty"`
	ExitCode            *int           `json:"exit_code,omitempty"`
	Signal              string         `json:"signal,omitempty"`
	TimedOut            bool           `json:"timed_out,omitempty"`
}

func (f *Failure) Attrs() []slog.Attr {
	if f == nil {
		return nil
	}
	a := []slog.Attr{slog.String("stage", ID(f.Stage)), slog.String("error_code", ID(f.ErrorCode)), slog.String("syscall", ID(f.Syscall)), slog.Bool("metadata_unavailable", f.MetadataUnavailable), slog.String("mount_flags", "unknown"), slog.Bool("timed_out", f.TimedOut)}
	if f.PayloadStarted != nil {
		a = append(a, slog.Bool("payload_started", *f.PayloadStarted))
	}
	if strings.HasPrefix(f.EnvironmentName, "PANDBOX_") && ID(f.EnvironmentName) != "" {
		a = append(a, slog.String("environment_name", f.EnvironmentName))
	}
	if f.Path != "" {
		a = append(a, slog.String("path", ManagedPath(f.Path)))
	}
	if f.CWD != "" {
		a = append(a, slog.String("cwd", ManagedPath(f.CWD)))
	}
	for k, v := range map[string]*int{"errno": f.Errno, "uid": f.UID, "euid": f.EUID, "gid": f.GID, "egid": f.EGID, "requested_uid": f.RequestedUID, "requested_gid": f.RequestedGID, "exit_code": f.ExitCode} {
		if v != nil {
			a = append(a, slog.Int(k, *v))
		}
	}
	if f.Signal != "" {
		a = append(a, slog.String("signal", ID(f.Signal)))
	}
	for i, m := range f.Files {
		if i >= 4 {
			break
		}
		attrs := []slog.Attr{slog.String("path", ManagedPath(m.Path)), slog.String("kind", ID(m.Kind)), slog.String("mode", ID(m.Mode)), slog.String("stat_error", ID(m.StatError))}
		if m.UID != nil {
			attrs = append(attrs, slog.Int("uid", *m.UID))
		}
		if m.GID != nil {
			attrs = append(attrs, slog.Int("gid", *m.GID))
		}
		if m.SymlinkTarget != "" {
			attrs = append(attrs, slog.String("symlink_target", ManagedPath(m.SymlinkTarget)))
		}
		a = append(a, slog.Attr{Key: []string{"target", "parent_1", "parent_2", "parent_3"}[i], Value: slog.GroupValue(attrs...)})
	}
	return a
}
