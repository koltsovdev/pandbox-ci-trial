package feedopen

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
)

// InfluxConfigPath is where an operator may place InfluxDB v1 settings for
// the Manager, through the Manager's read-only metrics mount.
const InfluxConfigPath = "/run/pandbox-metrics/influx.json"

const (
	maxInfluxConfigBytes = 4096
	influxQueueBatches   = 64
	influxWriteTimeout   = 5 * time.Second
)

var influxDatabase = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

type influxConfig struct {
	Endpoint string `json:"endpoint"`
	Database string `json:"database"`
	Username string `json:"username"`
	Password string `json:"password"`
}

// invalidInflux names what is wrong with the settings without their values.
type invalidInflux string

func (reason invalidInflux) Error() string { return string(reason) }

// Influx writes feed openings to InfluxDB v1 from one goroutine. Record only
// queues: a slow or unreachable server never delays a browser request.
type Influx struct {
	http     httpMinute
	write    string
	username string
	password string
	client   *http.Client
	logger   *slog.Logger
	queue    chan Batch
	now      func() time.Time
	last     int64
	failing  bool
}

// OpenInflux reads the settings once at start. A missing file or an empty
// endpoint keeps feed opening timing off. Invalid settings keep it off too,
// with one warning that names the problem but no value. The result is nil
// when off.
func OpenInflux(path string, logger *slog.Logger) *Influx {
	config, err := readInfluxConfig(path)
	if err != nil {
		logger.Warn("Feed opening metrics are off: the InfluxDB settings are invalid",
			"event", "feed_open_metrics_invalid", "reason", err.Error())
		return nil
	}
	if config == nil {
		return nil
	}
	return newInflux(*config, newInfluxClient(nil), logger)
}

// The client never follows a redirect and gives up after a short timeout.
func newInfluxClient(transport http.RoundTripper) *http.Client {
	return &http.Client{Transport: transport, Timeout: influxWriteTimeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

func newInflux(config influxConfig, client *http.Client, logger *slog.Logger) *Influx {
	endpoint, _ := url.Parse(config.Endpoint)
	endpoint.RawQuery = url.Values{"db": {config.Database}, "precision": {"ns"}}.Encode()
	return &Influx{write: endpoint.String(), username: config.Username, password: config.Password,
		client: client, logger: logger, queue: make(chan Batch, influxQueueBatches), now: time.Now}
}

func readInfluxConfig(path string) (*influxConfig, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, invalidInflux("unreadable")
	}
	if !info.Mode().IsRegular() {
		return nil, invalidInflux("not_regular_file")
	}
	// O_NOFOLLOW and O_NONBLOCK keep a swapped symlink or FIFO from being
	// followed or from stalling the Manager's start.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, invalidInflux("unreadable")
	}
	defer file.Close()
	if opened, err := file.Stat(); err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, invalidInflux("not_regular_file")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxInfluxConfigBytes+1))
	if err != nil {
		return nil, invalidInflux("unreadable")
	}
	if len(data) > maxInfluxConfigBytes {
		return nil, invalidInflux("too_large")
	}
	var config influxConfig
	if strictDecode(data, &config) != nil {
		return nil, invalidInflux("malformed")
	}
	if strings.TrimSpace(config.Endpoint) == "" {
		return nil, nil
	}
	if !validInfluxEndpoint(config.Endpoint) {
		return nil, invalidInflux("endpoint_invalid")
	}
	if !influxDatabase.MatchString(config.Database) {
		return nil, invalidInflux("database_invalid")
	}
	if (config.Username == "" && config.Password != "") || !printable(config.Username) || !printable(config.Password) ||
		strings.Contains(config.Username, ":") {
		return nil, invalidInflux("credentials_invalid")
	}
	return &config, nil
}

// The endpoint is the exact HTTPS write path: no query, fragment or userinfo.
func validInfluxEndpoint(value string) bool {
	endpoint, err := url.Parse(value)
	return err == nil && printable(value) && endpoint.Scheme == "https" && endpoint.Host != "" && endpoint.Hostname() != "" &&
		endpoint.Opaque == "" && endpoint.User == nil && endpoint.RawQuery == "" && !endpoint.ForceQuery &&
		endpoint.Fragment == "" && !strings.Contains(value, "#")
}

func printable(value string) bool {
	if len(value) > 256 {
		return false
	}
	for _, r := range value {
		if r < 0x21 || r == 0x7f {
			return false
		}
	}
	return true
}

// Record queues one batch without waiting; a full queue loses it.
func (s *Influx) Record(batch Batch) {
	if len(batch.Browser) == 0 && batch.BrowserDropped == 0 && batch.Completed == 0 && batch.Dropped == 0 && len(batch.Samples) == 0 {
		return
	}
	select {
	case s.queue <- batch:
	default:
	}
}

// Run writes queued batches until ctx ends, one request at a time and
// without retries.
func (s *Influx) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.FlushHTTP(ctx)
		case batch := <-s.queue:
			s.send(ctx, batch)
		}
	}
}

func (s *Influx) send(ctx context.Context, batch Batch) {
	s.writeLines(ctx, s.lines(batch))
}

func (s *Influx) writeLines(ctx context.Context, body []byte) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.write, bytes.NewReader(body))
	if err != nil {
		return
	}
	request.Header.Set("Content-Type", "text/plain; charset=utf-8")
	if s.username != "" {
		request.SetBasicAuth(s.username, s.password)
	}
	status := 0
	response, err := s.client.Do(request)
	if err == nil {
		status = response.StatusCode
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		_ = response.Body.Close()
	}
	failed := status < 200 || status > 299
	// The cause is classified, never its text, which can carry the address.
	if failed && !s.failing && ctx.Err() == nil {
		attrs := append([]slog.Attr{slog.String("event", "feed_open_metrics_failed"), slog.Int("http_status", status)},
			diagnostics.ErrorAttrs(err)...)
		s.logger.LogAttrs(ctx, slog.LevelWarn, "Feed opening metrics could not be written", attrs...)
	}
	s.failing = failed
}

// lines renders one batch as line protocol: a point per opening and one for
// the delivery counts. Every point has its own nanosecond.
func (s *Influx) lines(batch Batch) []byte {
	var body bytes.Buffer
	s.browserLines(&body, batch)
	if len(batch.Samples) == 0 && batch.Completed == 0 && batch.Dropped == 0 {
		return body.Bytes()
	}
	for _, sample := range batch.Samples {
		fields := []string{"elapsed_ms=" + strconv.FormatInt(sample.ElapsedMS, 10) + "i"}
		add := func(name string, value int64) {
			fields = append(fields, name+"="+strconv.FormatInt(value, 10)+"i")
		}
		shown := sample.Outcome == "shown"
		if shown {
			add("shown_ms", sample.ElapsedMS)
		}
		for _, stage := range []struct {
			name  string
			value int64
		}{{"conversation_ms", sample.ConversationMS}, {"history_request_ms", sample.HistoryRequestMS}, {"history_ms", sample.HistoryMS}} {
			if stage.value >= 0 {
				add(stage.name, stage.value)
			}
		}
		if sample.ConversationMS >= 0 && sample.HistoryRequestMS >= 0 {
			add("history_wait_ms", sample.HistoryRequestMS-sample.ConversationMS)
		}
		if sample.HistoryRequestMS >= 0 && sample.HistoryMS >= 0 {
			add("history_fetch_ms", sample.HistoryMS-sample.HistoryRequestMS)
		}
		if shown && sample.HistoryMS >= 0 {
			add("render_ms", sample.ElapsedMS-sample.HistoryMS)
		}
		body.WriteString("pandbox_feed_open,entry=" + sample.Entry + ",outcome=" + sample.Outcome + " " + strings.Join(fields, ",") +
			" " + strconv.FormatInt(s.stamp(), 10) + "\n")
	}
	body.WriteString("pandbox_feed_open_delivery completed=" + strconv.FormatInt(batch.Completed, 10) +
		"i,dropped=" + strconv.FormatInt(batch.Dropped, 10) + "i " + strconv.FormatInt(s.stamp(), 10) + "\n")
	return body.Bytes()
}

func (s *Influx) stamp() int64 {
	now := s.now().UnixNano()
	if now <= s.last {
		now = s.last + 1
	}
	s.last = now
	return now
}
