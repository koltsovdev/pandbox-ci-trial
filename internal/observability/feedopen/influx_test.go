package feedopen

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// The settings are optional and strict: anything doubtful keeps the metrics
// off, and the warning names the problem but never a value.
func TestInfluxSettingsAreOptionalAndStrict(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	valid := `{"endpoint":"https://metrics.example.org/pandbox-influx/write","database":"pandbox_metrics","username":"writer","password":"PRIVATE_PASSWORD"}`
	for index, test := range []struct{ content, want string }{
		{valid, "ok"},
		{`{"endpoint":"https://metrics.example.org/write","database":"pandbox_metrics"}`, "ok"},
		{`{"endpoint":"","database":"PRIVATE"}`, "off"},
		{`{}`, "off"},
		{`{"endpoint":"http://metrics.example.org/write","database":"d"}`, "endpoint_invalid"},
		{`{"endpoint":"https://metrics.example.org/write?PRIVATE=1","database":"d"}`, "endpoint_invalid"},
		{`{"endpoint":"https://metrics.example.org/write#PRIVATE","database":"d"}`, "endpoint_invalid"},
		{`{"endpoint":"https://writer:PRIVATE@metrics.example.org/write","database":"d"}`, "endpoint_invalid"},
		{`{"endpoint":"https:///write","database":"d"}`, "endpoint_invalid"},
		{`{"endpoint":"https://metrics.example.org/write","database":"PRIVATE db"}`, "database_invalid"},
		{`{"endpoint":"https://metrics.example.org/write","database":"d","password":"PRIVATE"}`, "credentials_invalid"},
		{`{"endpoint":"https://metrics.example.org/write","database":"d","username":"a:b","password":"PRIVATE"}`, "credentials_invalid"},
		{`{"endpoint":"https://metrics.example.org/write","database":"d","token":"PRIVATE"}`, "malformed"},
		{valid + valid, "malformed"},
		{strings.Repeat(" ", maxInfluxConfigBytes+1), "too_large"},
	} {
		config, err := readInfluxConfig(write("settings-"+string(rune('a'+index))+".json", test.content))
		got := "ok"
		if err != nil {
			got = err.Error()
		} else if config == nil {
			got = "off"
		}
		if got != test.want {
			t.Errorf("%d: got %s, want %s", index, got, test.want)
		}
	}
	if config, err := readInfluxConfig(filepath.Join(dir, "missing.json")); config != nil || err != nil {
		t.Fatalf("a missing file is not off: %v %v", config, err)
	}
	link := filepath.Join(dir, "link.json")
	fifo := filepath.Join(dir, "fifo.json")
	if os.Symlink(write("target.json", valid), link) != nil || syscall.Mkfifo(fifo, 0o600) != nil {
		t.Fatal("could not prepare a symlink and a FIFO")
	}
	for _, path := range []string{link, fifo, dir} {
		if _, err := readInfluxConfig(path); err == nil || err.Error() != "not_regular_file" {
			t.Errorf("%s: %v", filepath.Base(path), err)
		}
	}
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	for _, path := range []string{link, write("leaky.json", `{"endpoint":"https://writer:PRIVATE@metrics.example.org/write","database":"PRIVATE"}`)} {
		if OpenInflux(path, logger) != nil {
			t.Fatal("invalid settings enabled the metrics")
		}
	}
	if OpenInflux(filepath.Join(dir, "missing.json"), logger) != nil || strings.Count(logs.String(), "\n") != 2 ||
		strings.Contains(logs.String(), "PRIVATE") || strings.Contains(logs.String(), "example.org") || strings.Contains(logs.String(), "writer") {
		t.Fatalf("logs=%s", logs.String())
	}
}

// One point per opening and one for the delivery counts, each with its own
// nanosecond even when the clock does not move.
func TestInfluxLinesGiveEveryPointItsOwnTime(t *testing.T) {
	sink := newInflux(influxConfig{Endpoint: "https://metrics.example.org/write", Database: "pandbox_metrics"},
		newInfluxClient(nil), slog.New(slog.DiscardHandler))
	sink.now = func() time.Time { return time.Unix(0, 1000) }
	got := string(sink.lines(Batch{Completed: 3, Dropped: 1, Samples: []Sample{
		{Entry: "sidebar", Outcome: "shown", ElapsedMS: 900, ConversationMS: 80, HistoryRequestMS: 81, HistoryMS: 640},
		{Entry: "sidebar", Outcome: "timeout", ElapsedMS: 0, ConversationMS: -1, HistoryRequestMS: -1, HistoryMS: -1},
		{Entry: "sidebar", Outcome: "timeout", ElapsedMS: 60000, ConversationMS: 70, HistoryRequestMS: 72, HistoryMS: -1},
	}}))
	want := "pandbox_feed_open,entry=sidebar,outcome=shown elapsed_ms=900i,shown_ms=900i,conversation_ms=80i,history_request_ms=81i," +
		"history_ms=640i,history_wait_ms=1i,history_fetch_ms=559i,render_ms=260i 1000\n" +
		"pandbox_feed_open,entry=sidebar,outcome=timeout elapsed_ms=0i 1001\n" +
		"pandbox_feed_open,entry=sidebar,outcome=timeout elapsed_ms=60000i,conversation_ms=70i,history_request_ms=72i,history_wait_ms=2i 1002\n" +
		"pandbox_feed_open_delivery completed=3i,dropped=1i 1003\n"
	if got != want {
		t.Fatalf("lines:\n%s\nwant:\n%s", got, want)
	}
}

// The write is one POST to the exact path with db and ns precision and the
// operator's Basic Auth. A redirect is not followed, and the warning about
// the failed write carries only the status.
func TestInfluxWritesOnceWithoutFollowingRedirects(t *testing.T) {
	type write struct {
		method, path, query, user, password, body string
	}
	writes := make(chan write, 4)
	var redirected atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			redirected.Store(true)
			return
		}
		body, _ := io.ReadAll(r.Body)
		user, password, _ := r.BasicAuth()
		writes <- write{r.Method, r.URL.Path, r.URL.RawQuery, user, password, string(body)}
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	var logs bytes.Buffer
	sink := newInflux(influxConfig{Endpoint: server.URL + "/write", Database: "pandbox_metrics", Username: "writer", Password: "PRIVATE_PASSWORD"},
		newInfluxClient(server.Client().Transport), slog.New(slog.NewJSONHandler(&logs, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { sink.Run(ctx); close(done) }()
	sink.Record(Batch{})
	sample := Sample{Entry: "sidebar", Outcome: "error", ElapsedMS: 5, ConversationMS: -1, HistoryRequestMS: -1, HistoryMS: -1}
	sink.Record(Batch{Completed: 1, Samples: []Sample{sample}})
	sink.Record(Batch{Completed: 1})
	for index := range 2 {
		select {
		case got := <-writes:
			lines := strings.Count(got.body, "\n")
			if got.method != http.MethodPost || got.path != "/write" || got.query != "db=pandbox_metrics&precision=ns" ||
				got.user != "writer" || got.password != "PRIVATE_PASSWORD" || lines != 2-index {
				t.Fatalf("write %d: %+v", index, got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no write")
		}
	}
	cancel()
	<-done
	if redirected.Load() || len(writes) != 0 {
		t.Fatal("followed a redirect or wrote an empty batch")
	}
	if !strings.Contains(logs.String(), `"http_status":307`) || strings.Count(logs.String(), "\n") != 1 ||
		strings.Contains(logs.String(), "PRIVATE") || strings.Contains(logs.String(), "writer") || strings.Contains(logs.String(), "127.0.0.1") {
		t.Fatalf("logs=%s", logs.String())
	}
}

// A stalled server never makes Record wait; ending the Manager ends the
// writer even while a request hangs.
func TestInfluxRecordNeverWaitsForAStalledServer(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
	}))
	defer server.Close()
	defer close(release)
	sink := newInflux(influxConfig{Endpoint: server.URL + "/write", Database: "pandbox_metrics"},
		newInfluxClient(server.Client().Transport), slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { sink.Run(ctx); close(done) }()
	start := time.Now()
	for range influxQueueBatches * 4 {
		sink.Record(Batch{Completed: 1})
	}
	if time.Since(start) > time.Second {
		t.Fatal("Record waited for the server")
	}
	// Cancel only once a write is really in flight.
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("no write reached the server")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the writer outlived its context")
	}
}

type refusedTransport struct{ calls atomic.Int32 }

func (t *refusedTransport) RoundTrip(*http.Request) (*http.Response, error) {
	t.calls.Add(1)
	return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
}

// A write that never reaches the server is explained by its classified cause
// once per failing stretch, never by the error text with its address. A write
// cut short by the Manager stopping is not logged.
func TestInfluxWriteFailureNamesItsCauseOnce(t *testing.T) {
	config := influxConfig{Endpoint: "https://metrics.example.org/write", Database: "pandbox_metrics", Username: "writer", Password: "PRIVATE_PASSWORD"}
	var logs bytes.Buffer
	transport := &refusedTransport{}
	sink := newInflux(config, newInfluxClient(transport), slog.New(slog.NewJSONHandler(&logs, nil)))
	batch := Batch{Completed: 1}
	sink.send(context.Background(), batch)
	sink.send(context.Background(), batch)
	output := logs.String()
	if transport.calls.Load() != 2 || strings.Count(output, "\n") != 1 || !strings.Contains(output, `"error_code":"ECONNREFUSED"`) ||
		!strings.Contains(output, `"http_status":0`) || !strings.Contains(output, `"event":"feed_open_metrics_failed"`) {
		t.Fatalf("calls=%d logs=%s", transport.calls.Load(), output)
	}
	for _, secret := range []string{"PRIVATE", "writer", "example.org", "connection refused"} {
		if strings.Contains(output, secret) {
			t.Fatalf("leaked %q: %s", secret, output)
		}
	}
	logs.Reset()
	stopped := newInflux(config, newInfluxClient(&refusedTransport{}), slog.New(slog.NewJSONHandler(&logs, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	stopped.send(ctx, batch)
	if logs.Len() != 0 {
		t.Fatalf("a stopped write was logged: %s", logs.String())
	}
}

func TestHTTPMinuteSeparatesStreamsAndKeepsExactCounts(t *testing.T) {
	s := &Influx{now: time.Now}
	for i, ms := range []time.Duration{3001, 250, 251, 1000, 1001, 3000, 1, 2, 3, 4} {
		s.RecordHTTP("limits", 200, time.Duration(i+1)*time.Microsecond, ms*time.Millisecond, int64(i+1))
	}
	s.RecordHTTP("events", 200, time.Millisecond, 24*time.Minute, 10)
	s.RecordHTTP("limits", 503, time.Millisecond, time.Millisecond, 0)
	s.RecordHTTP("PRIVATE", 404, time.Millisecond, time.Millisecond, 0)
	lines := string(s.httpLines())
	for _, want := range []string{
		"pandbox_http,group=limits,outcome=2xx count=10i,bytes_sum=55i,bytes_max=10i,over_250_ms=5i,over_1000_ms=3i,over_3000_ms=1i,first_ms_p50=0.005,first_ms_p90=0.009,first_ms_max=0.010,total_ms_p50=250.000,total_ms_p90=3000.000,total_ms_max=3001.000",
		"pandbox_http,group=limits,outcome=5xx count=1i",
		"pandbox_stream,group=events,outcome=2xx count=1i",
		"pandbox_http,group=other,outcome=4xx count=1i",
	} {
		if !strings.Contains(lines, want) {
			t.Fatalf("missing %q in %q", want, lines)
		}
	}
	if strings.Contains(lines, "PRIVATE") || len(s.httpLines()) != 0 {
		t.Fatal("leaked a label or repeated a minute")
	}
	for range 1024 {
		s.RecordHTTP("tools", 200, time.Second, 4*time.Second, 10)
	}
	if len(s.http.groups[route{"tools", 2}].first) != percentileSamples {
		t.Fatal("unbounded samples")
	}
	if lines := string(s.httpLines()); !strings.Contains(lines, "count=1024i,bytes_sum=10240i,bytes_max=10i,over_250_ms=1024i,over_1000_ms=1024i,over_3000_ms=1024i") {
		t.Fatal(lines)
	}
}

func TestBrowserTimingAllowsOnlyKnownGroupsAndNumbers(t *testing.T) {
	var raw []json.RawMessage
	if err := json.Unmarshal([]byte(`[
 {"group":"main","outcome":"cache","first_ms":0,"total_ms":3,"bytes":0},
 {"group":"document","outcome":"network","first_ms":6,"total_ms":5},
 {"group":"ready","outcome":"ready","total_ms":101},
 {"group":"workspace","outcome":"disconnect"},
 {"group":"events","outcome":"disconnect","url":"PRIVATE"},
 {"group":"auth","outcome":"PRIVATE","total_ms":55},
 {"group":"PRIVATE","outcome":"2xx","total_ms":1},
 {"group":"voice","outcome":"2xx","total_ms":-1},
 {"group":"tools","outcome":"2xx","total_ms":1.2}
 ]`), &raw); err != nil {
		t.Fatal(err)
	}
	s := &Influx{now: time.Now}
	lines := string(s.lines(Batch{Browser: DecodeBrowser(raw), BrowserDropped: 5}))
	for _, want := range []string{"group=main,outcome=cache count=1i,total_ms=3i,first_ms=0i,bytes=0i", "group=ready,outcome=ready count=1i,total_ms=101i", "group=workspace,outcome=disconnect count=1i", "pandbox_browser_delivery sent=3i,dropped=5i"} {
		if !strings.Contains(lines, want) {
			t.Fatalf("missing %q in %q", want, lines)
		}
	}
	if strings.Count(lines, "\n") != 4 || strings.Contains(lines, "PRIVATE") {
		t.Fatal(lines)
	}
	for range maxBrowserSamples + 1 {
		raw = append(raw, raw[0])
	}
	if got := len(DecodeBrowser(raw[9:])); got != maxBrowserSamples {
		t.Fatal(got)
	}
	for _, entry := range []string{"sidebar", "home", "direct", "reload", "questions"} {
		samples := Decode([]json.RawMessage{json.RawMessage(`{"entry":"` + entry + `","outcome":"empty","elapsed_ms":12}`)})
		if !strings.Contains(string(s.lines(Batch{Samples: samples})), "entry="+entry+",outcome=empty") {
			t.Fatal(entry)
		}
	}
}
