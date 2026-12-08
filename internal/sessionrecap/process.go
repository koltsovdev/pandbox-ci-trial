package sessionrecap

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"syscall"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/recap"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

//go:embed native_jsonl.mjs
var nativeJSONLModule string

//go:embed history.mjs
var codexHistoryModule string

//go:embed claude_history.mjs
var claudeHistoryModule string

var (
	historyScript       = embedHistoryReader(codexHistoryModule)
	claudeHistoryScript = embedHistoryReader(claudeHistoryModule)
)

func embedHistoryReader(script string) string {
	url := "data:text/javascript;base64," + base64.StdEncoding.EncodeToString([]byte(nativeJSONLModule))
	return strings.Replace(script, "./native_jsonl.mjs", url, 1)
}

//go:embed claude_generate.mjs
var claudeGenerateScript string

//go:embed editorial.mjs
var editorialScript string

//go:embed generate.mjs
var generateScript string

type historyInspection struct {
	Matched bool   `json:"matched"`
	Outcome string `json:"outcome"`
}

type historyReadReport struct {
	participants map[string]historyInspection
	providers    map[string]providerRead
}

type providerRead struct {
	outcome  string
	duration time.Duration
	runner   *appRuntime.ReadOnlyTimings
	helper   *historyMetrics
}

type historyMetrics struct {
	LargestFileBytes int64 `json:"largest_file_bytes"`
	BytesRead        int64 `json:"bytes_read"`
}

type helperHistoryReport struct {
	Sources    []recap.Source               `json:"sources"`
	Inspection map[string]historyInspection `json:"inspection"`
	Metrics    *historyMetrics              `json:"metrics"`
}

var errHistoryReadTimeout = errors.New("history read timeout")

func readRunnerOutcome(result appRuntime.RunResult, err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "runner_deadline"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case err != nil:
		return "runner_error"
	case result.ExitCode == 128+int(syscall.SIGKILL) &&
		bytes.Contains(result.Stderr, []byte("timeout: sending signal KILL to command '/usr/local/bin/node'")):
		return "helper_timeout"
	case result.ExitCode != 0:
		return "helper_nonzero"
	default:
		return "read"
	}
}

func (w *Worker) read(ctx context.Context, s session.Record, threads []string, checkpoints map[string][]string, inspection *historyReadReport) ([]recap.Source, error) {
	if w.readHistory != nil {
		return w.readHistory(ctx, s, threads)
	}
	runner, ok := w.Runtime.(appRuntime.ReadOnlyRunner)
	if !ok {
		return nil, errors.New("history inspection unavailable")
	}
	groups := map[string][]string{}
	for _, thread := range threads {
		kind, _ := recapAgentForThread(thread)
		groups[kind] = append(groups[kind], thread)
	}
	if len(groups) > 1 {
		var sources []recap.Source
		for _, kind := range agents.Kinds() {
			if len(groups[kind]) == 0 {
				continue
			}
			group, err := w.read(ctx, s, groups[kind], checkpoints, inspection)
			if err != nil {
				return nil, err
			}
			sources = append(sources, group...)
		}
		return sources, nil
	}
	kind := agents.Codex
	for name := range groups {
		kind = name
	}
	provider := recapAgents[kind]
	script := provider.history
	paths := map[string]string{}
	if provider.prefix != "" && !s.IsHeadless() {
		tabs, err := w.Repository.ListTerminals(ctx, s.ID)
		if err != nil {
			return nil, err
		}
		for _, tab := range tabs {
			if tab.Agent != nil && recapAgents[tab.Agent.Kind].prefix == provider.prefix && tab.Agent.TranscriptPath != "" {
				paths[provider.prefix+threadID(tab.Agent.Binding)] = tab.Agent.TranscriptPath
			}
		}
	}
	payload, _ := json.Marshal(map[string]any{"threads": threads, "paths": paths, "checkpoints": checkpoints})
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// Docker exec changes UID but inherits the root supervisor's HOME. Read
	// the payload user's history, never /root/.claude/projects.
	started := time.Now()
	result, err := runner.RunReadOnly(ctx, s.RuntimeIdentity(), appRuntime.RunRequest{
		Argv: []string{"/usr/bin/timeout", "--signal=KILL", "--verbose", "8s", "/usr/local/bin/node",
			"--input-type=module", "-e", script, "pandbox-recap", base64.StdEncoding.EncodeToString(payload)},
		Environment: []string{"HOME=/home/sandbox", "LC_ALL=C"}, WorkingDir: "/home/sandbox", Timeout: 9 * time.Second,
	})
	read := providerRead{outcome: readRunnerOutcome(result, err), duration: time.Since(started), runner: result.ReadOnlyTimings}
	defer func() {
		if inspection != nil {
			inspection.providers[kind] = read
		}
	}()
	switch read.outcome {
	case "runner_deadline", "helper_timeout":
		return nil, errHistoryReadTimeout
	case "read":
	default:
		return nil, errors.New("history inspection failed")
	}
	var report helperHistoryReport
	if len(result.Stdout) > 1<<20 || json.Unmarshal(result.Stdout, &report) != nil || report.Metrics == nil {
		read.outcome = "decode_failed"
		return nil, errors.New("decode history inspection")
	}
	read.helper = report.Metrics
	if inspection != nil {
		for _, thread := range threads {
			if status, ok := report.Inspection[thread]; ok {
				inspection.participants[thread] = status
			}
		}
	}
	return report.Sources, nil
}

type generationResult struct {
	Summary string           `json:"summary"`
	Usage   *generationUsage `json:"usage,omitempty"`
}

type generationUsage struct {
	InputTokens     *int64 `json:"input_tokens"`
	OutputTokens    *int64 `json:"output_tokens"`
	CachedInput     *int64 `json:"cached_input_tokens"`
	CacheWriteInput *int64 `json:"cache_write_input_tokens"`
}

func (usage *generationUsage) fields() []any {
	if usage == nil {
		return nil
	}
	var fields []any
	for _, metric := range []struct {
		name  string
		value *int64
	}{
		{"model_input_count", usage.InputTokens}, {"model_output_count", usage.OutputTokens},
		{"model_cache_read_count", usage.CachedInput}, {"model_cache_write_count", usage.CacheWriteInput},
	} {
		if metric.value != nil && *metric.value >= 0 {
			fields = append(fields, metric.name, *metric.value)
		}
	}
	return fields
}

func (w *Worker) generate(ctx context.Context, s session.Record, source recap.Source, previous *recap.Record) (generationResult, error) {
	if w.generateSummary != nil {
		summary, err := w.generateSummary(ctx, s, source, previous)
		return generationResult{Summary: summary}, err
	}
	_, provider := recapAgentForThread(source.ThreadID)
	script := provider.generate
	script = editorialScript + "\n" + script
	old := ""
	if previous != nil && previous.ThreadID == source.ThreadID {
		old = previous.Summary
	}
	payload, _ := json.Marshal(map[string]string{"history": source.History, "previous": old})
	ctx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	result, err := appRuntime.RunManaged(ctx, w.Runtime, s.RuntimeIdentity(), appRuntime.RunRequest{Argv: []string{"/usr/local/bin/node", "--input-type=module", "-e", script, "pandbox-recap", base64.StdEncoding.EncodeToString(payload)}, WorkingDir: "/home/sandbox", Timeout: 70 * time.Second})
	if err != nil {
		return generationResult{}, err
	}
	if result.ExitCode != 0 || len(result.Stdout) > 8192 {
		return generationResult{}, errors.New("recap generation failed")
	}
	var out generationResult
	err = json.Unmarshal(result.Stdout, &out)
	return out, err
}
