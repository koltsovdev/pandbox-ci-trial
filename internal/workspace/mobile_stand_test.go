package workspace

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
	"github.com/koltsovdev/pandbox/internal/tools"
)

// Read kinds of the stand's source, in the order the stand lets them
// finish. One kind at a time finishes, so the order of publications is the
// same in every run.
var standKinds = []string{"sessions", "terminals", "conversations", "pid", "integrations", "profiles", "preparation"}

// standSource implements every source the Manager reads. Each read waits
// for the stand to let its kind through.
type standSource struct {
	mu             sync.Mutex
	sessions       []session.Record
	sessionErr     error
	terminals      map[string][]terminal.Record
	terminalErr    map[string]error
	conversations  map[string]SessionConversation
	profiles       []environment.Profile
	profileErr     error
	preparation    tools.PreparationStatus
	pid            map[string]observability.PIDSample
	integration    IntegrationStatus
	integrationErr error
	reads          map[string]int
	waiting        map[string]int
	gates          map[string]chan struct{}
	// held kinds wait until the test lets them through.
	held map[string]bool
}

func newStandSource() *standSource {
	s := &standSource{terminals: map[string][]terminal.Record{}, terminalErr: map[string]error{}, conversations: map[string]SessionConversation{},
		pid: map[string]observability.PIDSample{}, reads: map[string]int{}, waiting: map[string]int{}, gates: map[string]chan struct{}{}, held: map[string]bool{}}
	for _, kind := range standKinds {
		s.gates[kind] = make(chan struct{})
	}
	return s
}

func (s *standSource) pass(ctx context.Context, kind string) error {
	s.mu.Lock()
	s.reads[kind]++
	s.waiting[kind]++
	gate := s.gates[kind]
	s.mu.Unlock()
	select {
	case <-gate:
		return nil
	case <-ctx.Done():
		s.mu.Lock()
		s.waiting[kind]--
		s.mu.Unlock()
		return ctx.Err()
	}
}

func (s *standSource) change(update func(*standSource)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	update(s)
}

func (s *standSource) readCount(kind string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads[kind]
}

func (s *standSource) ListSessions(ctx context.Context, _ string) ([]session.Record, error) {
	if err := s.pass(ctx, "sessions"); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]session.Record(nil), s.sessions...), s.sessionErr
}

func (s *standSource) ListTerminals(ctx context.Context, _, id string) ([]terminal.Record, int, string, error) {
	if err := s.pass(ctx, "terminals"); err != nil {
		return nil, 0, "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]terminal.Record(nil), s.terminals[id]...), 8, "cursor-" + id, s.terminalErr[id]
}

func (s *standSource) SessionConversations(ctx context.Context, _ string, ids []string) (map[string]SessionConversation, error) {
	if err := s.pass(ctx, "conversations"); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	result := map[string]SessionConversation{}
	for _, id := range ids {
		if value, ok := s.conversations[id]; ok {
			result[id] = value
		}
	}
	return result, nil
}

func (s *standSource) EnvironmentProfiles(ctx context.Context, _ string) ([]environment.Profile, time.Time, error) {
	if err := s.pass(ctx, "profiles"); err != nil {
		return nil, time.Time{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]environment.Profile(nil), s.profiles...), time.Now().UTC(), s.profileErr
}

func (s *standSource) PreparationStatus(ctx context.Context) (tools.PreparationStatus, error) {
	if err := s.pass(ctx, "preparation"); err != nil {
		return tools.PreparationStatus{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	status := s.preparation
	status.ObservedAt = time.Now().UTC()
	return status, nil
}

func (s *standSource) LatestPIDSample(ctx context.Context, id string) (*observability.PIDSample, error) {
	if err := s.pass(ctx, "pid"); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sample, ok := s.pid[id]
	if !ok {
		return nil, nil
	}
	sample.ObservedAt = time.Now().UTC()
	return &sample, nil
}

func (s *standSource) IntegrationStatus(ctx context.Context, _ string) (IntegrationStatus, error) {
	if err := s.pass(ctx, "integrations"); err != nil {
		return IntegrationStatus{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.integration, s.integrationErr
}

// stand drives a Manager inside a synctest bubble.
type stand struct {
	t       *testing.T
	source  *standSource
	manager *Manager
}

func newStand(t *testing.T, source *standSource, configure ...func(*Config)) *stand {
	t.Helper()
	cfg := Config{RefreshEvery: time.Minute, HeartbeatEvery: 5 * time.Second, ClientQueueBytes: 2 << 20, MaxConnections: 64, MaxOwnerConnections: 8}
	for _, change := range configure {
		change(&cfg)
	}
	manager, err := NewManager(t.Context(), source, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		manager.cancel()
		// Reads still waiting at the stand return on the canceled context.
		manager.Close()
	})
	return &stand{t: t, source: source, manager: manager}
}

// settle lets the waiting reads finish one kind at a time, in a fixed
// order, until nothing is left to read.
func (s *stand) settle() {
	for {
		synctest.Wait()
		s.source.mu.Lock()
		kind, count := "", 0
		for _, candidate := range standKinds {
			if s.source.waiting[candidate] > 0 && !s.source.held[candidate] {
				kind, count = candidate, s.source.waiting[candidate]
				s.source.waiting[candidate] = 0
				break
			}
		}
		gate := s.source.gates[kind]
		s.source.mu.Unlock()
		if kind == "" {
			return
		}
		for range count {
			gate <- struct{}{}
		}
	}
}

// hold keeps reads of a kind waiting until release.
func (s *stand) hold(kind string) {
	s.source.change(func(source *standSource) { source.held[kind] = true })
}

func (s *stand) release(kind string) {
	s.source.change(func(source *standSource) { delete(source.held, kind) })
	s.settle()
}

// advance moves the bubble's clock and settles what it started.
func (s *stand) advance(d time.Duration) {
	time.Sleep(d)
	s.settle()
}

// flush lets an invalidation coalesce and run.
func (s *stand) flush() { s.advance(400 * time.Millisecond) }

func (s *stand) subscribe(device string) (*Subscription, error) {
	s.t.Helper()
	type result struct {
		subscription *Subscription
		err          error
	}
	done := make(chan result, 1)
	go func() {
		var r result
		if device == "" {
			r.subscription, r.err = s.manager.Subscribe(s.t.Context(), "owner")
		} else {
			r.subscription, r.err = s.manager.SubscribeMobile(s.t.Context(), "owner", device)
		}
		done <- r
	}()
	s.settle()
	r := <-done
	return r.subscription, r.err
}

func (s *stand) mustSubscribe(device string) *Subscription {
	s.t.Helper()
	subscription, err := s.subscribe(device)
	if err != nil {
		s.t.Fatalf("subscribe %q: %v", device, err)
	}
	s.t.Cleanup(subscription.Close)
	return subscription
}

// available reads every frame the subscription can deliver now.
func available(t *testing.T, subscription *Subscription) []Frame {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var frames []Frame
	for {
		frame, err := subscription.NextFrame(ctx)
		if err != nil {
			return frames
		}
		frames = append(frames, frame)
	}
}

// mobileFrame is a decoded mobile frame for assertions.
type mobileFrame struct {
	Type             string          `json:"type"`
	Sequence         uint64          `json:"sequence"`
	SnapshotID       string          `json:"snapshot_id"`
	SnapshotBoundary *uint64         `json:"snapshot_boundary"`
	Kind             string          `json:"kind"`
	ID               string          `json:"id"`
	Data             json.RawMessage `json:"data"`
}

func decodeMobile(t *testing.T, frames []Frame) []mobileFrame {
	t.Helper()
	result := make([]mobileFrame, 0, len(frames))
	for _, frame := range frames {
		var decoded mobileFrame
		if err := json.Unmarshal(frame.Payload, &decoded); err != nil {
			t.Fatalf("mobile frame %s: %v", frame.Payload, err)
		}
		result = append(result, decoded)
	}
	return result
}

// numbered keeps the frames with a mobile sequence.
func numbered(frames []mobileFrame) []mobileFrame {
	return slices.DeleteFunc(slices.Clone(frames), func(f mobileFrame) bool { return f.Sequence == 0 })
}

func payloads(frames []Frame) []string {
	result := make([]string, 0, len(frames))
	for _, frame := range frames {
		result = append(result, string(frame.Payload))
	}
	return result
}

// Only the epoch and snapshot ids are random in a web frame; the stand's
// clock fixes every time.
var (
	randomWebFields = regexp.MustCompile(`"(epoch|snapshot_id)":"[^"]*"`)
	webSequence     = regexp.MustCompile(`"sequence":(\d+)`)
)

// webStep is what one step of a scenario delivered to a browser. The web
// orders the frames of one snapshot and of one publication by map
// iteration, so a step is compared as its sorted frames with the sequence
// masked, and the sorted sequences on their own: equal steps carry the
// same bytes under the same numbers.
func webStep(frames []string) string {
	masked := make([]string, 0, len(frames))
	sequences := make([]string, 0, len(frames))
	for _, frame := range frames {
		frame = randomWebFields.ReplaceAllString(frame, `"$1":"*"`)
		if match := webSequence.FindStringSubmatch(frame); match != nil {
			sequences = append(sequences, match[1])
		}
		masked = append(masked, webSequence.ReplaceAllString(frame, `"sequence":*`))
	}
	slices.Sort(masked)
	slices.SortFunc(sequences, func(a, b string) int { return cmp.Compare(len(a), len(b))*2 + cmp.Compare(a, b) })
	return strings.Join(masked, "\n") + "\nsequences " + strings.Join(sequences, ",")
}

func standTime(minute int) time.Time { return time.Date(2026, 12, 2, 12, minute, 0, 0, time.UTC) }

var errStand = errors.New("stand source failure")
