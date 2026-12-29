package integrations

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/credentials"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

//go:embed codex_limits.mjs
var codexLimitsScript string

const (
	codexLimitsInterval = time.Minute
	// codexLimitsIdle is how soon a login that was just completed is noticed.
	codexLimitsIdle    = 5 * time.Second
	codexLimitsTimeout = 12 * time.Second

	codexProjectionRoot = "/var/lib/pandbox-auth-projection"
	// codexGeneralLimit is the subscription's own limit. A model can have a
	// separate one, which arrives under another ID with a name.
	codexGeneralLimit = "codex"
)

// runCodexLimitPoller is the only source of Codex usage. It asks the provider
// in the login container, one request at a time.
func (s *Service) runCodexLimitPoller() {
	defer s.wg.Done()
	for {
		next := s.pollCodexLimits()
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(next):
		}
	}
}

// pollCodexLimits reports when to look again. A failure keeps the last
// measurement, and the connection's own status does not depend on it.
func (s *Service) pollCodexLimits() time.Duration {
	runner, ok := s.agentRuntime.(appRuntime.ReadOnlyRunner)
	if s.limitStore == nil || !ok {
		return codexLimitsInterval
	}
	ctx, cancel := context.WithTimeout(s.ctx, codexLimitsTimeout+limitRecordTimeout)
	defer cancel()
	owner, stored, err := s.connections.loadCurrent(ctx)
	if errors.Is(err, credentials.ErrNotFound) {
		return codexLimitsIdle
	}
	if err == nil {
		connection := normalizeCodexConnection(stored.Metadata)
		if codexConnectionReadStatus(connection, time.Now().UTC()).State != "connected" {
			return codexLimitsIdle
		}
		err = s.measureCodexLimits(ctx, runner, owner, connection)
	}
	if err != nil && s.ctx.Err() == nil {
		s.limitsObservation(owner, agents.Codex, "poll", err)
	}
	return codexLimitsInterval
}

func (s *Service) measureCodexLimits(ctx context.Context, runner appRuntime.ReadOnlyRunner, owner string, connection codexConnectionMetadata) error {
	request, err := CodexLimitsRequest(connection.Generation, connection.RuntimeIncarnation, connection.ToolUnit)
	if err != nil {
		return err
	}
	result, err := runner.RunReadOnly(ctx, codexOwnerIdentity(connection), request)
	if err != nil {
		return err
	}
	usage, err := ParseCodexLimits(result, time.Now())
	if err != nil {
		return err
	}
	// The answer is about the login it was asked with.
	current, err := s.connections.load(ctx, owner)
	if errors.Is(err, credentials.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if account := normalizeCodexConnection(current.Metadata).limitsAccount(); account == "" || account != connection.Generation {
		return nil
	}
	return s.saveLimits(ctx, owner, agents.Codex, SubscriptionLimits{Account: connection.Generation, Usage: usage})
}

// CodexLimitsRequest is the command that reads the usage limits in the login
// container of a generation. unit is the container's Codex installation; nil
// is a container whose tools were copied into it.
func CodexLimitsRequest(generation, incarnation string, unit *artifact.ToolUnit) (appRuntime.RunRequest, error) {
	if generation == "" || incarnation == "" {
		return appRuntime.RunRequest{}, errors.New("codex limits require a login generation and its running owner")
	}
	launch, err := artifact.ComposeToolLaunch(codexUnitMounts(unit))
	if err != nil {
		return appRuntime.RunRequest{}, err
	}
	// Docker exec starts without the tool paths of managed processes and with
	// the supervisor's HOME.
	environment := []string{"HOME=/home/sandbox", "TMPDIR=/tmp", "LC_ALL=C",
		"PATH=" + strings.Join(append(launch.Path, "/opt/pandbox/tools/bin", "/usr/local/bin", "/usr/bin", "/bin"), ":")}
	for name, value := range launch.Environment {
		environment = append(environment, name+"="+value)
	}
	return appRuntime.RunRequest{
		Argv: []string{"/usr/bin/timeout", "--signal=KILL", (codexLimitsTimeout - 2*time.Second).String(),
			"/usr/local/bin/node", "--input-type=module", "-e", codexLimitsScript,
			codexProjectionRoot + "/generations/" + generation + "/instances/" + incarnation + "/auth.json",
			"-c", appRuntime.CodexFileCredentialStore,
			// Both ask the provider for lists that have nothing to do with limits.
			"-c", "features.plugins=false", "-c", "features.apps=false"},
		Environment: environment, WorkingDir: "/tmp", Timeout: codexLimitsTimeout,
	}, nil
}

// ParseCodexLimits reads the answer of the command. The plan and the limits
// are the provider's: nothing about a plan is known here.
func ParseCodexLimits(result appRuntime.RunResult, measured time.Time) (agents.SubscriptionUsage, error) {
	type limit struct {
		LimitID   *string           `json:"limitId"`
		LimitName *string           `json:"limitName"`
		Plan      *string           `json:"planType"`
		Primary   *codexLimitWindow `json:"primary"`
		Secondary *codexLimitWindow `json:"secondary"`
	}
	var answer struct {
		General *limit           `json:"rateLimits"`
		ByID    map[string]limit `json:"rateLimitsByLimitId"`
	}
	// The command can end with a kill after it has answered. The decoder's own
	// message could quote the answer, the command's is a short fixed code.
	if json.Unmarshal(result.Stdout, &answer) != nil || answer.General == nil {
		reason := strings.TrimSpace(string(result.Stdout))
		if result.ExitCode == 0 || len(reason) > 40 {
			reason = "unknown answer"
		}
		return agents.SubscriptionUsage{}, fmt.Errorf("codex limits command exited with %d: %s", result.ExitCode, reason)
	}
	usage := agents.SubscriptionUsage{MeasuredAt: measured.UTC(), Windows: []agents.SubscriptionWindow{}}
	if answer.General.Plan != nil {
		usage.Plan = *answer.General.Plan
	}
	limits := answer.ByID
	if limits == nil {
		limits = map[string]limit{}
	}
	if id := answer.General.LimitID; id == nil || *id == "" || *id == codexGeneralLimit {
		limits[codexGeneralLimit] = *answer.General
	}
	if _, known := limits[codexGeneralLimit]; !known {
		return agents.SubscriptionUsage{}, errors.New("codex limits answer lacks the general limit")
	}
	// An answer without windows says that nothing is limited. One whose windows
	// cannot be read says nothing, and must not replace the last measurement.
	sent, unreadable := false, false
	for id, limit := range limits {
		windows := slices.DeleteFunc([]*codexLimitWindow{limit.Primary, limit.Secondary}, func(w *codexLimitWindow) bool { return w == nil })
		sent = sent || len(windows) > 0
		scope := ""
		if id != codexGeneralLimit {
			if limit.LimitName == nil || *limit.LimitName == "" {
				continue
			}
			scope = *limit.LimitName
		}
		before := len(usage.Windows)
		for _, window := range windows {
			usage.Windows = agents.AppendSubscriptionWindow(usage.Windows, scope, window.Minutes, window.Percent, window.ResetsAt, usage.MeasuredAt)
		}
		if id == codexGeneralLimit && len(windows) > 0 && len(usage.Windows) == before {
			unreadable = true
		}
	}
	if unreadable || sent && len(usage.Windows) == 0 {
		return agents.SubscriptionUsage{}, errors.New("codex limits answer has no readable window")
	}
	agents.SortSubscriptionWindows(usage.Windows)
	return usage, nil
}

type codexLimitWindow struct {
	Minutes  *int64   `json:"windowDurationMins"`
	Percent  *float64 `json:"usedPercent"`
	ResetsAt *float64 `json:"resetsAt"`
}
