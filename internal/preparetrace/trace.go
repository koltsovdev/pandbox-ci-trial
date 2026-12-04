// Package preparetrace is only built into the disposable exact-B trial.
package preparetrace

import (
	"context"
	"encoding/json"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const capacity = 16384

var epoch = time.Now()
var nextID atomic.Uint64
var enabled atomic.Bool
var ring struct {
	sync.Mutex
	written uint64
	rows    [capacity]Event
}

type Event struct {
	NS            int64  `json:"ns"`
	Pass          uint64 `json:"pass"`
	Event         string `json:"event"`
	Requester     string `json:"requester"`
	Reason        string `json:"reason,omitempty"`
	Stage         string `json:"stage,omitempty"`
	Profile       string `json:"profile,omitempty"`
	PassTarget    string `json:"pass_target,omitempty"`
	Generation    int64  `json:"generation,omitempty"`
	Revision      int64  `json:"revision,omitempty"`
	Attempt       int    `json:"attempt,omitempty"`
	Operation     string `json:"operation_id,omitempty"`
	Kind          string `json:"kind,omitempty"`
	HolderOutcome string `json:"holder_outcome,omitempty"`
	HolderStage   string `json:"holder_stage,omitempty"`
	HolderProfile string `json:"holder_profile,omitempty"`
	BuildKey      string `json:"build_key,omitempty"`
	Claimant      string `json:"claimant,omitempty"`
	StartedMS     int64  `json:"started_unix_ms,omitempty"`
	LeaseMS       int64  `json:"lease_unix_ms,omitempty"`
	HoldNS        int64  `json:"hold_ns,omitempty"`
}

type state struct {
	id                                        uint64
	requester, profile, stage, reason, target string
	generation                                int64
	grantedAt                                 time.Time
}

type contextKey struct{}

func Begin(ctx context.Context, requester, profile string) context.Context {
	if !enabled.Load() {
		return ctx
	}
	return context.WithValue(ctx, contextKey{}, &state{id: nextID.Add(1), requester: requester, profile: profile})
}

func current(ctx context.Context) *state {
	s, _ := ctx.Value(contextKey{}).(*state)
	return s
}

func Reason(ctx context.Context, reason string) {
	if s := current(ctx); s != nil {
		s.reason = reason
	}
}

func Stage(ctx context.Context, stage string) {
	if s := current(ctx); s != nil {
		s.stage = stage
	}
}

func Target(ctx context.Context, target string, generation int64) {
	if s := current(ctx); s != nil {
		s.target, s.generation = target, generation
	}
}

func Grant(ctx context.Context) {
	if s := current(ctx); s != nil {
		s.grantedAt = time.Now()
	}
}

func Record(ctx context.Context, e Event) {
	s := current(ctx)
	if s == nil {
		return
	}
	e.Pass, e.Requester, e.Stage, e.Profile = s.id, s.requester, s.stage, s.profile
	e.PassTarget, e.Generation = s.target, s.generation
	if e.Reason == "" {
		e.Reason = s.reason
	}
	if e.Event == "release" && !s.grantedAt.IsZero() {
		e.HoldNS = time.Since(s.grantedAt).Nanoseconds()
	}
	ring.Lock()
	e.NS = time.Since(epoch).Nanoseconds()
	ring.rows[ring.written%capacity] = e
	ring.written++
	ring.Unlock()
}

func End(ctx context.Context, err error) {
	s := current(ctx)
	if s == nil {
		return
	}
	if err != nil {
		s.reason = "error"
	}
	if s.reason == "" {
		s.reason = "progressed"
	}
	Record(ctx, Event{Event: "pass_end"})
}

func DumpOnSignal(ctx context.Context, path string) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGUSR2)
	enabled.Store(true)
	go func() {
		defer signal.Stop(ch)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ch:
				_ = dump(path)
			}
		}
	}()
}

func dump(path string) error {
	ring.Lock()
	written := ring.written
	count := min(written, capacity)
	rows := make([]Event, count)
	for i := range rows {
		rows[i] = ring.rows[(written-count+uint64(i))%capacity]
	}
	ring.Unlock()
	f, err := os.OpenFile(path+".tmp", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	err = json.NewEncoder(f).Encode(struct {
		Epoch   time.Time `json:"epoch"`
		Dropped uint64    `json:"dropped"`
		Events  []Event   `json:"events"`
	}{epoch.UTC(), written - count, rows})
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}
