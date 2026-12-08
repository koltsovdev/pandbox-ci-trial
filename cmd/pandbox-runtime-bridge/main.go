//go:build linux

package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/koltsovdev/pandbox/internal/resourcegroup"
	"github.com/koltsovdev/pandbox/internal/runtimewire"
)

const (
	defaultIdentityPath = "/var/lib/pandbox-runtime/runtime.json"
	defaultSocketPath   = "/var/lib/pandbox-runtime/agent.sock"
	defaultReadyTimeout = 10 * time.Second
	retryInterval       = 50 * time.Millisecond
)

type identity struct {
	Credential string `json:"credential"`
}

var (
	errReadMissing  = errors.New("sandbox file is missing")
	errReadChanged  = errors.New("sandbox file is no longer a readable regular file within the workspace")
	errReadTooLarge = errors.New("sandbox file exceeds the size limit")
)

func main() {
	if err := runCommand(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		// The runtime agent uses these statuses to distinguish a confirmed
		// file change from failure to start or complete the trusted helper.
		switch {
		case errors.Is(err, errReadMissing):
			os.Exit(2)
		case errors.Is(err, errReadChanged):
			os.Exit(3)
		case errors.Is(err, errReadTooLarge):
			os.Exit(4)
		}
		os.Exit(1)
	}
}

// runCommand keeps privileged file operations inside a descriptor-scoped
// root. The manager never performs a second path lookup with chmod/chown after
// publishing user-controlled directory entries.
func runCommand(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 {
		return run(stdin, stdout)
	}
	switch args[0] {
	case "provider-trace-cleanup":
		flags := flag.NewFlagSet("provider-trace-cleanup", flag.ContinueOnError)
		root := flags.String("root", "", "owned raw trace staging directory")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if filepath.Dir(*root) != "/run/pandbox-provider-traces" || strings.ContainsAny(filepath.Base(*root), "/\\\x00") || len(filepath.Base(*root)) > 256 {
			return errors.New("invalid provider trace root")
		}
		metadata, err := os.Lstat(*root)
		if err != nil {
			return err
		}
		if !metadata.IsDir() || metadata.Mode()&os.ModeSymlink != 0 {
			return errors.New("unsafe provider trace root")
		}
		if err := dropFilePrivileges(); err != nil {
			return err
		}
		return cleanupProviderTrace(*root)
	case "agent-guide":
		flags := flag.NewFlagSet("agent-guide", flag.ContinueOnError)
		root := flags.String("root", "", "trusted user home")
		name := flags.String("name", "", "relative agent instruction directory")
		files := flags.String("files", "", "comma-separated instruction files in precedence order")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if err := dropFilePrivileges(); err != nil {
			return err
		}
		return maintainAgentGuide(*root, *name, strings.Split(*files, ","), stdin)
	case "file-write":
		flags := flag.NewFlagSet("file-write", flag.ContinueOnError)
		rootPath := flags.String("root", "", "trusted root")
		name := flags.String("name", "", "relative file name")
		modeText := flags.String("mode", "0600", "file mode")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		mode, err := strconv.ParseUint(*modeText, 8, 9)
		if err != nil || mode > 0o777 {
			return errors.New("invalid file mode")
		}
		if err := dropFilePrivileges(); err != nil {
			return err
		}
		return scopedWrite(*rootPath, *name, stdin, os.FileMode(mode))
	case "file-read":
		flags := flag.NewFlagSet("file-read", flag.ContinueOnError)
		rootPath := flags.String("root", "", "trusted root")
		name := flags.String("name", "", "relative file name")
		limit := flags.Int64("limit", 0, "maximum bytes")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if err := dropFilePrivileges(); err != nil {
			return err
		}
		return scopedRead(*rootPath, *name, stdout, *limit)
	case "prepare-auth-home":
		flags := flag.NewFlagSet("prepare-auth-home", flag.ContinueOnError)
		rootPath := flags.String("root", "", "trusted sandbox home")
		name := flags.String("name", "", "relative private auth directory")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if err := dropFilePrivileges(); err != nil {
			return err
		}
		return prepareAuthHome(*rootPath, *name)
	default:
		return fmt.Errorf("unknown runtime bridge command %q", args[0])
	}
}

func prepareAuthHome(rootPath, name string) error {
	if !validScopedPath(rootPath, name) || filepath.Dir(name) != "." {
		return errors.New("invalid private auth directory")
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return fmt.Errorf("open trusted home: %w", err)
	}
	defer root.Close()
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		if err := root.Mkdir(name, 0o700); err != nil {
			return fmt.Errorf("create private auth directory: %w", err)
		}
		info, err = root.Lstat(name)
	}
	if err != nil {
		return fmt.Errorf("inspect private auth directory: %w", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || int(stat.Uid) != os.Geteuid() || int(stat.Gid) != os.Getegid() {
		return errors.New("private auth directory must be owned by the sandbox user")
	}
	if info.Mode().Perm() != 0o700 {
		if err := root.Chmod(name, 0o700); err != nil {
			return fmt.Errorf("restrict private auth directory: %w", err)
		}
	}
	private, err := root.OpenRoot(name)
	if err != nil {
		return fmt.Errorf("open private auth directory: %w", err)
	}
	defer private.Close()
	temporary := ".pandbox-bootstrap-" + strings.ToLower(rand.Text())
	published := temporary + ".ready"
	defer private.Remove(temporary)
	defer private.Remove(published)
	file, err := private.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create bootstrap probe: %w", err)
	}
	if _, err = file.Write([]byte("ready\n")); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return fmt.Errorf("write bootstrap probe: %w", err)
	}
	if closeErr != nil {
		return fmt.Errorf("close bootstrap probe: %w", closeErr)
	}
	if err := private.Rename(temporary, published); err != nil {
		return fmt.Errorf("rename bootstrap probe: %w", err)
	}
	if err := private.Remove(published); err != nil {
		return fmt.Errorf("remove bootstrap probe: %w", err)
	}
	return nil
}

// The bridge binary lives below a root-only directory, so the agent starts the
// helper as root. The helper irreversibly becomes the sandbox user before it
// resolves any caller-selected path or reads file contents.
func dropFilePrivileges() error {
	const sandboxID = 1000
	if os.Geteuid() == sandboxID && os.Getegid() == sandboxID {
		return nil
	}
	if err := syscall.Setgroups([]int{}); err != nil {
		return fmt.Errorf("drop supplementary groups: %w", err)
	}
	if err := syscall.Setgid(sandboxID); err != nil {
		return fmt.Errorf("drop file helper gid: %w", err)
	}
	if err := syscall.Setuid(sandboxID); err != nil {
		return fmt.Errorf("drop file helper uid: %w", err)
	}
	return nil
}

func scopedWrite(rootPath, name string, source io.Reader, mode os.FileMode) error {
	if !validScopedPath(rootPath, name) {
		return errors.New("invalid scoped file destination")
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return fmt.Errorf("open trusted root: %w", err)
	}
	defer root.Close()
	directory := filepath.Dir(name)
	temporary := filepath.Join(directory, ".pandbox-upload-"+strings.ToLower(rand.Text()))
	file, err := root.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create temporary file: %w", err)
	}
	removeTemporary := true
	defer func() {
		_ = file.Close()
		if removeTemporary {
			_ = root.Remove(temporary)
		}
	}()
	if _, err := io.Copy(file, source); err != nil {
		return fmt.Errorf("write temporary file: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync temporary file: %w", err)
	}
	if err := file.Chmod(mode); err != nil {
		return fmt.Errorf("set temporary file mode: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close temporary file: %w", err)
	}
	if err := root.Rename(temporary, name); err != nil {
		return fmt.Errorf("publish file: %w", err)
	}
	removeTemporary = false
	return nil
}

func scopedRead(rootPath, name string, destination io.Writer, limit int64) error {
	if !validScopedPath(rootPath, name) || limit <= 0 {
		return errors.New("invalid scoped file source")
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return fmt.Errorf("open trusted root: %w", err)
	}
	defer root.Close()
	// O_NONBLOCK prevents a FIFO or device from trapping the helper before it
	// can inspect the descriptor type. It has no effect on regular-file reads.
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		switch {
		case errors.Is(err, os.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
			return errReadMissing
		case errors.Is(err, syscall.ELOOP), errors.Is(err, syscall.ENXIO), errors.Is(err, os.ErrPermission):
			return errReadChanged
		}
		// os.Root has already refused the path. Go does not export its
		// escape sentinel, so only the classification of this error uses
		// the underlying message, never the decision to open the file.
		var pathErr *os.PathError
		if errors.As(err, &pathErr) && pathErr.Err.Error() == "path escapes from parent" {
			return errReadChanged
		}
		return errors.New("cannot open sandbox file")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("inspect file: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() < 0 {
		return errReadChanged
	}
	if info.Size() > limit {
		return errReadTooLarge
	}
	written, err := io.Copy(destination, io.LimitReader(file, limit+1))
	if err != nil {
		return fmt.Errorf("read file: %w", err)
	}
	if written > limit {
		return errReadTooLarge
	}
	if written != info.Size() {
		return errReadChanged
	}
	return nil
}

func validScopedPath(rootPath, name string) bool {
	return filepath.IsAbs(rootPath) && filepath.IsLocal(name) && name != "." && filepath.Clean(name) == name
}

func run(stdin io.Reader, stdout io.Writer) error {
	identityPath := environmentOr("PANDBOX_RUNTIME_IDENTITY", defaultIdentityPath)
	socketPath := environmentOr("PANDBOX_RUNTIME_SOCKET", defaultSocketPath)
	runtimeIdentity, connection, err := waitForRuntime(identityPath, socketPath, defaultReadyTimeout)
	if err != nil {
		return err
	}
	defer connection.Close()
	// Docker exec can initially place a bridge at the namespace root, even
	// after init moved to the management leaf. Keep its threads in that leaf
	// before accepting control traffic. Old layouts remain inspectable.
	if _, err := os.Stat(filepath.Join(resourcegroup.DefaultMountpoint, resourcegroup.Control, "cgroup.procs")); err == nil {
		if err := resourcegroup.EnterCurrent("", resourcegroup.Control); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := runtimewire.WriteFrame(connection, map[string]string{"type": "bridge_hello", "credential": runtimeIdentity.Credential}); err != nil {
		return err
	}

	type copyResult struct {
		direction string
		err       error
	}
	results := make(chan copyResult, 2)
	go func() {
		_, copyErr := io.Copy(connection, stdin)
		if unixConnection, ok := connection.(*net.UnixConn); ok {
			_ = unixConnection.CloseWrite()
		}
		results <- copyResult{direction: "input", err: copyErr}
	}()
	go func() {
		_, copyErr := io.Copy(stdout, connection)
		results <- copyResult{direction: "output", err: copyErr}
	}()
	first := <-results
	if first.direction == "output" {
		return first.err
	}
	if first.err != nil {
		return first.err
	}
	return (<-results).err
}

func waitForRuntime(identityPath, socketPath string, timeout time.Duration) (identity, net.Conn, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		contents, err := os.ReadFile(identityPath)
		if err == nil {
			var runtimeIdentity identity
			if decodeErr := json.Unmarshal(contents, &runtimeIdentity); decodeErr != nil {
				lastErr = fmt.Errorf("decode runtime identity: %w", decodeErr)
			} else if runtimeIdentity.Credential == "" {
				lastErr = fmt.Errorf("decode runtime identity: credential is missing")
			} else {
				connection, dialErr := net.DialTimeout("unix", socketPath, retryInterval)
				if dialErr == nil {
					return runtimeIdentity, connection, nil
				}
				lastErr = fmt.Errorf("connect runtime agent: %w", dialErr)
			}
		} else {
			lastErr = fmt.Errorf("read runtime identity: %w", err)
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return identity{}, nil, fmt.Errorf("runtime agent did not become ready within %s: %w", timeout, lastErr)
		}
		delay := retryInterval
		if remaining < delay {
			delay = remaining
		}
		time.Sleep(delay)
	}
}

func environmentOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
