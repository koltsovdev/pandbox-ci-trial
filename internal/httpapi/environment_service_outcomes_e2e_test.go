//go:build e2e

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/containerd/errdefs"
	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	dockerRuntime "github.com/koltsovdev/pandbox/internal/runtime/docker"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
	terminalDomain "github.com/koltsovdev/pandbox/internal/terminal"
	"github.com/koltsovdev/pandbox/internal/tools"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	systemtypes "github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"
)

const (
	// ownerMongoVersion is the owner's pin. MongoDB 8.x exits at startup on
	// Linux 6.19 through 7.0.13 (see currentMongoReplicaVersion).
	ownerMongoVersion = "8.0.29"
	// fixtureRedisVersion is the Redis pin of the family's other profiles.
	fixtureRedisVersion = "7.4.6"
	// outageRedisVersion is an exact Redis release no other case of this
	// family uses. The Worker and the controller share one runtime, so the
	// outage proxy refuses only this digest and they keep every other image.
	outageRedisVersion = "7.4.5"
)

// serviceImageOutageProxy forwards the environment family's one runtime, the
// Manager's controller and the Worker's service image prefetch, to the job's
// Engine unchanged. While it is armed with one image digest it answers that
// digest's inspection with 404 and its pull with a registry error, as an
// Engine without the image and without registry access would. Only those two
// requests for that digest change; the Engine, its image cache and its
// registry access are not touched, and nothing else uses this proxy.
type serviceImageOutageProxy struct {
	host        string
	digest      atomic.Value
	inspects    atomic.Int32
	pulls       atomic.Int32
	forwarded   atomic.Int64
	proxyErrors atomic.Int32
	forward     *httputil.ReverseProxy
}

func newServiceImageOutageProxy(t *testing.T) *serviceImageOutageProxy {
	t.Helper()
	engine, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Close() })
	dial := engine.Dialer()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) }}
	t.Cleanup(transport.CloseIdleConnections)
	proxy := &serviceImageOutageProxy{}
	proxy.digest.Store("")
	proxy.forward = &httputil.ReverseProxy{
		Director: func(request *http.Request) {
			request.URL.Scheme = "http"
			request.URL.Host = "docker"
			request.Host = "docker"
		},
		Transport:     transport,
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			proxy.proxyErrors.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		},
	}
	server := httptest.NewServer(proxy)
	t.Cleanup(func() {
		// A stream the runtime left open must not hold the cleanup.
		server.CloseClientConnections()
		server.Close()
	})
	proxy.host = "tcp://" + strings.TrimPrefix(server.URL, "http://")
	return proxy
}

// openRuntime opens a runtime whose Engine client goes through the proxy. The
// runtime reads its endpoint once, when opened, and the variables are restored
// at once: the Tools builder, the fixture's own Engine clients and every other
// client keep the Engine socket.
func (p *serviceImageOutageProxy) openRuntime(installationID string) (*dockerRuntime.Runtime, error) {
	restore := dockerEndpointForOpen(p.host)
	defer restore()
	return dockerRuntime.Open(installationID, slog.Default())
}

func dockerEndpointForOpen(host string) func() {
	saved := map[string]*string{}
	for _, name := range []string{"DOCKER_HOST", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH"} {
		if value, ok := os.LookupEnv(name); ok {
			saved[name] = &value
		} else {
			saved[name] = nil
		}
		_ = os.Unsetenv(name)
	}
	_ = os.Setenv("DOCKER_HOST", host)
	return func() {
		for name, value := range saved {
			if value == nil {
				_ = os.Unsetenv(name)
			} else {
				_ = os.Setenv(name, *value)
			}
		}
	}
}

func (p *serviceImageOutageProxy) arm(digest string) { p.digest.Store(digest) }
func (p *serviceImageOutageProxy) restore()          { p.digest.Store("") }

func (p *serviceImageOutageProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	digest, _ := p.digest.Load().(string)
	switch {
	case digest != "" && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/images/") &&
		strings.HasSuffix(r.URL.Path, "/json") && strings.Contains(r.URL.Path, digest):
		p.inspects.Add(1)
		writeEngineError(w, http.StatusNotFound, "No such image: "+digest)
	case digest != "" && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/images/create") &&
		r.URL.Query().Get("tag") == digest:
		p.pulls.Add(1)
		writeEngineError(w, http.StatusInternalServerError, `Get "https://registry-1.docker.io/v2/": registry unreachable (refused by the environment fixture)`)
	default:
		p.forwarded.Add(1)
		p.forward.ServeHTTP(w, r)
	}
}

func writeEngineError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": message})
}

// serviceOutcomeStand is the environment family's real stack, seen through
// its public API, its store and the job's Engine.
type serviceOutcomeStand struct {
	ctx            context.Context
	baseURL, token string
	store          *mongodb.Store
	runtime        *dockerRuntime.Runtime
	engine         *client.Client
	installationID string
	info           systemtypes.Info
	definition     environment.Definition
	outage         *serviceImageOutageProxy
	remove         func(session.Record, ...string)
	execService    func(session.Record, string, []string) string
}

func exactService(id, version, mode string) environment.ServiceChoice {
	return environment.ServiceChoice{ID: id, Selector: environment.Selector{Kind: environment.SelectExact, Version: version}, MongoMode: mode}
}

// readyProfile creates a profile with the family's tools and the given
// services, and waits until it is admitted.
func (s serviceOutcomeStand) readyProfile(t *testing.T, name string, services ...environment.ServiceChoice) environment.Profile {
	t.Helper()
	definition := s.definition
	definition.Services = services
	var created struct {
		Profile environment.Profile `json:"profile"`
	}
	decodeResponse(t, apiRequest(t, s.baseURL, s.token, http.MethodPost, "/v1/environment-profiles", "", map[string]any{"name": name, "definition": definition}, http.StatusCreated), &created)
	deadline := time.Now().Add(90 * time.Second)
	for {
		current, err := s.store.EnvironmentProfileForAdmission(s.ctx, "owner", created.Profile.ID)
		if err != nil {
			t.Fatal(err)
		}
		profile := current.PublicAt(time.Now().UTC())
		if profile.Status == "ready" && profile.Ready != nil {
			return profile
		}
		if profile.Status == "failed" || time.Now().After(deadline) {
			t.Fatalf("profile %q was not admitted: status=%s failure=%s", name, profile.Status, profile.Failure)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func frozenService(t *testing.T, profile environment.Profile, id string) environment.Service {
	t.Helper()
	for _, service := range profile.Ready.Services {
		if service.ID == id {
			if !strings.Contains(service.Image, "@sha256:") || !strings.HasPrefix(service.PlatformDigest, "sha256:") {
				t.Fatalf("%s is not frozen to a digest: %+v", id, service)
			}
			return service
		}
	}
	t.Fatalf("the admitted release has no %s", id)
	return environment.Service{}
}

func sessionCreateBody(profile environment.Profile, key string) map[string]any {
	return map[string]any{"profile_id": profile.ID, "profile_revision": profile.Revision, "capabilities": []string{},
		"initial_terminal": map[string]any{"operation_id": "initial-" + key, "title": "Terminal",
			"argv": []string{"/bin/bash", "--noprofile", "--norc", "-i"}, "working_dir": "/workspace/repo", "environment": []string{}}}
}

// openSandbox sends Create with an Idempotency-Key, hands the accepted ID to
// accepted, and waits until the sandbox is ready for work.
func (s serviceOutcomeStand) openSandbox(t *testing.T, profile environment.Profile, key string, accepted func(string)) session.Record {
	t.Helper()
	var result struct {
		Session session.Record `json:"session"`
	}
	decodeResponse(t, apiRequestOneOf(t, s.baseURL, s.token, http.MethodPost, "/v1/sessions", key, sessionCreateBody(profile, key), http.StatusAccepted, http.StatusCreated), &result)
	if accepted != nil {
		accepted(result.Session.ID)
	}
	// A cold pull of the owner's MongoDB image happens inside this wait.
	deadline := time.Now().Add(3 * time.Minute)
	for {
		record, err := s.store.SessionByID(s.ctx, result.Session.ID)
		if err != nil {
			t.Fatal(err)
		}
		if record.IsReadyForWork() {
			if record.Environment == nil || record.Environment.EnvironmentFingerprint != profile.Ready.EnvironmentFingerprint || record.ContainerID == "" {
				t.Fatalf("sandbox did not freeze the admitted release: %+v", record.Environment)
			}
			return record
		}
		if record.Status == session.StateFailed || time.Now().After(deadline) {
			t.Fatalf("sandbox did not open: status=%s failure=%s services=%+v", record.Status, record.Failure, record.Lifecycle.Provision.Spec.ServiceSteps)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// replay sends the same Create again and must get the same sandbox.
func (s serviceOutcomeStand) replay(t *testing.T, profile environment.Profile, key string, want session.Record) {
	t.Helper()
	var result struct {
		Session session.Record `json:"session"`
	}
	decodeResponse(t, apiRequestOneOf(t, s.baseURL, s.token, http.MethodPost, "/v1/sessions", key, sessionCreateBody(profile, key), http.StatusOK, http.StatusAccepted, http.StatusCreated), &result)
	if result.Session.ID != want.ID {
		t.Fatalf("replayed Create returned sandbox %s, want %s", result.Session.ID, want.ID)
	}
}

// workspaces lists this sandbox's workspace containers on the Engine.
func (s serviceOutcomeStand) workspaces(t *testing.T, id string) []string {
	t.Helper()
	listed, err := s.engine.ContainerList(s.ctx, client.ContainerListOptions{All: true, Filters: make(client.Filters).
		Add("label", "io.pandbox.session-id="+id).Add("label", "io.pandbox.role=workspace")})
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(listed.Items))
	for _, item := range listed.Items {
		ids = append(ids, item.ID)
	}
	return ids
}

func (s serviceOutcomeStand) oneWorkspace(t *testing.T, record session.Record) {
	t.Helper()
	if ids := s.workspaces(t, record.ID); len(ids) != 1 || ids[0] != record.ContainerID {
		t.Fatalf("sandbox %s has workspace containers %v, want only %s", record.ID, ids, record.ContainerID)
	}
}

func (s serviceOutcomeStand) sessionView(t *testing.T, id string) session.Record {
	t.Helper()
	var body struct {
		Session session.Record `json:"session"`
	}
	decodeResponse(t, apiRequest(t, s.baseURL, s.token, http.MethodGet, "/v1/sessions/"+id, "", nil, http.StatusOK), &body)
	return body.Session
}

func serviceView(record session.Record, id string) session.ServiceProjection {
	for _, service := range record.Services {
		if service.ID == id {
			return service
		}
	}
	return session.ServiceProjection{}
}

// awaitService reads the session through its API until the service matches.
func (s serviceOutcomeStand) awaitService(t *testing.T, id, service, what string, match func(session.ServiceProjection) bool) session.ServiceProjection {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		current := serviceView(s.sessionView(t, id), service)
		if match(current) {
			return current
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: %s did not become %s: %+v (%+v)", id, service, what, current, current.StartFailure)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// awaitProfileImage reads the profile through its API until the service image
// matches: the Worker's image fact and the viewer's last start of this release.
func (s serviceOutcomeStand) awaitProfileImage(t *testing.T, profileID, service, what string, match func(environment.ServiceImageStatus) bool) environment.ServiceImageStatus {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		var body struct {
			Profile environment.Profile `json:"profile"`
		}
		decodeResponse(t, apiRequest(t, s.baseURL, s.token, http.MethodGet, "/v1/environment-profiles/"+profileID, "", nil, http.StatusOK), &body)
		var current environment.ServiceImageStatus
		for _, image := range body.Profile.ServiceImages {
			if image.ID == service {
				current = image
			}
		}
		if match(current) {
			return current
		}
		if time.Now().After(deadline) {
			t.Fatalf("profile %s: %s image is not %s: %+v (last start %+v)", profileID, service, what, current, current.LastStart)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func (s serviceOutcomeStand) serviceContainer(t *testing.T, id, service string) (container.InspectResponse, bool) {
	t.Helper()
	inspected, err := s.engine.ContainerInspect(s.ctx, "pandbox-"+id+"-"+service, client.ContainerInspectOptions{})
	if errdefs.IsNotFound(err) {
		return container.InspectResponse{}, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return inspected.Container, true
}

func (s serviceOutcomeStand) workspaceRun(t *testing.T, record session.Record, script string) string {
	t.Helper()
	result, err := appRuntime.RunManaged(s.ctx, s.runtime, record.RuntimeIdentity(), appRuntime.RunRequest{Argv: []string{"/bin/bash", "-ceu", script},
		WorkingDir: "/workspace/repo", Timeout: 20 * time.Second})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("workspace command %q: result=%+v err=%v", script, result, err)
	}
	return string(result.Stdout)
}

// pong sends PING to the sandbox's Redis from inside the workspace.
func (s serviceOutcomeStand) pong(t *testing.T, record session.Record) string {
	t.Helper()
	return s.workspaceRun(t, record, `exec 3<>/dev/tcp/redis/6379; printf 'PING\r\n' >&3; IFS= read -r -t 5 reply <&3; printf '%s' "${reply%$'\r'}"`)
}

// facts reads the agent's environment facts, which the sandbox published with
// its workspace and never rewrites.
func (s serviceOutcomeStand) facts(t *testing.T, record session.Record) map[string]appRuntime.ContextService {
	t.Helper()
	var published struct {
		Services []appRuntime.ContextService `json:"services"`
	}
	if err := json.Unmarshal([]byte(s.workspaceRun(t, record, "cat /run/pandbox/environment.json")), &published); err != nil {
		t.Fatal(err)
	}
	facts := map[string]appRuntime.ContextService{}
	for _, service := range published.Services {
		facts[service.ID] = service
	}
	return facts
}

// initialTerminalOpens attaches to the Terminal that Create asked for, found
// by its operation among the sandbox's public Terminals, and runs a command in
// its shell. The Manager opens that Terminal after the sandbox is ready for
// work and records it as starting before the runtime open, so the bounded wait
// is for that exact public Terminal to be running. An ended or rejected open
// fails at once with its recorded reason.
func (s serviceOutcomeStand) initialTerminalOpens(t *testing.T, record session.Record, key string) (string, time.Duration) {
	t.Helper()
	operation := "initial-" + key
	started := time.Now()
	deadline := started.Add(time.Minute)
	var durable terminalDomain.Record
	for {
		found, err := s.store.TerminalByOperation(s.ctx, record.ID, operation)
		if err != nil && !errors.Is(err, terminalDomain.ErrNotFound) {
			t.Fatalf("the initial Terminal of operation %s: %v", operation, err)
		}
		if err == nil && (found.State == terminalDomain.StateEnded || found.OpenOutcome == terminalDomain.OpenOutcomeRejectedBeforeAcceptance) {
			t.Fatalf("the initial Terminal of operation %s did not open: state=%s end_reason=%s open_outcome=%s open_error=%s/%s: %s",
				operation, found.State, found.EndReason, found.OpenOutcome, found.OpenErrorCode, found.OpenErrorReason, found.OpenErrorMessage)
		}
		public := terminalDomain.State("absent")
		if err == nil {
			var listed struct {
				Terminals []terminalDomain.Record `json:"terminals"`
			}
			decodeResponse(t, apiRequest(t, s.baseURL, s.token, http.MethodGet, "/v1/sessions/"+record.ID+"/terminals?include_closed=false", "", nil, http.StatusOK), &listed)
			for _, terminal := range listed.Terminals {
				if terminal.ID == found.ID {
					public = terminal.State
				}
			}
			if public == terminalDomain.StateRunning {
				durable = found
				break
			}
		}
		if time.Now().After(deadline) {
			// The fixture discards the terminal service's log, so the
			// records are the only evidence of the open.
			state, outcome := terminalDomain.State("absent"), ""
			if err == nil {
				state, outcome = found.State, found.OpenOutcome
			}
			t.Fatalf("the initial Terminal of operation %s was not running within 1 minute: durable state=%s open_outcome=%q open_error=%s/%s: %s public state=%s",
				operation, state, outcome, found.OpenErrorCode, found.OpenErrorReason, found.OpenErrorMessage, public)
		}
		time.Sleep(250 * time.Millisecond)
	}
	waited := time.Since(started)
	url := "ws" + strings.TrimPrefix(s.baseURL, "http") + "/v1/terminals/" + durable.ID + "/attach?client_id=service-outcome-" + key + "&intent=attach&access=control"
	socket, _, err := websocket.Dial(s.ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": []string{"Bearer " + s.token}}, Subprotocols: []string{terminalSubprotocol}})
	if err != nil {
		t.Fatal(err)
	}
	defer socket.CloseNow()
	waitTerminalReady(t, s.ctx, socket, "")
	// The typed line echoes "initial-%s"; only the shell's output joins the words.
	if err := socket.Write(s.ctx, websocket.MessageBinary, []byte("printf 'initial-%s\\n' terminal-ok\n")); err != nil {
		t.Fatal(err)
	}
	waitTerminalText(t, s.ctx, socket, "initial-terminal-ok")
	return durable.ID, waited
}

func (s serviceOutcomeStand) retry(t *testing.T, id, service string) {
	t.Helper()
	apiRequest(t, s.baseURL, s.token, http.MethodPost, "/v1/sessions/"+id+"/services/"+service+"/retry", "", nil, http.StatusAccepted).Body.Close()
}

func (s serviceOutcomeStand) stored(t *testing.T, id string) session.Record {
	t.Helper()
	record, err := s.store.SessionByID(s.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

// serviceEventWatch reads the Engine's start and exit events of this
// installation's service containers. Armed with one exact container name, it
// kills that container's first start and no other.
type serviceEventWatch struct {
	engine  *client.Client
	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}
	mu      sync.Mutex
	seen    []events.Message
	target  string
	killed  string
	killErr error
	err     error
}

// watchServiceEvents returns once the Engine has accepted the subscription,
// so every later start and exit of this installation's services is seen.
func (s serviceOutcomeStand) watchServiceEvents(t *testing.T) *serviceEventWatch {
	t.Helper()
	ctx, cancel := context.WithCancel(s.ctx)
	stream := s.engine.Events(ctx, client.EventsListOptions{Filters: make(client.Filters).
		Add("type", "container").Add("event", "start").Add("event", "die").
		Add("label", "io.pandbox.installation-id="+s.installationID).Add("label", "io.pandbox.role=service")})
	watch := &serviceEventWatch{engine: s.engine, ctx: ctx, cancel: cancel, done: make(chan struct{})}
	go watch.run(stream)
	t.Cleanup(watch.close)
	return watch
}

func (w *serviceEventWatch) run(stream client.EventsResult) {
	defer close(w.done)
	for {
		select {
		case message := <-stream.Messages:
			w.mu.Lock()
			w.seen = append(w.seen, message)
			w.killPending()
			w.mu.Unlock()
		case err := <-stream.Err:
			w.mu.Lock()
			if w.ctx.Err() == nil {
				w.err = fmt.Errorf("Engine events ended: %v", err)
			}
			w.mu.Unlock()
			return
		}
	}
}

// killFirstStart arms the watch with one exact container name. A start
// already seen is killed at once.
func (w *serviceEventWatch) killFirstStart(name string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.target = name
	w.killPending()
}

func (w *serviceEventWatch) killPending() {
	if w.target == "" || w.killed != "" {
		return
	}
	for _, message := range w.seen {
		if message.Action != events.ActionStart || message.Actor.Attributes["name"] != w.target {
			continue
		}
		ctx, cancel := context.WithTimeout(w.ctx, 10*time.Second)
		_, w.killErr = w.engine.ContainerKill(ctx, message.Actor.ID, client.ContainerKillOptions{Signal: "KILL"})
		cancel()
		w.killed = message.Actor.ID
		return
	}
}

// exitCode is the exit code the Engine reported for that container.
func (w *serviceEventWatch) exitCode(t *testing.T, id string) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		w.mu.Lock()
		for _, message := range w.seen {
			if message.Action == events.ActionDie && message.Actor.ID == id {
				code := message.Actor.Attributes["exitCode"]
				w.mu.Unlock()
				return code
			}
		}
		err := w.err
		w.mu.Unlock()
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("no Engine exit event for %s: %v", id, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (w *serviceEventWatch) close() {
	w.cancel()
	<-w.done
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// runServiceStartFailureE2E is the owner's case on the job's real Engine:
// MongoDB 8.0.29 beside a healthy Redis. The sandbox opens, MongoDB is
// shown as exited with the Engine's own exit code in the three views, and
// Retry replaces its container in the same sandbox. Where 8.0.29 starts, the
// owner's case cannot occur here; that is reported, and the named fixture
// service_killed_at_first_start runs instead. Any other outcome fails.
func runServiceStartFailureE2E(t *testing.T, s serviceOutcomeStand) {
	if s.info.KernelVersion == "" {
		t.Fatal("the Engine did not report its kernel")
	}
	profile := s.readyProfile(t, "Owner pin MongoDB "+ownerMongoVersion, exactService("mongo", ownerMongoVersion, "standalone"), exactService("redis", fixtureRedisVersion, ""))
	watch := s.watchServiceEvents(t)
	const key = "owner-mongo-pin"
	record := s.openSandbox(t, profile, key, nil)
	mongo := serviceView(s.sessionView(t, record.ID), "mongo")
	switch {
	case mongo.State == "degraded" && mongo.StartFailure != nil && mongo.StartFailure.Stage == session.ServiceExited:
		checkServiceStartFailure(t, s, startFailureCase{name: "owner_pin_exited", profile: profile, record: record, key: key, watch: watch})
	case mongo.State == "ready" && mongo.StartFailure == nil:
		t.Logf("PANDBOX_SERVICE_OWNER_PIN_STARTED version=%s kernel=%s platform=%s/%s: the owner's exit does not occur on this host; the named fixture service_killed_at_first_start runs instead",
			ownerMongoVersion, s.info.KernelVersion, s.info.OSType, s.info.Architecture)
		watch.close()
		s.remove(record, "mongo", "redis")
		t.Run("service_killed_at_first_start", func(t *testing.T) { runServiceKilledAtFirstStartE2E(t, s, profile) })
	default:
		t.Fatalf("MongoDB %s neither exited at start nor became ready: state=%s failure=%+v", ownerMongoVersion, mongo.State, mongo.StartFailure)
	}
}

// runServiceKilledAtFirstStartE2E is a controlled failing sidecar for a host
// where the owner's pin starts: the stand kills that sandbox's MongoDB at its
// first start through the Engine API, so Docker reports exit 137. The exit is
// caused by the stand, not by MongoDB. The retried start is not killed.
func runServiceKilledAtFirstStartE2E(t *testing.T, s serviceOutcomeStand, profile environment.Profile) {
	watch := s.watchServiceEvents(t)
	const key = "service-killed-at-first-start"
	record := s.openSandbox(t, profile, key, func(id string) { watch.killFirstStart("pandbox-" + id + "-mongo") })
	watch.mu.Lock()
	killed, killErr := watch.killed, watch.killErr
	watch.mu.Unlock()
	if killed == "" || killErr != nil {
		t.Fatalf("the stand did not kill the first MongoDB start: container=%q err=%v", killed, killErr)
	}
	checkServiceStartFailure(t, s, startFailureCase{name: "service_killed_at_first_start", profile: profile, record: record, key: key, watch: watch, wantExit: 137, retryReady: true})
}

type startFailureCase struct {
	name       string
	profile    environment.Profile
	record     session.Record
	key        string
	watch      *serviceEventWatch
	wantExit   int
	retryReady bool
}

func checkServiceStartFailure(t *testing.T, s serviceOutcomeStand, c startFailureCase) {
	t.Helper()
	frozen := frozenService(t, c.profile, "mongo")
	s.replay(t, c.profile, c.key, c.record)
	s.oneWorkspace(t, c.record)
	terminal, terminalWait := s.initialTerminalOpens(t, c.record, c.key)
	first, ok := s.serviceContainer(t, c.record.ID, "mongo")
	if !ok || first.State == nil || first.State.Running || first.State.Status != "exited" || first.State.ExitCode == 0 ||
		c.wantExit != 0 && first.State.ExitCode != c.wantExit {
		t.Fatalf("MongoDB's first container did not exit with its own code: %+v", first.State)
	}
	exitCode := first.State.ExitCode
	if died := c.watch.exitCode(t, first.ID); died != strconv.Itoa(exitCode) {
		t.Fatalf("the Engine's exit event says %q, its inspection %d", died, exitCode)
	}
	// View 1: the session.
	view := s.sessionView(t, c.record.ID)
	failed, healthy := serviceView(view, "mongo"), serviceView(view, "redis")
	if !view.ReadyForWork || failed.State != "degraded" || failed.StartFailure == nil || failed.StartFailure.Stage != session.ServiceExited ||
		failed.StartFailure.ReasonCode != "service_exited" || failed.StartFailure.ExitCode == nil || *failed.StartFailure.ExitCode != exitCode ||
		healthy.State != "ready" || healthy.StartFailure != nil {
		t.Fatalf("session view: ready_for_work=%t mongo=%+v (%+v) redis=%+v", view.ReadyForWork, failed, failed.StartFailure, healthy)
	}
	// The workspace works and reaches its healthy sibling.
	if got := s.pong(t, c.record); got != "+PONG" {
		t.Fatalf("Redis from the workspace: %q", got)
	}
	s.workspaceRun(t, c.record, `test "$MONGO_URL" = mongodb://mongo:27017/pandbox; test "$REDIS_URL" = redis://redis:6379/0`)
	// View 2: the profile's image fact and the last start of this release.
	image := s.awaitProfileImage(t, c.profile.ID, "mongo", "available with this failed start", func(image environment.ServiceImageStatus) bool {
		mark := image.LastStart
		return image.Image == frozen.Image && image.State == tools.ServiceImageAvailable && mark != nil && mark.Outcome == session.ServiceStartFailed &&
			mark.Stage == session.ServiceExited && mark.ExitCode != nil && *mark.ExitCode == exitCode
	})
	// View 3: the agent's facts, a snapshot taken when the workspace was published.
	facts := s.facts(t, c.record)
	failedAt := failed.StartFailure.ObservedAt.UTC().Format(time.RFC3339)
	if facts["mongo"].State != "degraded" || facts["mongo"].ObservedAt != failedAt || facts["redis"].State != "ready" {
		t.Fatalf("agent facts: %+v, want mongo degraded at %s", facts, failedAt)
	}
	// Retry in the same sandbox replaces the container.
	before := s.stored(t, c.record.ID)
	s.retry(t, c.record.ID, "mongo")
	var retried session.ServiceProjection
	if c.retryReady {
		retried = s.awaitService(t, c.record.ID, "mongo", "ready", func(p session.ServiceProjection) bool { return p.State == "ready" && p.StartFailure == nil })
	} else {
		retried = s.awaitService(t, c.record.ID, "mongo", "exited again", func(p session.ServiceProjection) bool {
			return p.State == "degraded" && p.StartFailure != nil && p.StartFailure.ObservedAt.After(failed.StartFailure.ObservedAt)
		})
		if retried.StartFailure.Stage != session.ServiceExited || retried.StartFailure.ExitCode == nil {
			t.Fatalf("the retried MongoDB did not exit: %+v", retried.StartFailure)
		}
	}
	second, ok := s.serviceContainer(t, c.record.ID, "mongo")
	if !ok || second.ID == first.ID {
		t.Fatalf("Retry did not replace MongoDB's container: before=%s after=%s present=%t", first.ID, second.ID, ok)
	}
	after := s.stored(t, c.record.ID)
	if after.ID != before.ID || after.ContainerID != before.ContainerID {
		t.Fatalf("Retry changed the sandbox: %s/%s -> %s/%s", before.ID, before.ContainerID, after.ID, after.ContainerID)
	}
	s.oneWorkspace(t, after)
	if again := s.facts(t, c.record); again["mongo"] != facts["mongo"] {
		t.Fatalf("the agent facts were rewritten after Retry: %+v -> %+v", facts["mongo"], again["mongo"])
	}
	retryOutcome := "ready"
	if !c.retryReady {
		retryOutcome = "exited:" + strconv.Itoa(*retried.StartFailure.ExitCode)
	} else {
		if got := strings.TrimSpace(s.execService(c.record, "mongo", []string{"mongosh", "--quiet", "--eval", "db.runCommand({ping: 1}).ok"})); got != "1" {
			t.Fatalf("the retried MongoDB did not answer: %q", got)
		}
		retryOutcome = "ready:ping_ok"
	}
	t.Logf("PANDBOX_SERVICE_START_FAILURE_RECEIPT case=%s kernel=%s os=%q platform=%s/%s engine=%s mongo=%s image=%s platform_digest=%s exit=%d engine_exit_event=%d terminal=ready initial_terminal=%s terminal_wait=%s image_state=%s last_start=%s/%s/%d facts_observed_at=%s replay=same_sandbox workspaces=1 redis=+PONG session=%s workspace=%s mongo_container=%s->%s retry=%s facts_after_retry=unchanged",
		c.name, s.info.KernelVersion, s.info.OperatingSystem, s.info.OSType, s.info.Architecture, s.info.ServerVersion, frozen.Version, frozen.Image, frozen.PlatformDigest,
		exitCode, exitCode, terminal, terminalWait.Round(time.Millisecond), image.State, image.LastStart.Outcome, image.LastStart.Stage, *image.LastStart.ExitCode, failedAt,
		after.ID, shortID(after.ContainerID), shortID(first.ID), shortID(second.ID), retryOutcome)
	c.watch.close()
	s.remove(c.record, "mongo", "redis")
}

// runServiceImageOutageE2E: the registry cannot serve one exact Redis
// digest. The Worker's own prefetch of it reports the failure with its
// reason, the sandbox opens with Redis not started because its image could
// not be downloaded, and after the outage Retry in the same sandbox starts
// Redis, which answers PING.
func runServiceImageOutageE2E(t *testing.T, s serviceOutcomeStand) {
	if s.outage == nil {
		t.Fatal("the environment family's runtime is not behind the outage proxy")
	}
	// The digest Docker Hub lists for the exact version, read by the same
	// resolver the Worker freezes with, so the proxy is armed before the Worker
	// can see the profile.
	key := tools.ServiceConfig{Platform: "linux/amd64"}.ComponentKey("services", "redis")
	listed, err := tools.ServiceImageResolver{}.DiscoverComponentChunk(s.ctx, tools.ComponentCatalog{Key: key,
		Refresh: tools.CatalogRefresh{Continuation: tools.CatalogContinuation{Exact: outageRedisVersion}}}, time.Now().UTC())
	if err != nil || len(listed.Releases) != 1 || !strings.HasPrefix(listed.Releases[0].IndexDigest, "sha256:") {
		t.Fatalf("Redis %s on Docker Hub: %+v %v", outageRedisVersion, listed.Releases, err)
	}
	digest := listed.Releases[0].IndexDigest
	refused := "docker.io/library/redis@" + digest
	s.outage.arm(digest)
	defer s.outage.restore()
	profile := s.readyProfile(t, "Redis "+outageRedisVersion+" outage", exactService("mongo", currentMongoReplicaVersion, "standalone"), exactService("redis", outageRedisVersion, ""))
	if frozen := frozenService(t, profile, "redis"); frozen.Image != refused {
		t.Fatalf("the profile froze %s; the proxy refuses %s", frozen.Image, refused)
	}
	// The Worker's prefetch of that digest reports its own failure and has
	// scheduled its next attempt, all in one observation.
	prefetch := s.awaitProfileImage(t, profile.ID, "redis", "waiting for a scheduled download", func(image environment.ServiceImageStatus) bool {
		return image.Image == refused && image.State == tools.ServiceImageWaiting && image.ReasonCode == "service_image_unavailable" && image.Reason != "" &&
			image.ObservedAt != nil && image.NextAttemptAt != nil && image.NextAttemptAt.After(*image.ObservedAt)
	})
	workerInspects, workerPulls := s.outage.inspects.Load(), s.outage.pulls.Load()
	if workerInspects == 0 || workerPulls == 0 {
		t.Fatalf("the Worker's failure did not come from the refused digest: inspections=%d pulls=%d", workerInspects, workerPulls)
	}
	// The sandbox opens; Redis alone is not started.
	const sandboxKey = "redis-image-outage"
	record := s.openSandbox(t, profile, sandboxKey, nil)
	view := s.sessionView(t, record.ID)
	redis, mongo := serviceView(view, "redis"), serviceView(view, "mongo")
	if !view.ReadyForWork || redis.State != "degraded" || redis.StartFailure == nil || redis.StartFailure.Stage != session.ServiceNotStarted ||
		redis.StartFailure.ReasonCode != "service_image_unavailable" || mongo.State != "ready" {
		t.Fatalf("session view during the outage: ready_for_work=%t redis=%+v (%+v) mongo=%+v", view.ReadyForWork, redis, redis.StartFailure, mongo)
	}
	if _, exists := s.serviceContainer(t, record.ID, "redis"); exists {
		t.Fatal("a Redis container exists although its image could not be downloaded")
	}
	s.workspaceRun(t, record, `test "$REDIS_URL" = redis://redis:6379/0; test "$MONGO_URL" = mongodb://mongo:27017/pandbox`)
	// The outage ends; Retry in the same sandbox.
	before := s.stored(t, record.ID)
	s.outage.restore()
	s.retry(t, record.ID, "redis")
	s.awaitService(t, record.ID, "redis", "ready", func(p session.ServiceProjection) bool { return p.State == "ready" && p.StartFailure == nil })
	started, ok := s.serviceContainer(t, record.ID, "redis")
	if !ok || started.State == nil || !started.State.Running {
		t.Fatalf("Redis did not start after the outage: %+v", started.State)
	}
	if got := s.pong(t, record); got != "+PONG" {
		t.Fatalf("Redis from the workspace after Retry: %q", got)
	}
	after := s.stored(t, record.ID)
	if after.ID != before.ID || after.ContainerID != before.ContainerID {
		t.Fatalf("Retry changed the sandbox: %s/%s -> %s/%s", before.ID, before.ContainerID, after.ID, after.ContainerID)
	}
	s.oneWorkspace(t, after)
	t.Logf("PANDBOX_SERVICE_IMAGE_OUTAGE_RECEIPT redis=%s image=%s worker_state=%s worker_reason=%s worker_observed_at=%s worker_next_attempt_at=%s refused_pulls_before_sandbox=%d refused_inspections=%d refused_pulls=%d session_reason=%s mongo=ready restored=true retry=ready redis_container=none->%s redis=+PONG session=%s workspace=%s forwarded=%d proxy_errors=%d confinement=one_digest_one_runtime",
		outageRedisVersion, refused, prefetch.State, prefetch.ReasonCode, prefetch.ObservedAt.UTC().Format(time.RFC3339Nano), prefetch.NextAttemptAt.UTC().Format(time.RFC3339Nano), workerPulls, s.outage.inspects.Load(), s.outage.pulls.Load(), redis.StartFailure.ReasonCode,
		shortID(started.ID), after.ID, shortID(after.ContainerID), s.outage.forwarded.Load(), s.outage.proxyErrors.Load())
	s.remove(record, "mongo", "redis")
}
