package github

import (
	"cmp"
	"encoding/json"
	"slices"
	"time"

	mr "github.com/koltsovdev/pandbox/internal/mergerequest"
)

type commit struct {
	CommittedDate     time.Time
	OID               string
	StatusCheckRollup json.RawMessage
}

type checkSource struct{ ID, Name string }

type check struct {
	runs       int
	Kind       string `json:"__typename"`
	IsRequired *bool
	// CheckRun
	DatabaseID                    int64
	Name, Status, Conclusion, URL string
	StartedAt, CompletedAt        time.Time
	CheckSuite                    struct {
		App         checkSource
		WorkflowRun struct {
			Event    string
			Workflow *checkSource
		}
	}
	// StatusContext
	Context, State, TargetURL string
	CreatedAt                 time.Time
}

func (c check) source() checkSource {
	if w := c.CheckSuite.WorkflowRun.Workflow; w != nil {
		return *w
	}
	return c.CheckSuite.App
}

type checkKey struct{ kind, source, event, name string }

// GitHub can return multiple attempts, including an old run that finished
// after its replacement. A commit status is separate from a namesake run.
func latestChecks(nodes []check) ([]check, error) {
	latest := map[checkKey]int{}
	checks := make([]check, 0, len(nodes))
	for _, node := range nodes {
		if node.IsRequired == nil {
			return nil, errIncomplete
		}
		switch node.Kind {
		case "CheckRun":
			if node.Name == "" || node.Status == "" {
				return nil, errIncomplete
			}
		case "StatusContext":
			if node.Context == "" || node.State == "" || node.CreatedAt.IsZero() {
				return nil, errIncomplete
			}
			node.Name, node.URL = node.Context, node.TargetURL
		default:
			return nil, errIncomplete
		}
		key := checkKey{node.Kind, node.source().ID, node.CheckSuite.WorkflowRun.Event, node.Name}
		if i, ok := latest[key]; ok {
			old := &checks[i]
			old.runs++
			if node.DatabaseID > old.DatabaseID || node.CreatedAt.After(old.CreatedAt) {
				node.runs = old.runs
				*old = node
			}
			continue
		}
		// Without a source, identical run names do not establish a retry.
		if node.Kind == "StatusContext" || key.source != "" {
			latest[key] = len(checks)
		}
		node.runs = 1
		checks = append(checks, node)
	}
	slices.SortStableFunc(checks, func(a, b check) int {
		return cmp.Or(cmp.Compare(a.source().Name, b.source().Name), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Kind, b.Kind))
	})
	return checks, nil
}

const running = "running"

func (c check) status() string {
	if c.Kind == "StatusContext" {
		switch c.State {
		case "SUCCESS":
			return mr.StatusSuccess
		case "ERROR", "FAILURE":
			return mr.StatusFailed
		default:
			return running
		}
	}
	if c.Status == "WAITING" || c.Conclusion == "ACTION_REQUIRED" {
		return mr.StatusManual
	}
	if c.Status != "COMPLETED" {
		return running
	}
	switch c.Conclusion {
	case "SUCCESS", "NEUTRAL", "SKIPPED":
		return mr.StatusSuccess
	default:
		return mr.StatusFailed
	}
}

// Wait for all active checks. Only required failures block acceptance.
func combine(status string, job mr.PipelineJob) string {
	switch {
	case status == running || job.Status == running:
		return running
	case status == mr.StatusFailed || job.Status == mr.StatusFailed && !job.Optional:
		return mr.StatusFailed
	case status == mr.StatusManual || job.Status == mr.StatusManual:
		return mr.StatusManual
	default:
		return mr.StatusSuccess
	}
}

func (c commit) checks(link string) (*mr.Pipeline, []mr.PipelineJob, bool, error) {
	// A null rollup means no checks. A missing field proves nothing.
	if string(c.StatusCheckRollup) == "null" {
		return nil, nil, false, nil
	}
	var rollup struct {
		State    string
		Contexts struct {
			TotalCount *int
			PageInfo   struct{ HasNextPage *bool }
			Nodes      []check
		}
	}
	if err := json.Unmarshal(c.StatusCheckRollup, &rollup); err != nil {
		return nil, nil, false, errIncomplete
	}
	page := rollup.Contexts
	if page.PageInfo.HasNextPage == nil || page.Nodes == nil {
		return nil, nil, false, errIncomplete
	}
	if page.TotalCount != nil && *page.TotalCount < len(page.Nodes) {
		return nil, nil, false, errIncomplete
	}
	more := *page.PageInfo.HasNextPage || page.TotalCount != nil && *page.TotalCount > len(page.Nodes)
	if !more && len(page.Nodes) == 0 {
		return nil, nil, false, nil
	}
	checks, err := latestChecks(page.Nodes)
	if err != nil {
		return nil, nil, false, err
	}
	required := !more && slices.ContainsFunc(checks, func(c check) bool { return *c.IsRequired })
	pipeline := &mr.Pipeline{URL: link, FailedJobsMore: more}
	jobs := make([]mr.PipelineJob, 0, len(checks))
	var first, last time.Time
	for _, node := range checks {
		job := mr.PipelineJob{Name: node.Name, Stage: node.source().Name, Status: node.status(), URL: cmp.Or(node.URL, link), Runs: node.runs, Optional: required && !*node.IsRequired}
		if node.Kind == "StatusContext" {
			job.Stage = "Commit statuses"
		}
		if !node.StartedAt.IsZero() && node.CompletedAt.After(node.StartedAt) {
			job.Duration = node.CompletedAt.Sub(node.StartedAt)
		}
		start := cmp.Or(node.StartedAt, node.CreatedAt)
		if !start.IsZero() && (first.IsZero() || start.Before(first)) {
			first = start
		}
		if end := cmp.Or(node.CompletedAt, start); end.After(last) {
			last = end
		}
		jobs = append(jobs, job)
		addJob(pipeline, job)
	}
	// Only GitHub sees the whole set when the page is truncated. Keep
	// the visible stages and failures, but use the rollup for the decision.
	if more {
		switch rollup.State {
		case "SUCCESS":
			pipeline.Status = mr.StatusSuccess
		case "FAILURE", "ERROR":
			pipeline.Status = mr.StatusFailed
		case "PENDING", "EXPECTED":
			pipeline.Status = running
		default:
			return nil, nil, false, errIncomplete
		}
	}
	// Queued runs can all lack timestamps. They still tell the watch to wait.
	if !last.IsZero() {
		pipeline.ID = last.UnixMilli()
	} else if pipeline.Finished() {
		pipeline.ID = c.CommittedDate.UnixMilli()
	}
	if pipeline.Finished() && !last.IsZero() {
		pipeline.FinishedAt = &last
		if !first.IsZero() {
			pipeline.Duration = max(0, last.Sub(first))
		}
	}
	return pipeline, jobs, more, nil
}

func addJob(p *mr.Pipeline, job mr.PipelineJob) {
	p.Status = combine(p.Status, job)
	if n := len(p.Stages); n == 0 || p.Stages[n-1].Name != job.Stage {
		p.Stages = append(p.Stages, mr.PipelineStage{Name: job.Stage})
	}
	stage := &p.Stages[len(p.Stages)-1]
	stage.Status = combine(stage.Status, job)
	if job.Status == mr.StatusFailed {
		if job.Optional {
			p.OptionalFailedJobs = append(p.OptionalFailedJobs, job.Name)
		} else {
			p.FailedJobs = append(p.FailedJobs, job.Name)
		}
	}
}
