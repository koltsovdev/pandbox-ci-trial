package environmentprobe

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"
)

const readyPath = "/ready"

// Listen starts the private readiness endpoint for saved updaters under the installation lease.
func Listen(ctx context.Context, socket string, logger *slog.Logger) (func(), error) {
	if info, err := os.Lstat(socket); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, errors.New("environment confirmation socket path is occupied")
		}
		// Manager holds the installation lease before calling Listen.
		if err := os.Remove(socket); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return nil, err
	}
	// A previous Manager may close after another has rebound the path.
	// Only startup under the installation lease unlinks sockets.
	listener.SetUnlinkOnClose(false)
	if err := os.Chmod(socket, 0o600); err != nil {
		listener.Close()
		// Startup still owns the lease and this socket.
		_ = os.Remove(socket)
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+readyPath, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	server := &http.Server{
		Handler: mux, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Minute,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("Environment readiness listener failed", "error", err)
		}
	}()
	return func() { _ = server.Close() }, nil
}

func unixClient(socket string) *http.Client {
	dial := &net.Dialer{Timeout: 3 * time.Second}
	return &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dial.DialContext(ctx, "unix", socket)
		},
	}}
}
