package github

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	mr "github.com/koltsovdev/pandbox/internal/mergerequest"
)

var pullRef = mr.MergeRequestRef{Project: "team/api", IID: 42}

func TestPullRequestLinks(t *testing.T) {
	c, _ := NewClient(fixedToken("token"))
	for _, link := range []string{"https://github.com/team/api/pull/42", " https://GitHub.com/Team/API/pull/42/files?x=y#top "} {
		if got, err := c.ParseMergeRequestURL(link); err != nil || got != pullRef {
			t.Errorf("%s: %+v %v", link, got, err)
		}
	}
	for _, link := range []string{"http://github.com/team/api/pull/42", "https://other.host/team/api/pull/42", "https://x@github.com/team/api/pull/42", "https://github.com/team/api/issues/42", "https://github.com/team/api/pull/0", "https://github.com/team/api/pull/8x", "https://github.com/team/../pull/42", "https://github.com/team%2Fapi/pull/42"} {
		if _, err := c.ParseMergeRequestURL(link); !errors.Is(err, mr.ErrNotMergeRequest) {
			t.Errorf("accepted %s", link)
		}
	}
}

func pullClient(t *testing.T, handle func(http.ResponseWriter, *http.Request, string)) *Client {
	t.Helper()
	return testClient(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("Authorization") != "Bearer ghp_owner" || strings.Contains(r.URL.String()+string(body), "ghp_owner") || r.Header.Get("Content-Type") != "application/json" {
			t.Error("wrong token placement or content type")
		}
		handle(w, r, string(body))
	})
}

const (
	run = `{"__typename":"CheckRun","databaseId":161337379394,"name":"Go","url":"https://github.com/team/api/runs/161337379394",
 "isRequired":true,"status":"COMPLETED","conclusion":"SUCCESS","startedAt":"2026-12-27T21:39:36Z","completedAt":"2026-12-27T21:43:37Z",
 "checkSuite":{"app":{"id":"A_actions","name":"GitHub Actions"},"workflowRun":{"event":"pull_request","workflow":{"id":"W_ci","name":"CI"}}}}`
	status = `{"__typename":"StatusContext","context":"Go","state":"FAILURE","createdAt":"2026-12-27T21:44:00.123Z","targetUrl":"https://ci.example/test","isRequired":false}`
)

func rollup(nodes ...string) string {
	return fmt.Sprintf(`{"contexts":{"totalCount":%d,"pageInfo":{"hasNextPage":false},"nodes":[%s]}}`, len(nodes), strings.Join(nodes, ","))
}

func pullRepo(checks string) string {
	return `{"id":"R_api","viewerPermission":"MAINTAIN","mergeCommitAllowed":false,"squashMergeAllowed":true,"rebaseMergeAllowed":true,
 "pullRequest":{"state":"OPEN","title":"Retry","url":"https://github.com/team/api/pull/42","isDraft":true,"mergeStateStatus":"UNKNOWN",
 "isCrossRepository":false,"headRefOid":"head","headRefName":"topic","baseRefName":"main","changedFiles":2,"additions":9,"deletions":4,"mergeCommit":null,
 "commits":{"nodes":[{"commit":{"oid":"head","statusCheckRollup":` + checks + `}}]}}}`
}

func TestReadPullRequestsAndMergeCommitTogether(t *testing.T) {
	calls := 0
	c := pullClient(t, func(w http.ResponseWriter, r *http.Request, body string) {
		calls++
		var q graphQuery
		if r.Method != "POST" || r.URL.Path != "/graphql" || json.Unmarshal([]byte(body), &q) != nil || q.Variables["q0Owner"] != "team" || q.Variables["q0Number"] != float64(42) || q.Variables["q1SHA"] != "merged" || q.Variables["q1Name"] != "web" {
			t.Error("missing query variables")
		}
		for _, field := range []string{"q0: repository", "q1: repository", "commits(last:1)", "contexts(first:100)", "object(oid:$q1SHA)", "isRequired(pullRequestNumber:$q0Number)", "mergeStateStatus", "hasNextPage", "app { id name }", "workflowRun { event workflow { id name } }"} {
			if !strings.Contains(q.Query, field) {
				t.Errorf("missing %s", field)
			}
		}
		// A complete page lets us distinguish optional failures from required ones.
		full := strings.Replace(rollup(run, status), "{", `{"state":"FAILURE",`, 1)
		fmt.Fprintf(w, `{"data":{"q0":%s,"q1":{"object":{"oid":"merged","statusCheckRollup":%s}}}}`, pullRepo(full), rollup(status))
	})
	if ok, err := c.CanDecide(t.Context(), "owner"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	answers, err := c.ReadMergeRequests(t.Context(), "owner", []mr.MergeRequestQuery{{MergeRequestRef: pullRef}, {MergeRequestRef: mr.MergeRequestRef{Project: "team/web", IID: 9}, MergeSHA: "merged"}})
	if err != nil || calls != 1 || len(answers) != 2 || answers[0].Err != nil || answers[1].Err != nil {
		t.Fatalf("calls=%d answers=%+v err=%v", calls, answers, err)
	}
	p := answers[0].MergeRequest
	if p == nil || !p.CanMerge || !p.Draft || p.State != mr.MergeRequestOpened || p.MergeMethod != "squash" || p.MergeStatus != "checking" || p.Title != "Retry" || p.SHA != "head" || p.SourceBranch != "topic" || p.TargetBranch != "main" || p.Files != 2 || p.Additions != 9 || p.Deletions != 4 {
		t.Fatalf("PR=%+v", p)
	}
	id := time.Date(2026, 12, 27, 21, 44, 0, 123e6, time.UTC).UnixMilli()
	if pipe := p.Pipeline; pipe == nil || pipe.URL != p.URL+"/checks" || pipe.Status != mr.StatusSuccess || pipe.ID != id || len(pipe.OptionalFailedJobs) != 1 || pipe.FailedJobsMore {
		t.Fatalf("head=%+v", pipe)
	}
	if pipe := answers[1].Pipeline; pipe == nil || !pipe.Failed() || pipe.URL != "https://github.com/team/web/commit/merged/checks" || pipe.ID != id || len(pipe.FailedJobs) != 1 || answers[1].MergeRequest != nil {
		t.Fatalf("merged=%+v", pipe)
	}
}

func TestIncompletePullDoesNotHideOtherAnswers(t *testing.T) {
	// A truncated page without the overall state is still incomplete.
	partial := strings.Replace(rollup(run), `"hasNextPage":false`, `"hasNextPage":true`, 1)
	merged := strings.Replace(pullRepo("null"), "OPEN", "MERGED", 1)
	closed := strings.NewReplacer("OPEN", "CLOSED", "MAINTAIN", "READ", "UNKNOWN", "BLOCKED").Replace(pullRepo(rollup()))
	c := pullClient(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
		fmt.Fprintf(w, `{"data":{"q0":%s,"q1":null,"q2":%s,"q3":%s,"q4":%s,"q5":%s,"q6":%s,"q7":%s,"q8":%s},
  "errors":[{"type":"NOT_FOUND","path":["q1"]},{"type":"FORBIDDEN","path":["q2","pullRequest","commits","nodes",0]}]}`,
			pullRepo(partial), pullRepo("null"), merged, closed, strings.Replace(merged, `"mergeCommit":null`, `"mergeCommit":{"oid":"actual"}`, 1), pullRepo("{}"), pullRepo("null"), pullRepo(strings.Replace(rollup(), `"totalCount":0`, `"totalCount":1`, 1)))
	})
	queries := make([]mr.MergeRequestQuery, 9)
	for i := range queries {
		queries[i].MergeRequestRef = pullRef
	}
	a, err := c.ReadMergeRequests(t.Context(), "owner", queries)
	if err != nil || len(a) != len(queries) {
		t.Fatal(err, a)
	}
	for _, i := range []int{0, 2, 3, 6, 8} {
		if a[i].Err == nil || a[i].MergeRequest != nil || a[i].Pipeline != nil {
			t.Errorf("alias %d: %+v", i, a[i])
		}
	}
	if !errors.Is(a[2].Err, mr.ErrAuthorizationRejected) || !errors.Is(a[0].Err, errIncomplete) {
		t.Errorf("forbidden=%v partial=%v", a[2].Err, a[0].Err)
	}
	if a[1] != (mr.MergeRequestAnswer{}) {
		t.Errorf("inaccessible=%+v", a[1])
	}
	if p := a[4].MergeRequest; p == nil || p.CanMerge || p.State != mr.MergeRequestClosed || p.MergeStatus != "blocked" || p.Pipeline != nil {
		t.Errorf("closed=%+v", p)
	}
	if p := a[5].MergeRequest; p == nil || p.State != mr.MergeRequestMerged || p.MergeSHA != "actual" {
		t.Errorf("merged=%+v", p)
	}
	if p := a[7].MergeRequest; p == nil || p.Pipeline != nil {
		t.Errorf("empty=%+v", p)
	}
}

func TestPullRequestBatchErrors(t *testing.T) {
	for body, want := range map[string]error{`{}`: errIncomplete, `{"errors":[{"message":"private"}]}`: errIncomplete, `{"errors":[{"type":"RATE_LIMITED","path":["q0"]}]}`: mr.ErrRateLimited, `{"errors":[{"type":"UNAUTHORIZED"}]}`: mr.ErrAuthorizationRejected} {
		c := pullClient(t, func(w http.ResponseWriter, _ *http.Request, _ string) { io.WriteString(w, body) })
		a, err := c.ReadMergeRequests(t.Context(), "owner", []mr.MergeRequestQuery{{MergeRequestRef: pullRef}})
		if len(a) != 0 || !errors.Is(err, want) || strings.Contains(err.Error(), "private") {
			t.Errorf("answers=%v err=%v", a, err)
		}
	}
}

func TestPullRequestJobsUseCurrentAttemptsOfRequestedSHA(t *testing.T) {
	old := strings.NewReplacer("161337379394", "21", "SUCCESS", "FAILURE", "21:43:37", "21:49:37").Replace(run)
	second := strings.NewReplacer("W_ci", "W_other", `"CI"`, `"Other"`).Replace(run)
	olderStatus := strings.NewReplacer("FAILURE", "SUCCESS", "21:44", "21:38").Replace(status)
	c := pullClient(t, func(w http.ResponseWriter, _ *http.Request, body string) {
		if !strings.Contains(body, `"q0SHA":"reviewed"`) || !strings.Contains(body, `"q0Number":42`) {
			t.Error("wrong commit or PR")
		}
		fmt.Fprintf(w, `{"data":{"q0":{"object":{"oid":"reviewed","statusCheckRollup":%s}}}}`, rollup(run, old, status, second, olderStatus))
	})
	jobs, more, err := c.ReadPipelineJobs(t.Context(), "owner", pullRef, "reviewed", 1)
	if err != nil || more || len(jobs) != 3 {
		t.Fatal(jobs, more, err)
	}
	if jobs[0].Runs != 2 || !jobs[0].Optional || jobs[0].Status != "failed" || jobs[0].URL != "https://ci.example/test" || jobs[1].Stage != "CI" || jobs[1].Name != "Go" || jobs[1].Runs != 2 || jobs[1].Duration != 241*time.Second || jobs[1].Status != "success" || jobs[2].Stage != "Other" {
		t.Fatalf("%+v", jobs)
	}
}

func TestChecksWithoutJobLinks(t *testing.T) {
	const link = "https://github.com/team/api/pull/42/checks"
	noTarget := strings.Replace(status, `"targetUrl":"https://ci.example/test",`, "", 1)
	noURL := strings.Replace(run, "https://github.com/team/api/runs/161337379394", "", 1)
	c := commit{StatusCheckRollup: json.RawMessage(rollup(noTarget, noURL))}
	_, jobs, _, err := c.checks(link)
	if err != nil || len(jobs) != 2 || jobs[0].Stage != "Commit statuses" || jobs[0].URL != link || jobs[1].URL != link {
		t.Fatal(jobs, err)
	}
}

func TestCheckOutcomes(t *testing.T) {
	for conclusion, want := range map[string]string{"SUCCESS": "success", "SKIPPED": "success", "NEUTRAL": "success", "FAILURE": "failed", "TIMED_OUT": "failed", "CANCELLED": "failed", "ACTION_REQUIRED": "manual"} {
		c := commit{StatusCheckRollup: json.RawMessage(rollup(strings.Replace(run, "SUCCESS", conclusion, 1)))}
		p, _, _, err := c.checks("")
		if err != nil || p.Status != want || p.FinishedAt == nil || p.ID != p.FinishedAt.UnixMilli() {
			t.Errorf("%s: %+v %v", conclusion, p, err)
		}
	}
	for state, want := range map[string]string{"IN_PROGRESS": "running", "QUEUED": "running", "WAITING": "manual"} {
		raw := strings.NewReplacer("COMPLETED", state, `"SUCCESS"`, "null", `"2026-12-27T21:43:37Z"`, "null").Replace(run)
		p, _, _, err := (commit{StatusCheckRollup: json.RawMessage(rollup(raw))}).checks("")
		if err != nil || p.Status != want || p.ID != time.Date(2026, 12, 27, 21, 39, 36, 0, time.UTC).UnixMilli() {
			t.Errorf("%s: %+v %v", state, p, err)
		}
	}
}

func TestChecksWithoutRunTimestamps(t *testing.T) {
	const date = "2026-12-27T20:00:00Z"
	for _, tc := range []struct {
		status, conclusion, want string
		id                       int64
	}{
		{"QUEUED", "null", "running", 0},
		{"WAITING", "null", "manual", time.Date(2026, 12, 27, 20, 0, 0, 0, time.UTC).UnixMilli()},
	} {
		body := pullRepo(rollup(fmt.Sprintf(`{"__typename":"CheckRun","name":"Build","databaseId":9,"status":%q,
   "conclusion":%s,"isRequired":true,"startedAt":null,"completedAt":null}`, tc.status, tc.conclusion)))
		body = strings.Replace(body, `"oid":"head"`, `"oid":"head","committedDate":"`+date+`"`, 1)
		client := pullClient(t, func(w http.ResponseWriter, _ *http.Request, query string) {
			if !strings.Contains(query, "committedDate") {
				t.Error("missing fallback date")
			}
			fmt.Fprintf(w, `{"data":{"q0":%s}}`, body)
		})
		a, err := client.ReadMergeRequests(t.Context(), "owner", []mr.MergeRequestQuery{{MergeRequestRef: pullRef}})
		if err != nil || len(a) != 1 || a[0].Err != nil || a[0].MergeRequest == nil {
			t.Fatalf("%s: %+v %v", tc.status, a, err)
		}
		if p := a[0].MergeRequest.Pipeline; p == nil || p.Status != tc.want || p.ID != tc.id || p.FinishedAt != nil {
			t.Errorf("%s: %+v", tc.status, p)
		}
	}
}

func TestBuildChecksOnlyCoalesceActualRetries(t *testing.T) {
	const (
		appA  = `{"app":{"id":"A_first","name":"Builder"},"workflowRun":null}`
		appB  = `{"app":{"id":"A_second","name":"Builder"},"workflowRun":null}`
		push  = `{"workflowRun":{"event":"push","workflow":{"id":"W_main","name":"CI"}}}`
		pull  = `{"workflowRun":{"event":"pull_request","workflow":{"id":"W_main","name":"CI"}}}`
		other = `{"workflowRun":{"event":"push","workflow":{"id":"W_other","name":"CI"}}}`
	)
	build := func(id int, suite, state, conclusion string) string {
		return fmt.Sprintf(`{"__typename":"CheckRun","databaseId":%d,"name":"Build","status":%q,
  "conclusion":%s,"isRequired":true,"startedAt":"2026-12-27T21:39:36Z","checkSuite":%s}`, id, state, conclusion, suite)
	}
	for _, tc := range []struct {
		name, first, second, stage, want string
		jobs, runs                       int
	}{
		{"distinct apps", build(1, appA, "IN_PROGRESS", "null"), appB, "Builder", "running", 2, 1},
		{"distinct events", build(1, push, "COMPLETED", `"FAILURE"`), pull, "CI", "failed", 2, 1},
		{"distinct workflows", build(1, push, "COMPLETED", `"FAILURE"`), other, "CI", "failed", 2, 1},
		{"unknown sources", build(1, "{}", "IN_PROGRESS", "null"), "{}", "", "running", 2, 1},
		{"workflow retry", build(1, push, "COMPLETED", `"FAILURE"`), push, "CI", "success", 1, 2},
		{"app retry", build(1, appA, "COMPLETED", `"FAILURE"`), appA, "Builder", "success", 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The newest run comes first in the page.
			newer := build(2, tc.second, "COMPLETED", `"SUCCESS"`)
			c := commit{StatusCheckRollup: json.RawMessage(rollup(newer, tc.first))}
			pipe, jobs, _, err := c.checks("")
			if err != nil || pipe == nil || pipe.Status != tc.want || len(jobs) != tc.jobs {
				t.Fatalf("pipeline=%+v jobs=%+v err=%v", pipe, jobs, err)
			}
			for _, job := range jobs {
				if job.Stage != tc.stage || job.Runs != tc.runs {
					t.Errorf("job=%+v", job)
				}
			}
		})
	}
}

func TestLargeCheckRollup(t *testing.T) {
	nodes := make([]string, 100)
	for i := range nodes {
		nodes[i] = strings.Replace(run, `"name":"Go"`, fmt.Sprintf(`"name":"Build %d"`, i), 1)
	}
	nodes[0] = strings.NewReplacer("SUCCESS", "FAILURE", `"isRequired":true`, `"isRequired":false`).Replace(nodes[0])

	for _, tc := range []struct {
		state string
		next  bool
		total int
		want  string
	}{
		{"SUCCESS", true, 130, "success"},
		{"FAILURE", true, 130, "failed"},
		{"PENDING", true, 130, "running"},
		{"ERROR", false, 130, "failed"},
		{"EXPECTED", true, 100, "running"},
	} {
		t.Run(tc.state, func(t *testing.T) {
			data := fmt.Sprintf(`{"state":%q,"contexts":{"totalCount":%d,"pageInfo":{"hasNextPage":%t},"nodes":[%s]}}`, tc.state, tc.total, tc.next, strings.Join(nodes, ","))
			client := pullClient(t, func(w http.ResponseWriter, _ *http.Request, query string) {
				if !strings.Contains(query, "statusCheckRollup { state") {
					t.Error("missing rollup state")
				}
				object := `{"object":{"oid":"merged","statusCheckRollup":` + data + `}}`
				if strings.Contains(query, `"q0SHA"`) {
					fmt.Fprintf(w, `{"data":{"q0":%s}}`, object)
					return
				}
				fmt.Fprintf(w, `{"data":{"q0":%s,"q1":%s}}`, pullRepo(data), object)
			})
			a, err := client.ReadMergeRequests(t.Context(), "owner", []mr.MergeRequestQuery{
				{MergeRequestRef: pullRef}, {MergeRequestRef: pullRef, MergeSHA: "merged"},
			})
			if err != nil || len(a) != 2 || a[0].Err != nil || a[1].Err != nil || a[0].MergeRequest == nil {
				t.Fatal(a, err)
			}
			for _, p := range []*mr.Pipeline{a[0].MergeRequest.Pipeline, a[1].Pipeline} {
				if p == nil || p.Status != tc.want || len(p.Stages) != 1 || p.Stages[0].Status != "failed" ||
					len(p.FailedJobs) != 1 || p.FailedJobs[0] != "Build 0" || len(p.OptionalFailedJobs) != 0 || !p.FailedJobsMore {
					t.Fatalf("pipeline=%+v", p)
				}
			}
			jobs, more, err := client.ReadPipelineJobs(t.Context(), "owner", pullRef, "merged", 1)
			if err != nil || !more || len(jobs) != 100 || jobs[0].Optional || jobs[0].Status != "failed" {
				t.Fatalf("jobs=%d more=%v err=%v", len(jobs), more, err)
			}
		})
	}
}

func TestSuccessfulGraphQLWithNoRemainingRequests(t *testing.T) {
	calls := 0
	c := pullClient(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
		calls++
		w.Header().Set("X-RateLimit-Remaining", "0")
		fmt.Fprintf(w, `{"data":{"q0":%s}}`, pullRepo("null"))
	})
	for range 2 {
		a, err := c.ReadMergeRequests(t.Context(), "owner", []mr.MergeRequestQuery{{MergeRequestRef: pullRef}})
		if err != nil || len(a) != 1 || a[0].MergeRequest == nil {
			t.Fatal(a, err)
		}
	}
	if calls != 2 {
		t.Fatalf("requests=%d", calls)
	}
}

func TestWhichSourceBranchesCanBeDeleted(t *testing.T) {
	for name, tc := range map[string]struct {
		base, cross string
		want        bool
	}{
		"own branch":             {`{"name":"main"}`, "false", true},
		"fork":                   {`{"name":"main"}`, "true", false},
		"default branch":         {`{"name":"topic"}`, "false", false},
		"unknown default branch": {`null`, "false", false},
	} {
		t.Run(name, func(t *testing.T) {
			body := strings.Replace(pullRepo(rollup(run)), `"id":"R_api",`, `"id":"R_api","defaultBranchRef":`+tc.base+`,`, 1)
			body = strings.Replace(body, `"isCrossRepository":false`, `"isCrossRepository":`+tc.cross, 1)
			client := pullClient(t, func(w http.ResponseWriter, _ *http.Request, query string) {
				if !strings.Contains(query, "defaultBranchRef { name }") {
					t.Error("missing the default branch")
				}
				fmt.Fprintf(w, `{"data":{"q0":%s}}`, body)
			})
			a, err := client.ReadMergeRequests(t.Context(), "owner", []mr.MergeRequestQuery{{MergeRequestRef: pullRef}})
			if err != nil || a[0].MergeRequest == nil || a[0].MergeRequest.CanDeleteBranch != tc.want {
				t.Fatalf("%+v %v", a, err)
			}
		})
	}
}
