package gelftransport

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
	gelf "gopkg.in/Graylog2/go-gelf.v2/gelf"
)

const InstallationOutboxBytes int64 = 1 << 30

var ErrDiagnosticCapacity = errors.New("diagnostic outbox capacity exhausted")

type appendRequest struct {
	data   []byte
	id     string
	result chan error
}

// One append owner and one HTTP sender. Producers never wait on the network.
// An append timeout is ambiguous: retry the SAME event ID; existing files dedupe.
type Outbox struct {
	dir, endpoint string
	namespace     string
	limit         int64
	append        chan appendRequest
	wake          chan struct{}
	ctx           context.Context
	cancel        context.CancelFunc
	done          sync.WaitGroup
	client        *http.Client
	report        func(string)
	fields        *FieldGuard
	syncDirectory func(string) error
	turn          sync.Mutex // orders this outbox's own lease holders
	syncMu        sync.Mutex
	syncStats     SyncStats
}

// SyncStats counts completed filesystem Sync calls by this exporter process.
type SyncStats struct {
	Calls uint64
	Total time.Duration
	Max   time.Duration
}

func (o *Outbox) SyncStats() SyncStats {
	o.syncMu.Lock()
	defer o.syncMu.Unlock()
	return o.syncStats
}

func (o *Outbox) syncFile(f *os.File) error {
	started := time.Now()
	err := f.Sync()
	elapsed := time.Since(started)
	o.syncMu.Lock()
	o.syncStats.Calls++
	o.syncStats.Total += elapsed
	o.syncStats.Max = max(o.syncStats.Max, elapsed)
	o.syncMu.Unlock()
	return err
}

func NewHTTPOutbox(dir, endpoint string, limit int64, report func(string), namespaces ...string) (*Outbox, error) {
	return (*FieldGuard)(nil).NewHTTPOutbox(dir, endpoint, limit, report, namespaces...)
}

func (g *FieldGuard) NewHTTPOutbox(dir, endpoint string, limit int64, report func(string), namespaces ...string) (*Outbox, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&0077 != 0 {
		return nil, errors.New("diagnostic outbox must be a private directory")
	}
	namespace := "default"
	if len(namespaces) > 0 && namespaces[0] != "" {
		namespace = namespaces[0]
	}
	for _, c := range namespace {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return nil, errors.New("unsafe exporter namespace")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	o := &Outbox{dir: dir, endpoint: endpoint, namespace: namespace, limit: limit, append: make(chan appendRequest, 128), wake: make(chan struct{}, 1), ctx: ctx, cancel: cancel,
		client: &http.Client{Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, report: report, fields: g}
	o.done.Add(2)
	go o.appendLoop()
	go o.sendLoop()
	return o, nil
}
func (o *Outbox) Accept(ctx context.Context, m *gelf.Message) error {
	var buffer bytes.Buffer
	err := m.MarshalJSONBuf(&buffer)
	raw := buffer.Bytes()
	if err != nil {
		return err
	}
	if len(raw) > 64<<10 {
		return errors.New("diagnostic event exceeds 64 KiB; producer must split snapshots")
	}
	id, _ := m.Extra["_event_id"].(string)
	if id == "" {
		return errors.New("durable diagnostic requires event_id")
	}
	request := appendRequest{raw, id, make(chan error, 1)}
	select {
	case o.append <- request:
	case <-ctx.Done():
		return ctx.Err()
	case <-o.ctx.Done():
		return errors.New("diagnostic outbox closed")
	default:
		return ErrDiagnosticCapacity
	}
	select {
	case err := <-request.result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-o.ctx.Done():
		return errors.New("diagnostic outbox closed")
	}
}
func (o *Outbox) appendLoop() {
	defer o.done.Done()
	for {
		select {
		case <-o.ctx.Done():
			return
		case r := <-o.append:
			err := o.store(r)
			r.result <- err
			if err != nil {
				o.report("durable_append_failed")
			} else {
				select {
				case o.wake <- struct{}{}:
				default:
				}
			}
		}
	}
}

// leaseContentionWindow bounds how long another process may hold the
// installation lease before durable acceptance is refused.
const leaseContentionWindow = 100 * time.Millisecond

const leaseRetryInterval = 2 * time.Millisecond

func (o *Outbox) locked(f func() error) error {
	// The appender and the sender of this outbox take turns here first. A
	// retirement holds the lease across a directory sync that can outlast the
	// contention window on a loaded host; the append waits for it within the
	// producer's budget instead of refusing with EAGAIN.
	o.turn.Lock()
	defer o.turn.Unlock()
	fd, err := unix.Open(filepath.Join(o.dir, "lease"), unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	// Another process sharing the installation can race us. Retry its
	// contention briefly; a stalled peer still cannot hold us forever.
	due := time.Now().Add(leaseContentionWindow)
	for {
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) || time.Now().After(due) {
			return err
		}
		timer := time.NewTimer(leaseRetryInterval)
		select {
		case <-o.ctx.Done():
			timer.Stop()
			return o.ctx.Err()
		case <-timer.C:
		}
	}
	defer unix.Flock(fd, unix.LOCK_UN)
	return f()
}
func (o *Outbox) store(r appendRequest) error {
	return o.locked(func() error {
		sum := sha256.Sum256([]byte(r.id))
		name := o.namespace + "-" + hex.EncodeToString(sum[:]) + ".gelf"
		path := filepath.Join(o.dir, name)
		if info, err := os.Lstat(path); err == nil {
			if !info.Mode().IsRegular() {
				return errors.New("invalid outbox entry")
			}
			// A previous rename may be visible after an unconfirmed directory sync.
			return o.confirmDirectory()
		} else if !os.IsNotExist(err) {
			return err
		}
		entries, err := os.ReadDir(o.dir)
		if err != nil {
			return err
		}
		var used int64
		for _, entry := range entries {
			// Every append temporary is created while holding this shared
			// installation lease. Under the lease, any leftover is an orphan
			// from an interrupted writer, never another active namespace's file.
			if strings.HasPrefix(entry.Name(), ".append-") {
				if err := os.Remove(filepath.Join(o.dir, entry.Name())); err != nil && !os.IsNotExist(err) {
					return err
				}
				continue
			}
			if strings.HasSuffix(entry.Name(), ".gelf") {
				info, err := entry.Info()
				if err != nil {
					return err
				}
				used += info.Size()
			}
		}
		ceiling := o.limit - min(o.limit/16, 64<<10)
		reserve := min(o.limit/4, 64<<20)
		if periodicRecord(r.data) && used+int64(len(r.data)) > ceiling-reserve {
			r.data = diagnosticGap(r.data)
		}
		if used+int64(len(r.data)) > ceiling {
			// Shed already queued periodic metadata before a critical boundary.
			// Every replacement is itself durable evidence of the exact loss.
			for _, entry := range entries {
				if !strings.HasSuffix(entry.Name(), ".gelf") || !strings.HasPrefix(entry.Name(), o.namespace+"-") {
					continue
				}
				oldPath := filepath.Join(o.dir, entry.Name())
				old, err := readOutboxFile(oldPath)
				if err != nil {
					return err
				}
				if !periodicRecord(old) {
					continue
				}
				gap := diagnosticGap(old)
				if err := o.replaceOutboxFile(oldPath, gap); err != nil {
					return err
				}
				used -= int64(len(old) - len(gap))
				if used+int64(len(r.data)) <= ceiling {
					break
				}
			}
		}
		if used+int64(len(r.data)) > ceiling {
			return ErrDiagnosticCapacity
		}
		temporary, err := os.CreateTemp(o.dir, ".append-")
		if err != nil {
			return err
		}
		defer os.Remove(temporary.Name())
		if _, err = temporary.Write(r.data); err == nil {
			err = o.syncFile(temporary)
		}
		closeErr := temporary.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		if err = os.Rename(temporary.Name(), path); err != nil {
			return err
		}
		return o.confirmDirectory()
	})
}
func (o *Outbox) confirmDirectory() error {
	if o.syncDirectory != nil {
		return o.syncDirectory(o.dir)
	}
	return syncLogDirectory(o.dir, o.syncFile)
}

func syncLogDirectory(dir string, syncFile func(*os.File) error) error {
	f, e := os.Open(dir)
	if e != nil {
		return e
	}
	defer f.Close()
	return syncFile(f)
}
func (o *Outbox) sendOne(ctx context.Context, path string) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), path)
	identity, err := file.Stat()
	if err != nil {
		file.Close()
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(file, 64<<10+1))
	file.Close()
	if err != nil {
		return err
	}
	if len(raw) > 64<<10 {
		return errors.New("invalid outbox record size")
	}
	var metadata map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if !json.Valid(raw) || decoder.Decode(&metadata) != nil || metadata == nil {
		return errors.New("invalid outbox record")
	}
	// Export time measures this attempt; identity and occurrence stay stable.
	metadata["_exported_at"] = time.Now().UTC().Format(time.RFC3339Nano)
	if o.fields != nil {
		o.fields.filter(metadata, true)
	}
	raw, _ = json.Marshal(metadata)
	request, err := http.NewRequestWithContext(ctx, "POST", o.endpoint, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := o.client.Do(request)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("GELF receiver status %d", response.StatusCode)
	}
	return o.locked(func() error {
		current, err := os.Lstat(path)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		// Capacity shedding may have replaced a periodic item with a durable
		// loss summary while HTTP was in flight. Its receipt is still owed.
		if !os.SameFile(identity, current) {
			return nil
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return o.confirmDirectory()
	})
}
func (o *Outbox) sendLoop() {
	defer o.done.Done()
	backoff := 100 * time.Millisecond
	for o.ctx.Err() == nil {
		entries, err := os.ReadDir(o.dir)
		failed := err != nil
		sent := false
		// Filename order is not causal order. Producer sequences carry causality.
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, entry := range entries {
			if !strings.HasSuffix(entry.Name(), ".gelf") || !strings.HasPrefix(entry.Name(), o.namespace+"-") {
				continue
			}
			sent = true
			if err := o.sendOne(o.ctx, filepath.Join(o.dir, entry.Name())); err != nil && !os.IsNotExist(err) {
				failed = true
				break
			}
		}
		delay := time.Second
		if failed {
			o.report("http_receiver_unacknowledged")
			delay = backoff
			backoff = min(backoff*2, 30*time.Second)
		} else if sent {
			backoff = 100 * time.Millisecond
			continue
		}
		var jitter [1]byte
		_, _ = rand.Read(jitter[:])
		delay += time.Duration(jitter[0]) * delay / 1024
		timer := time.NewTimer(delay)
		select {
		case <-o.ctx.Done():
			timer.Stop()
			return
		case <-o.wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}
func (o *Outbox) Close() { o.cancel(); o.done.Wait(); o.client.CloseIdleConnections() }

func periodicRecord(raw []byte) bool {
	var value map[string]any
	if json.Unmarshal(raw, &value) != nil {
		return false
	}
	return value["_reason"] == "periodic" && value["_event"] != "diagnostic_delivery_gap"
}
func diagnosticGap(raw []byte) []byte {
	var event map[string]any
	if json.Unmarshal(raw, &event) != nil {
		return raw
	}
	event["_dropped_event"] = event["_event"]
	event["_dropped_bytes"] = len(raw)
	event["_dropped_count"] = 1
	event["_dropped_class"] = "periodic"
	event["_event"] = "diagnostic_delivery_gap"
	event["_reason"] = "periodic_shed_local_capacity"
	event["_outcome"] = "dropped"
	event["short_message"] = "Diagnostic delivery gap"
	delete(event, "_snapshot_data")
	delete(event, "full_message")
	if id, ok := event["_event_id"].(string); ok {
		event["_event_id"] = id + "-gap"
	}
	result, err := json.Marshal(event)
	if err != nil {
		return raw
	}
	return result
}
func readOutboxFile(path string) ([]byte, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, 64<<10+1))
}
func (o *Outbox) replaceOutboxFile(path string, raw []byte) error {
	f, err := os.CreateTemp(o.dir, ".append-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(raw)
	if err == nil {
		err = o.syncFile(f)
	}
	closed := f.Close()
	if err != nil {
		return err
	}
	if closed != nil {
		return closed
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	return o.confirmDirectory()
}
