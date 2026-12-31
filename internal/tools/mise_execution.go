package tools

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// LocalMiseCommand gives each invocation a clean config root. The binary is
// installation-owned and pinned by the worker image; no project hooks or
// ~/.tool-versions from the worker host are considered.
type LocalMiseCommand struct {
	Binary     string
	SearchPath string // Explicitly replaceable by isolated executor tests.
	CacheRoot  string // Optional executable filesystem root for private per-command caches.
}

func (m LocalMiseCommand) Run(ctx context.Context, args []string) ([]byte, error) {
	stage, backend := miseOperation(args)
	return m.RunMise(ctx, stage, backend, args)
}

func (m LocalMiseCommand) RunMise(ctx context.Context, stage, backend string, args []string) ([]byte, error) {
	searchPath := m.searchPath()
	if backend == "core:python" && (stage == "versions" || stage == "latest") {
		if !miseExecutableOnPath("bash", searchPath) {
			return nil, &MiseCommandError{Stage: stage, Backend: backend, Kind: miseFailureDependency, Dependency: "bash", Err: os.ErrNotExist}
		}
	}
	output, _, err := m.run(ctx, miseInvocation{Stage: stage, Backend: backend, Arguments: args})
	return output, err
}

func (m LocalMiseCommand) searchPath() string {
	if m.SearchPath != "" {
		return m.SearchPath
	}
	return "/usr/local/bin:/usr/bin:/bin"
}

func miseExecutableOnPath(name, searchPath string) bool {
	for _, directory := range filepath.SplitList(searchPath) {
		if directory == "" {
			continue
		}
		info, err := os.Stat(filepath.Join(directory, name))
		if err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return true
		}
	}
	return false
}

func miseOperation(args []string) (stage, backend string) {
	if len(args) == 0 {
		return "command", ""
	}
	switch args[0] {
	case "registry":
		return "registry", ""
	case "ls-remote":
		for _, arg := range args[1:] {
			if strings.Contains(arg, ":") {
				return "versions", arg
			}
		}
		return "versions", ""
	case "latest":
		if len(args) > 1 {
			return "latest", args[1]
		}
		return "latest", ""
	case "lock":
		return "lock", ""
	default:
		return args[0], ""
	}
}

// run returns stdout, or for a configured invocation the lock bundle it
// wrote, with mise's stderr when the invocation asked for diagnostics.
func (m LocalMiseCommand) run(ctx context.Context, invocation miseInvocation) ([]byte, MiseLockBundle, error) {
	if !filepath.IsAbs(m.Binary) {
		return nil, MiseLockBundle{}, invocation.launchFailure(errors.New("mise binary path is not absolute"), "mise")
	}
	workspace, err := invocation.workspace(m.CacheRoot)
	if err != nil {
		return nil, MiseLockBundle{}, err
	}
	defer workspace.cleanup()
	output, stderr, err := invocation.execute(ctx, m, workspace)
	if err != nil {
		return nil, MiseLockBundle{}, err
	}
	if invocation.Config == nil {
		return output, MiseLockBundle{}, nil
	}
	bundle, err := workspace.frozenResult(invocation)
	if invocation.Diagnostics {
		bundle.Diagnostics = stderr
	}
	return nil, bundle, err
}

type boundedMiseOutput struct {
	mu sync.Mutex
	bytes.Buffer
	overflow bool
	limit    int
}

func (b *boundedMiseOutput) Write(value []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	limit := b.limit
	if limit <= 0 {
		limit = 16 << 20
	}
	remaining := limit - b.Len()
	if remaining <= 0 {
		b.overflow = true
		return len(value), nil
	}
	if len(value) > remaining {
		b.overflow = true
		_, _ = b.Buffer.Write(value[:remaining])
		return len(value), nil
	}
	return b.Buffer.Write(value)
}

func (b *boundedMiseOutput) snapshot() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.Buffer.Bytes()...)
}
