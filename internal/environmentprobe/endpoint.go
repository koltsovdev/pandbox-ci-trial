package environmentprobe

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const DefaultSocket = "/var/lib/pandbox/ipc/probe/confirmation.sock"

func SocketPath(getenv func(string) string) string {
	if socket := strings.TrimSpace(getenv("PANDBOX_ENVIRONMENT_PROBE_SOCKET")); socket != "" {
		return socket
	}
	return DefaultSocket
}

// Smoke checks the candidate volume with a separate socket and no Manager.
func Smoke(ctx context.Context, socket string) (err error) {
	parent := filepath.Dir(socket)
	if err := privatePath(parent, os.ModeDir, 0o700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(parent, ".smoke-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	path := filepath.Join(dir, "probe.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return err
	}
	listener.SetUnlinkOnClose(false)
	defer listener.Close()
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	if err := privatePath(path, os.ModeSocket, 0o600); err != nil {
		return err
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return err
	}
	defer conn.Close()
	return os.Remove(path)
}

// Check exercises the real confirmation server without submitting a probe.
func Check(ctx context.Context, socket string) error {
	if err := privatePath(filepath.Dir(socket), os.ModeDir, 0o700); err != nil {
		return err
	}
	if err := privatePath(socket, os.ModeSocket, 0o600); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://manager"+readyPath, nil)
	if err != nil {
		return err
	}
	resp, err := unixClient(socket).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("environment confirmation readiness returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func privatePath(path string, kind os.FileMode, permissions os.FileMode) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	ownership, ok := info.Sys().(*syscall.Stat_t)
	if info.Mode() != kind|permissions || !ok || int(ownership.Uid) != os.Geteuid() || int(ownership.Gid) != os.Getegid() {
		return fmt.Errorf("unexpected environment confirmation permissions or owner: %s", path)
	}
	return nil
}
