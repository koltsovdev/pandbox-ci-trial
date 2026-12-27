package gitlab

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
)

const (
	codeQualityArtifact = "CODEQUALITY"
	codeQualityBytes    = 1 << 20
	codeQualityFindings = 50
	codeQualityAtOnce   = 4
	// The pipeline does not wait longer for its reports.
	codeQualityTimeout = 10 * time.Second
)

var errReportTooLarge = errors.New("the Code Quality report is too large")

// CodeQuality is the Code Quality report of a job. Unreadable: the job has a
// report, and nothing is known about what it says.
type CodeQuality struct {
	Unreadable bool
	Findings   []Finding // the most severe first
	More       int       // findings beyond these
}

type Finding struct {
	Severity    string // blocker, critical, major, minor or info
	Description string
	Path        string
	Line        int
	URL         string // the file at the commit of the pipeline
}

var severities = []string{"blocker", "critical", "major", "minor", "info"}

// readCodeQuality fills the reports of the jobs. A report that cannot be read
// says so and does not fail the others.
func (c *Client) readCodeQuality(ctx context.Context, ownerID, project, sha string, reports map[string]*CodeQuality) {
	ctx, cancel := context.WithTimeout(ctx, codeQualityTimeout)
	defer cancel()
	var group errgroup.Group
	group.SetLimit(codeQualityAtOnce)
	for job, report := range reports {
		group.Go(func() error {
			raw, err := c.codeQualityArtifact(ctx, ownerID, project, job)
			if err != nil || json.Unmarshal(raw, &report.Findings) != nil {
				*report = CodeQuality{Unreadable: true}
				return nil
			}
			report.order()
			for index := range report.Findings {
				finding := &report.Findings[index]
				finding.URL = c.filePage(project, sha, finding.Path, finding.Line)
			}
			return nil
		})
	}
	_ = group.Wait()
}

// order keeps the most severe findings.
func (r *CodeQuality) order() {
	rank := func(finding Finding) int {
		if index := slices.Index(severities, finding.Severity); index >= 0 {
			return index
		}
		return len(severities)
	}
	slices.SortStableFunc(r.Findings, func(a, b Finding) int { return cmp.Compare(rank(a), rank(b)) })
	r.More = max(0, len(r.Findings)-codeQualityFindings)
	r.Findings = r.Findings[:len(r.Findings)-r.More]
}

// UnmarshalJSON reads an entry of the report. Its place is given by lines or
// by positions.
func (f *Finding) UnmarshalJSON(raw []byte) error {
	var entry struct {
		Description string `json:"description"`
		Severity    string `json:"severity"`
		Location    struct {
			Path  string `json:"path"`
			Lines struct {
				Begin int `json:"begin"`
			} `json:"lines"`
			Positions struct {
				Begin struct {
					Line int `json:"line"`
				} `json:"begin"`
			} `json:"positions"`
		} `json:"location"`
	}
	if err := json.Unmarshal(raw, &entry); err != nil {
		return err
	}
	*f = Finding{Severity: strings.ToLower(entry.Severity), Description: entry.Description, Path: strings.TrimPrefix(entry.Location.Path, "./"),
		Line: cmp.Or(entry.Location.Lines.Begin, entry.Location.Positions.Begin.Line)}
	return nil
}

func (c *Client) filePage(project, sha, path string, line int) string {
	if sha == "" || path == "" {
		return ""
	}
	page := url.URL{Path: "/" + project + "/-/blob/" + sha + "/" + path}
	if line > 0 {
		page.Fragment = fmt.Sprintf("L%d", line)
	}
	return c.baseURL.ResolveReference(&page).String()
}

// codeQualityArtifact downloads the report of a job. GitLab serves it itself
// or sends to its storage.
func (c *Client) codeQualityArtifact(ctx context.Context, ownerID, project, job string) ([]byte, error) {
	info := repositoryRequest{operation: "code_quality"}
	token, err := c.repositoryToken(ctx, ownerID, info)
	if err != nil {
		return nil, err
	}
	var raw json.RawMessage
	var location string
	_, err = c.callRepository(ctx, token, apiCall{method: http.MethodGet, redirect: &location, query: url.Values{"file_type": {"codequality"}},
		path: fmt.Sprintf("/api/v4/projects/%s/jobs/%s/artifacts", url.PathEscape(project), job)}, &raw, info)
	if err == nil && location != "" {
		raw, err = c.download(ctx, location)
	}
	if err == nil && len(raw) > codeQualityBytes {
		err = errReportTooLarge
	}
	return raw, err
}

// download reads a file from the storage of GitLab. The token stays with
// GitLab: the link carries its own access.
func (c *Client) download(ctx context.Context, link string) ([]byte, error) {
	target, err := url.Parse(link)
	if err != nil || target.Scheme != "https" || target.Host == "" || strings.EqualFold(target.Host, c.baseURL.Host) {
		return nil, errors.New("GitLab sent to an unexpected address")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, err
	}
	response, err := c.storage.Do(request)
	if err != nil {
		return nil, safeTransportError(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the storage of GitLab returned status %d", response.StatusCode)
	}
	return io.ReadAll(io.LimitReader(response.Body, codeQualityBytes+1))
}
