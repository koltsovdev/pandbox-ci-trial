//go:build integration

package mongodb

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/tools"
)

type unitNPMMirror struct {
	origin              string
	files               map[string][]byte
	info                map[string]map[string]map[string]any
	counts              map[string]int
	mu                  sync.Mutex
	metadataUnavailable atomic.Bool
	metadataFaults      atomic.Int64
}

func newUnitNPMMirror(t *testing.T, ctx context.Context) *unitNPMMirror {
	t.Helper()
	var pins map[string][][2]string
	if err := json.Unmarshal(tools.ToolUnitFixtureSources, &pins); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	mirror := &unitNPMMirror{origin: "http://" + listener.Addr().String(), files: map[string][]byte{},
		info: map[string]map[string]map[string]any{}, counts: map[string]int{}}
	client := &http.Client{Timeout: 35 * time.Second}
	for _, version := range []string{"codex-old", "codex-new"} {
		for _, pin := range pins[version] {
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, pin[0], nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := client.Do(request)
			if err != nil {
				t.Fatalf("load pinned npm package: %v", err)
			}
			data, readErr := io.ReadAll(io.LimitReader(response.Body, 180<<20))
			response.Body.Close()
			digest := sha512.Sum512(data)
			if readErr != nil || response.StatusCode != 200 || base64.StdEncoding.EncodeToString(digest[:]) != pin[1] {
				t.Fatalf("pinned npm package failed admission: HTTP %d, %v", response.StatusCode, readErr)
			}
			metadata := unitPackageManifest(t, data)
			name, nameOK := metadata["name"].(string)
			number, versionOK := metadata["version"].(string)
			if !nameOK || name != "@openai/codex" || !versionOK {
				t.Fatal("pinned Codex package returned unexpected package metadata")
			}
			path := fmt.Sprintf("/%s/-/%s.tgz", name, number)
			if mirror.info[name] == nil {
				mirror.info[name] = map[string]map[string]any{}
			}
			metadata["dist"] = map[string]string{"integrity": "sha512-" + pin[1], "tarball": mirror.origin + path}
			mirror.info[name][number] = metadata
			mirror.files[path] = data
		}
	}
	// Serves a valid locked package whose executable reports the wrong
	// version. Acquisition and installation succeed, so only the real
	// offline verifier can block this profile from publication.
	fixture := map[string]string{
		"package/package.json": `{"name":"@openai/codex","version":"0.158.0","bin":{"codex":"bin/codex.js"}}`,
		"package/bin/codex.js": "#!/usr/bin/env node\nconsole.log('codex-cli 0.157.0');\n",
	}
	var broken bytes.Buffer
	compressor := gzip.NewWriter(&broken)
	archive := tar.NewWriter(compressor)
	for path, value := range fixture {
		if err := archive.WriteHeader(&tar.Header{Name: path, Size: int64(len(value)), Mode: 0755}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(archive, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := compressor.Close(); err != nil {
		t.Fatal(err)
	}
	const brokenPath = "/@openai/codex/-/0.158.0.tgz"
	data := broken.Bytes()
	checksum := sha512.Sum512(data)
	metadata := unitPackageManifest(t, data)
	metadata["dist"] = map[string]string{"integrity": "sha512-" + base64.StdEncoding.EncodeToString(checksum[:]), "tarball": mirror.origin + brokenPath}
	mirror.info["@openai/codex"]["0.158.0"] = metadata
	mirror.files[brokenPath] = data
	server := &http.Server{Handler: http.HandlerFunc(mirror.serveHTTP), ReadHeaderTimeout: 2 * time.Second}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return mirror
}

func unitPackageManifest(t *testing.T, data []byte) map[string]any {
	t.Helper()
	compressed, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer compressed.Close()
	archive := tar.NewReader(compressed)
	for {
		entry, err := archive.Next()
		if err != nil {
			t.Fatalf("read package.json from pinned package: %v", err)
		}
		if entry.Name == "package/package.json" {
			var manifest map[string]any
			if err := json.NewDecoder(io.LimitReader(archive, 1<<20)).Decode(&manifest); err != nil {
				t.Fatal(err)
			}
			return manifest
		}
	}
}

func (m *unitNPMMirror) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if archive, ok := m.files[r.URL.Path]; ok {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", fmt.Sprint(len(archive)))
		if count, err := w.Write(archive); err == nil && count == len(archive) {
			m.mu.Lock()
			m.counts[r.URL.Path]++
			m.mu.Unlock()
		}
		return
	}
	if versions, ok := m.info[r.URL.Path[1:]]; ok {
		if m.metadataUnavailable.Load() {
			m.metadataFaults.Add(1)
			http.Error(w, "temporary npm metadata outage", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"name": r.URL.Path[1:], "dist-tags": map[string]string{"latest": "0.157.0"}, "versions": versions})
		return
	}
	http.NotFound(w, r)
}

func (m *unitNPMMirror) count(version string) (wrapper, native int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.counts["/@openai/codex/-/"+version+".tgz"], m.counts["/@openai/codex/-/"+version+"-linux-x64.tgz"]
}

func (m *unitNPMMirror) componentRelease(version string) tools.ComponentRelease {
	dist := m.info["@openai/codex"][version]["dist"].(map[string]string)
	return tools.ComponentRelease{Version: version, Backend: "npm:@openai/codex", SourceIdentity: "npm:@openai/codex@" + version + ":" + dist["integrity"],
		Integrity: dist["integrity"], SourceURL: dist["tarball"]}
}
