package mobileview

import "github.com/koltsovdev/pandbox/internal/mergerequest"

type Pipeline struct {
	Jobs []PipelineJob `json:"jobs"`
	More bool          `json:"more"`
}

type PipelineFinding struct {
	Severity    string `json:"severity"`
	Description string `json:"description"`
	Path        string `json:"path"`
	Line        int    `json:"line,omitempty"`
	URL         string `json:"url,omitempty"`
}
type PipelineCodeQuality struct {
	Unreadable bool              `json:"unreadable"`
	Findings   []PipelineFinding `json:"findings"`
	More       int               `json:"more"`
}
type PipelineJob struct {
	Name     string `json:"name"`
	Stage    string `json:"stage"`
	Status   string `json:"status"`
	URL      string `json:"url"`
	Optional bool   `json:"optional"`
	Seconds  int    `json:"seconds"`
	Runs     int    `json:"runs"`

	CodeQuality *PipelineCodeQuality `json:"code_quality,omitempty"`
}

// FromPipeline is the common allowlist of jobs and findings for both
// owner clients. No raw host result is returned.
func FromPipeline(jobs []mergerequest.PipelineJob, more bool) Pipeline {
	list := make([]PipelineJob, 0, len(jobs))
	for _, one := range jobs {
		item := PipelineJob{Name: one.Name, Stage: one.Stage, Status: one.Status, URL: one.URL, Optional: one.Optional, Seconds: int(one.Duration.Seconds()), Runs: one.Runs}
		if report := one.CodeQuality; report != nil {
			item.CodeQuality = &PipelineCodeQuality{Unreadable: report.Unreadable, Findings: make([]PipelineFinding, 0, len(report.Findings)), More: report.More}
			for _, found := range report.Findings {
				item.CodeQuality.Findings = append(item.CodeQuality.Findings, PipelineFinding{Severity: found.Severity, Description: found.Description, Path: found.Path, Line: found.Line, URL: found.URL})
			}
		}
		list = append(list, item)
	}
	return Pipeline{Jobs: list, More: more}
}
