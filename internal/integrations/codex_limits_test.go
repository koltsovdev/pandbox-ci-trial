package integrations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/artifact"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// codexLimitsAnswer is an answer of codex app-server 0.179.
const codexLimitsAnswer = `{"ordinaryUsageAllowed":null,"rateLimits":{"limitId":"codex","limitName":null,"normalModelSlug":null,"primary":{"usedPercent":12,"windowDurationMins":300,"resetsAt":4070908800},"secondary":{"usedPercent":82,"windowDurationMins":10080,"resetsAt":4070912400},"credits":null,"individualLimit":null,"spendControlReached":null,"planType":"pro","rateLimitReachedType":null},"rateLimitsByLimitId":{"codex":{"limitId":"codex","limitName":null,"normalModelSlug":null,"primary":{"usedPercent":12,"windowDurationMins":300,"resetsAt":4070908800},"secondary":{"usedPercent":82,"windowDurationMins":10080,"resetsAt":4070912400},"credits":null,"individualLimit":null,"spendControlReached":null,"planType":"pro","rateLimitReachedType":null},"codex_other":{"limitId":"codex_other","limitName":"other","normalModelSlug":null,"primary":{"usedPercent":5,"windowDurationMins":10080,"resetsAt":4070916000},"secondary":null,"credits":null,"individualLimit":null,"spendControlReached":null,"planType":"pro","rateLimitReachedType":null}},"rateLimitResetCredits":null,"accountId":null,"rateLimitUpsell":null}`

func TestParseCodexLimits(t *testing.T) {
	now := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	window := func(scope string, minutes, percent, resets int64) agents.SubscriptionWindow {
		return agents.SubscriptionWindow{Scope: scope, DurationMinutes: minutes, UsedPercent: percent, ResetsAt: time.Unix(resets, 0).UTC(), MeasuredAt: now}
	}
	for name, test := range map[string]struct {
		answer string
		plan   string
		want   []agents.SubscriptionWindow // nil: an error
	}{
		"every limit": {codexLimitsAnswer, "pro", []agents.SubscriptionWindow{
			window("", 300, 12, 4070908800), window("", 10080, 82, 4070912400), window("other", 10080, 5, 4070916000)}},
		"without the map": {`{"rateLimits":{"limitId":null,"primary":{"usedPercent":0,"windowDurationMins":10080,"resetsAt":4070912400}}}`, "",
			[]agents.SubscriptionWindow{window("", 10080, 0, 4070912400)}},
		"no limits now": {`{"rateLimits":{"limitId":"codex","primary":null,"secondary":null,"planType":"free"},"rateLimitsByLimitId":null}`, "free", []agents.SubscriptionWindow{}},
		"one window unreadable": {`{"rateLimits":{"limitId":"codex","primary":{"usedPercent":1,"windowDurationMins":300,"resetsAt":null},"secondary":{"usedPercent":82,"windowDurationMins":10080,"resetsAt":4070912400}}}`, "",
			[]agents.SubscriptionWindow{window("", 10080, 82, 4070912400)}},
		"no window readable":               {`{"rateLimits":{"limitId":"codex","primary":{"usedPercent":1,"windowDurationMins":300,"resetsAt":null},"secondary":{"usedPercent":82,"windowDurationMins":null,"resetsAt":4070912400}}}`, "", nil},
		"only a model's window readable":   {`{"rateLimits":{"limitId":"codex","primary":{"usedPercent":1,"windowDurationMins":300,"resetsAt":null}},"rateLimitsByLimitId":{"x":{"limitId":"x","limitName":"other","primary":{"usedPercent":1,"windowDurationMins":60,"resetsAt":4070912400}}}}`, "", nil},
		"window of a limit without a name": {`{"rateLimits":{"limitId":"codex","primary":null},"rateLimitsByLimitId":{"x":{"limitId":"x","primary":{"usedPercent":1,"windowDurationMins":60,"resetsAt":4070912400}}}}`, "", nil},
		"unknown general limit":            {`{"rateLimits":{"limitId":"x","primary":{"usedPercent":1,"windowDurationMins":60,"resetsAt":4070912400}},"rateLimitsByLimitId":{"x":{"limitId":"x","primary":{"usedPercent":1,"windowDurationMins":60,"resetsAt":4070912400}}}}`, "", nil},
		"unknown shape":                    {`{"limits":[]}`, "", nil},
		"no answer":                        {``, "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			usage, err := ParseCodexLimits(appRuntime.RunResult{Stdout: []byte(test.answer)}, now)
			if (err != nil) != (test.want == nil) {
				t.Fatalf("error %v", err)
			}
			if err == nil && (usage.Plan != test.plan || !usage.MeasuredAt.Equal(now) || !reflect.DeepEqual(usage.Windows, test.want)) {
				t.Fatalf("got %+v, want %+v", usage, test.want)
			}
		})
	}
	if _, err := ParseCodexLimits(appRuntime.RunResult{ExitCode: 1, Stdout: []byte("limits_rejected\n")}, now); err == nil || !strings.HasSuffix(err.Error(), "limits_rejected") {
		t.Fatalf("a failed command reported %v", err)
	}
}

func TestCodexLimitsRequestFindsTheInstalledCodex(t *testing.T) {
	digest := strings.Repeat("a", 64)
	unit := &artifact.ToolUnit{QueueKey: digest, InstallKey: digest, ManifestSHA256: digest, Verification: digest, AttemptID: "attempt", EngineID: "engine",
		Volume: "pandbox-fixture-codex", Exports: artifact.ToolExports{BinDirectories: []string{"bin"}, Executables: []string{"codex"}}}
	request, err := CodexLimitsRequest("generation", "incarnation", unit)
	if err != nil {
		t.Fatal(err)
	}
	if want := "PATH=" + unit.Root() + "/bin:/opt/pandbox/tools/bin:/usr/local/bin:/usr/bin:/bin"; !slices.Contains(request.Environment, want) {
		t.Fatalf("environment %q lacks %q", request.Environment, want)
	}
	if !slices.Contains(request.Argv, "/var/lib/pandbox-auth-projection/generations/generation/instances/incarnation/auth.json") {
		t.Fatalf("the command must read the projection of its own login: %q", request.Argv[len(request.Argv)-7:])
	}
}

// TestCodexLimitsScript runs the real script against a stand-in for Codex.
func TestCodexLimitsScript(t *testing.T) {
	temporary, bin := t.TempDir(), t.TempDir()
	fakeCodex := `#!/usr/bin/env node
const fs = require("node:fs"), home = process.env.CODEX_HOME;
if (process.env.LINGER) process.on("SIGTERM", () => {});
fs.writeFileSync(process.env.SEEN, JSON.stringify({ pid: process.pid, home, args: process.argv.slice(2), auth: fs.readFileSync(home + "/auth.json", "utf8") }));
fs.writeFileSync(home + "/auth.json", "changed by codex");
require("node:readline").createInterface({ input: process.stdin }).on("line", line => {
  const message = JSON.parse(line);
  if (message.id === undefined) return;
  console.log(JSON.stringify({ method: "account/updated", params: {} }));
  if (message.method === "account/rateLimits/read" && process.env.REJECT) console.log(JSON.stringify({ id: message.id, error: { code: -32603, message: "401 secret" } }));
  else console.log(JSON.stringify({ id: message.id, result: message.id === 2 ? JSON.parse(process.env.ANSWER) : {} }));
});
`
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(fakeCodex), 0o755); err != nil {
		t.Fatal(err)
	}
	projection, seen := filepath.Join(t.TempDir(), "auth.json"), filepath.Join(t.TempDir(), "seen.json")
	run := func(auth string, environment ...string) (string, error) {
		t.Helper()
		_ = os.Remove(seen)
		if err := os.WriteFile(projection, []byte(auth), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(temporary, "pandbox-codex-limits-killed", "nested"), 0o700); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), "node", "--input-type=module", "-e", codexLimitsScript, projection, "-c", "option=1")
		cmd.Env = append(os.Environ(), append(environment, "TMPDIR="+temporary, "PATH="+bin+":"+os.Getenv("PATH"), "SEEN="+seen, "ANSWER="+codexLimitsAnswer)...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // as under timeout
		out, err := cmd.Output()
		if left, _ := os.ReadDir(temporary); len(left) != 0 {
			t.Fatalf("left behind: %v", left)
		}
		if after, _ := os.ReadFile(projection); string(after) != auth {
			t.Fatalf("the projection changed: %s", after)
		}
		return strings.TrimSpace(string(out)), err
	}
	const accessOnly = `{"auth_mode":"chatgptAuthTokens","tokens":{"access_token":"access","refresh_token":""}}`
	out, err := run(accessOnly)
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if usage, err := ParseCodexLimits(appRuntime.RunResult{Stdout: []byte(out)}, time.Now()); err != nil || len(usage.Windows) != 3 {
		t.Fatalf("answer %+v, %v", usage, err)
	}
	var codex struct {
		PID        int
		Home, Auth string
		Args       []string
	}
	raw, _ := os.ReadFile(seen)
	if json.Unmarshal(raw, &codex) != nil || filepath.Dir(codex.Home) != temporary || codex.Auth != accessOnly || !slices.Equal(codex.Args, []string{"-c", "option=1", "app-server", "--listen", "stdio://"}) {
		t.Fatalf("codex ran with %s", raw)
	}
	// Codex waits for its other requests: the answer counts, the process goes.
	out, _ = run(accessOnly, "LINGER=1")
	if _, err := ParseCodexLimits(appRuntime.RunResult{ExitCode: 137, Stdout: []byte(out)}, time.Now()); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(seen)
	if err := json.Unmarshal(raw, &codex); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); syscall.Kill(codex.PID, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if stat, _ := os.ReadFile(fmt.Sprintf("/proc/%d/stat", codex.PID)); strings.Contains(string(stat), ") Z ") {
			break // an orphan nobody reaps
		}
		if time.Now().After(deadline) {
			t.Fatal("codex outlived the command")
		}
	}
	if out, err := run(accessOnly, "REJECT=1"); err == nil || out != "limits_rejected" {
		t.Fatalf("a rejected read gave %q, %v", out, err)
	}
	if out, err := run(`{"tokens":{"refresh_token":"owner"}}`); err == nil || out != "projection_can_refresh" {
		t.Fatalf("a credential that can refresh gave %q, %v", out, err)
	}
	if _, err := os.Stat(seen); err == nil {
		t.Fatal("codex must not start with a credential that can refresh")
	}
}

// codexLimitsRuntime answers the poll in place of the login container.
type codexLimitsRuntime struct {
	*claudePublisherFixture
	mu     sync.Mutex
	calls  []time.Time
	answer func() (string, error)
}

func (r *codexLimitsRuntime) RunReadOnly(_ context.Context, sandbox appRuntime.Sandbox, _ appRuntime.RunRequest) (appRuntime.RunResult, error) {
	if sandbox.ContainerID != "container" || sandbox.Role != appRuntime.RoleLogin {
		return appRuntime.RunResult{}, errors.New("polled another container")
	}
	r.mu.Lock()
	r.calls = append(r.calls, time.Now())
	answer := r.answer
	r.mu.Unlock()
	out, err := answer()
	return appRuntime.RunResult{Stdout: []byte(out)}, err
}

func (r *codexLimitsRuntime) set(answer func() (string, error)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.answer = answer
}

func (r *codexLimitsRuntime) polled() []time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

func TestCodexLimitsArePolled(t *testing.T) {
	testLimits(t, func(h *limitsHarness) {
		answer := func(out string, err error) func() (string, error) { return func() (string, error) { return out, err } }
		runtime := &codexLimitsRuntime{claudePublisherFixture: h.publisher, answer: answer(codexLimitsAnswer, nil)}
		h.service.agentRuntime = runtime
		h.service.wg.Add(1)
		go h.service.runCodexLimitPoller()
		wait := func(d time.Duration) { time.Sleep(d); synctest.Wait() }

		wait(3 * codexLimitsInterval)
		if len(runtime.polled()) != 0 {
			t.Fatal("polled without a connection")
		}
		h.connectCodex("login-1")
		h.shows("connected, not measured yet", nil, nil)
		wait(codexLimitsIdle)
		h.shows("measured", []int64{12, 82, 5}, nil)
		if h.notified != 1 {
			t.Fatalf("%d notifications for one measurement", h.notified)
		}

		// A failure keeps the last measurement and the connection as it is.
		for _, failure := range []func() (string, error){answer("", errors.New("container is busy")), answer("not an answer", nil),
			answer(`{"rateLimits":{"limitId":"codex","primary":{"usedPercent":1,"windowDurationMins":300,"resetsAt":null}}}`, nil)} {
			runtime.set(failure)
			wait(codexLimitsInterval)
			h.shows("after a failed poll", []int64{12, 82, 5}, nil)
		}

		// An answer replaces everything: a limit it lacks does not exist now.
		runtime.set(answer(`{"rateLimits":{"limitId":"codex","primary":null,"secondary":null}}`, nil))
		wait(codexLimitsInterval)
		status, err := h.service.Status(context.Background(), "owner")
		if err != nil || status.Codex.State != "connected" || status.Codex.SubscriptionLimits == nil || status.Codex.SubscriptionLimits.Windows == nil || len(status.Codex.SubscriptionLimits.Windows) != 0 {
			t.Fatalf("an answer without limits is not missing data: %+v, %v", status.Codex, err)
		}

		// Another login during a poll: the answer is about the previous one.
		runtime.set(func() (string, error) { h.connectCodex("login-2"); return codexLimitsAnswer, nil })
		wait(codexLimitsInterval)
		h.shows("another login", nil, nil)
		runtime.set(func() (string, error) { time.Sleep(10 * time.Second); return codexLimitsAnswer, nil })
		wait(codexLimitsInterval + 10*time.Second)
		h.shows("measured with this login", []int64{12, 82, 5}, nil)

		// The next poll starts a minute after the previous one has ended.
		before := runtime.polled()
		wait(codexLimitsInterval)
		calls := runtime.polled()
		if next := calls[len(calls)-1].Sub(before[len(before)-1]); next != codexLimitsInterval+10*time.Second {
			t.Fatalf("the next poll started after %v", next)
		}
		wait(10 * time.Second)
	})
}
