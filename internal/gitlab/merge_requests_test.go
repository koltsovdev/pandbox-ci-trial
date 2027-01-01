package gitlab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/mergerequest"
)

// mergeRequestPage is what stands between a project and the number.
const mergeRequestPage = "/-/merge_requests/"

// mergeRequestClient answers every request with handle, which gets its body.
func mergeRequestClient(t *testing.T, handle func(w http.ResponseWriter, r *http.Request, body string)) *Client {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != "secret" {
			t.Errorf("%s %s came without the token", r.Method, r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		handle(w, r, string(body))
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(server.URL, fixedToken("secret"))
	if err != nil {
		t.Fatal(err)
	}
	client.http = server.Client()
	return client
}

func TestMergeRequestLinks(t *testing.T) {
	client, err := NewClient("https://gitlab.example:8443", fixedToken("secret"))
	if err != nil {
		t.Fatal(err)
	}
	for link, want := range map[string]MergeRequestRef{
		"https://gitlab.example:8443/team/api" + mergeRequestPage + "12":                 {Project: "team/api", IID: 12},
		" https://GitLab.example:8443/team/sub/api" + mergeRequestPage + "7/diffs?a=1#b": {Project: "team/sub/api", IID: 7},
		"https://gitlab.example:8443/team/api/merge_requests/12":                         {Project: "team/api", IID: 12},
	} {
		if got, err := client.ParseMergeRequestURL(link); err != nil || got != want {
			t.Errorf("%s = %+v, %v", link, got, err)
		}
	}
	for link, want := range map[string]error{
		"https://gitlab.com/team/api" + mergeRequestPage + "12":         ErrOtherGitLab,
		"https://gitlab.example/team/api" + mergeRequestPage + "12":     ErrOtherGitLab,
		"http://gitlab.example:8443/team/api" + mergeRequestPage + "12": ErrNotMergeRequest,
		"https://gitlab.example:8443/team/api/-/issues/12":              ErrNotMergeRequest,
		"https://gitlab.example:8443/team/api" + mergeRequestPage + "0": ErrNotMergeRequest,
		"https://gitlab.example:8443/team/api/-/merge_requests/new":     ErrNotMergeRequest,
		"https://gitlab.example:8443/api" + mergeRequestPage + "12":     ErrNotMergeRequest,
		"!12": ErrNotMergeRequest,
	} {
		if got, err := client.ParseMergeRequestURL(link); !errors.Is(err, want) {
			t.Errorf("%s = %+v, %v, want %v", link, got, err, want)
		}
	}
}

func TestReadMergeRequestsAsksForAllAtOnce(t *testing.T) {
	calls := 0
	client := mergeRequestClient(t, func(w http.ResponseWriter, r *http.Request, body string) {
		calls++
		var query graphQuery
		if r.Method != http.MethodPost || r.URL.Path != "/api/graphql" || r.Header.Get("Content-Type") != "application/json" || json.Unmarshal([]byte(body), &query) != nil {
			t.Errorf("request = %s %s %s", r.Method, r.URL.Path, body)
		}
		want := map[string]any{"q0path": "team/api", "q0iid": "12", "q1path": "team/web", "q1sha": "merge", "q1ref": "main", "q2path": "team/gone", "q2iid": "3"}
		if !reflect.DeepEqual(query.Variables, want) || strings.Contains(query.Query, "team/") || !strings.Contains(query.Query, "removeSourceBranch") {
			t.Errorf("variables = %v, query = %s", query.Variables, query.Query)
		}
		_, _ = io.WriteString(w, `{"data":{
			"q0":{"mergeRequest":{"state":"opened","title":"Retry once","webUrl":"https://gitlab.example/team/api`+mergeRequestPage+`12","draft":true,"detailedMergeStatus":"DRAFT_STATUS",
				"sourceBranch":"retry","targetBranch":"main","diffHeadSha":"head","mergeCommitSha":null,"userPermissions":{"canMerge":true,"removeSourceBranch":true},
				"diffStatsSummary":{"fileCount":3,"additions":20,"deletions":4},
				"headPipeline":{"id":"gid://gitlab/Ci::Pipeline/42","path":"/team/api/-/pipelines/42","status":"SUCCESS","duration":90,"finishedAt":"2026-12-26T10:00:00Z",
					"stages":{"nodes":[{"name":"test","status":"success"}]},
					"jobs":{"nodes":[{"name":"lint","allowFailure":true}]}}}},
			"q1":{"pipelines":{"nodes":[{"id":"gid://gitlab/Ci::Pipeline/43","path":"/team/web/-/pipelines/43","status":"FAILED","duration":61,"finishedAt":null,
				"stages":{"nodes":[]},"jobs":{"nodes":[{"name":"deploy","allowFailure":false}]}}]}},
			"q2":null}}`)
	})
	answers, err := client.ReadMergeRequests(t.Context(), "owner", []MergeRequestQuery{
		{MergeRequestRef: MergeRequestRef{Project: "team/api", IID: 12}},
		{MergeRequestRef: MergeRequestRef{Project: "team/web", IID: 5}, Branch: "main", MergeSHA: "merge"},
		{MergeRequestRef: MergeRequestRef{Project: "team/gone", IID: 3}},
	})
	if err != nil || len(answers) != 3 || calls != 1 {
		t.Fatalf("answers = %+v, %v after %d calls", answers, err, calls)
	}
	finished := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	if got, want := answers[0].MergeRequest, (&MergeRequest{Title: "Retry once", URL: "https://gitlab.example/team/api" + mergeRequestPage + "12", SourceBranch: "retry", TargetBranch: "main",
		State: "opened", Draft: true, MergeStatus: "draft_status", SHA: "head", CanMerge: true, CanDeleteBranch: true, Files: 3, Additions: 20, Deletions: 4,
		Pipeline: &Pipeline{ID: 42, URL: client.baseURL.String() + "/team/api/-/pipelines/42", Status: "success", Duration: 90 * time.Second, FinishedAt: &finished,
			Stages: []PipelineStage{{Name: "test", Status: "success"}}, OptionalFailedJobs: []string{"lint"}}}); !reflect.DeepEqual(got, want) {
		t.Errorf("merge request = %+v, pipeline %+v", got, got.Pipeline)
	}
	if got := answers[1]; got.MergeRequest != nil || got.Pipeline == nil || got.Pipeline.ID != 43 || !reflect.DeepEqual(got.Pipeline.FailedJobs, []string{"deploy"}) {
		t.Errorf("pipeline after the merge = %+v", got.Pipeline)
	}
	if got := answers[2]; got.MergeRequest != nil || got.Pipeline != nil {
		t.Errorf("a project without access = %+v", got)
	}
}

// GitLab is asked for ten failed jobs, so ten can be all or only the first.
func TestFailedJobsMayBeCut(t *testing.T) {
	if !strings.Contains(pipelineFields, fmt.Sprintf("jobs(statuses: [FAILED], retried: false, first: %d)", failedJobLimit)) {
		t.Fatal("the query asks for another number of failed jobs")
	}
	for failed, more := range map[int]bool{0: false, failedJobLimit - 1: false, failedJobLimit: true} {
		var node pipelineNode
		for index := range failed {
			node.Jobs.Nodes = append(node.Jobs.Nodes, struct {
				Name         string `json:"name"`
				AllowFailure bool   `json:"allowFailure"`
			}{fmt.Sprint("job ", index), index%2 == 1})
		}
		client := mergeRequestClient(t, func(http.ResponseWriter, *http.Request, string) {})
		got := client.pipeline(&node)
		if len(got.FailedJobs)+len(got.OptionalFailedJobs) != failed || got.FailedJobsMore != more {
			t.Errorf("%d failed jobs = %+v", failed, got)
		}
	}
}

func TestReadMergeRequestsSplitsLongLists(t *testing.T) {
	var sizes []int
	client := mergeRequestClient(t, func(w http.ResponseWriter, _ *http.Request, body string) {
		var query graphQuery
		_ = json.Unmarshal([]byte(body), &query)
		data := map[string]any{}
		for index := range len(query.Variables) / 2 {
			data[alias(index)] = map[string]any{"mergeRequest": map[string]any{"title": query.Variables[alias(index)+"iid"]}}
		}
		sizes = append(sizes, len(data))
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	})
	var queries []MergeRequestQuery
	for iid := 1; iid <= 7; iid++ {
		queries = append(queries, MergeRequestQuery{MergeRequestRef: MergeRequestRef{Project: "team/api", IID: iid}})
	}
	answers, err := client.ReadMergeRequests(t.Context(), "owner", queries)
	if err != nil || len(answers) != 7 || !reflect.DeepEqual(sizes, []int{5, 2}) {
		t.Fatalf("%d answers in %v, %v", len(answers), sizes, err)
	}
	for index, answer := range answers {
		if answer.MergeRequest.Title != fmt.Sprint(index+1) {
			t.Errorf("answer %d is of !%s", index, answer.MergeRequest.Title)
		}
	}
}

// Errors come beside data that lacks a part: it must not look like a merge
// request that is gone.
func TestReadMergeRequestsRefusesPartialAnswers(t *testing.T) {
	for _, answer := range []string{`{"data":{"q0":null},"errors":[{"message":"timeout"}]}`, `{"data":null}`, `{"data":{}}`} {
		client := mergeRequestClient(t, func(w http.ResponseWriter, _ *http.Request, _ string) { _, _ = io.WriteString(w, answer) })
		if answers, err := client.ReadMergeRequests(t.Context(), "owner", []MergeRequestQuery{{MergeRequestRef: MergeRequestRef{Project: "team/api", IID: 12}}}); err == nil {
			t.Errorf("%s = %+v", answer, answers)
		}
	}
}

func TestReadPipelineJobs(t *testing.T) {
	client := mergeRequestClient(t, func(w http.ResponseWriter, _ *http.Request, body string) {
		if !strings.Contains(body, `"id":"gid://gitlab/Ci::Pipeline/42"`) || !strings.Contains(body, `"path":"team/api"`) {
			t.Errorf("query = %s", body)
		}
		_, _ = io.WriteString(w, `{"data":{"project":{"pipeline":{"stages":{"nodes":[{"name":"test"},{"name":"deploy"}]},"jobs":{"pageInfo":{"hasNextPage":true},"nodes":[
			{"name":"production","status":"MANUAL","duration":null,"allowFailure":true,"retried":false,"webPath":"/team/api/-/jobs/4","stage":{"name":"deploy"}},
			{"name":"unit","status":"SUCCESS","duration":62,"allowFailure":false,"retried":false,"webPath":"/team/api/-/jobs/3","stage":{"name":"test"}},
			{"name":"unit","status":"FAILED","duration":60,"allowFailure":false,"retried":true,"webPath":"/team/api/-/jobs/2","stage":{"name":"test"}},
			{"name":"lint","status":"FAILED","duration":5,"allowFailure":true,"retried":false,"webPath":"/team/api/-/jobs/1","stage":{"name":"test"}}]}}}}}`)
	})
	jobs, more, err := client.ReadPipelineJobs(t.Context(), "owner", MergeRequestRef{Project: "team/api"}, "", 42)
	page := client.baseURL.String() + "/team/api/-/jobs/"
	if want := []PipelineJob{
		{Name: "lint", Stage: "test", Status: "failed", URL: page + "1", Optional: true, Duration: 5 * time.Second, Runs: 1},
		{Name: "unit", Stage: "test", Status: "success", URL: page + "3", Duration: 62 * time.Second, Runs: 2},
		{Name: "production", Stage: "deploy", Status: "manual", URL: page + "4", Optional: true, Runs: 1},
	}; err != nil || !more || !reflect.DeepEqual(jobs, want) {
		t.Fatalf("jobs = %+v, %t, %v", jobs, more, err)
	}
	client = mergeRequestClient(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
		_, _ = io.WriteString(w, `{"data":{"project":null}}`)
	})
	if _, _, err := client.ReadPipelineJobs(t.Context(), "owner", MergeRequestRef{Project: "team/api"}, "", 42); !errors.Is(err, ErrResourceNotFound) {
		t.Fatalf("without access = %v", err)
	}
}

func TestMergeAndCloseNameWhatTheUserSaw(t *testing.T) {
	var got []string
	client := mergeRequestClient(t, func(w http.ResponseWriter, r *http.Request, body string) {
		got = append(got, r.Method+" "+r.URL.EscapedPath()+" "+body)
		_, _ = io.WriteString(w, `{"state":"merged"}`)
	})
	ref := MergeRequestRef{Project: "team/sub/api", IID: 12}
	for _, deleteBranch := range []bool{true, false} {
		if err := client.Merge(t.Context(), "owner", ref, "head", deleteBranch); err != nil {
			t.Fatal(err)
		}
	}
	if err := client.Close(t.Context(), "owner", ref); err != nil {
		t.Fatal(err)
	}
	if err := client.Merge(t.Context(), "owner", ref, "", true); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("a merge of any commit = %v", err)
	}
	if want := []string{
		`PUT /api/v4/projects/team%2Fsub%2Fapi/merge_requests/12/merge {"sha":"head","should_remove_source_branch":true}`,
		`PUT /api/v4/projects/team%2Fsub%2Fapi/merge_requests/12/merge {"sha":"head","should_remove_source_branch":false}`,
		`PUT /api/v4/projects/team%2Fsub%2Fapi/merge_requests/12 {"state_event":"close"}`,
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("requests = %q", got)
	}
}

func TestMergeRefusals(t *testing.T) {
	for status, want := range map[int]error{
		http.StatusConflict: ErrChanged, http.StatusMethodNotAllowed: ErrInvalidRequest, http.StatusUnprocessableEntity: ErrInvalidRequest,
		http.StatusUnauthorized: ErrAuthorizationRejected, http.StatusForbidden: ErrAuthorizationRejected, http.StatusNotFound: ErrResourceNotFound,
	} {
		client := mergeRequestClient(t, func(w http.ResponseWriter, _ *http.Request, _ string) { w.WriteHeader(status) })
		if err := client.Merge(t.Context(), "owner", MergeRequestRef{Project: "team/api", IID: 12}, "head", false); !errors.Is(err, want) {
			t.Errorf("status %d = %v, want %v", status, err, want)
		}
	}
}

// Reads, merges and the repository list share one pause.
func TestMergeRequestsKeepTheRateLimitPause(t *testing.T) {
	calls := 0
	client := mergeRequestClient(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
		calls++
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	ref := MergeRequestRef{Project: "team/api", IID: 12}
	if _, err := client.ReadMergeRequests(t.Context(), "owner", []MergeRequestQuery{{MergeRequestRef: ref}}); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("read = %v", err)
	}
	if err := client.Merge(t.Context(), "owner", ref, "head", false); !errors.Is(err, ErrRateLimited) || calls != 1 {
		t.Fatalf("merge during the pause = %v after %d calls", err, calls)
	}
}

func TestCanDecideNeedsTheAPIScope(t *testing.T) {
	for scopes, want := range map[string]bool{`["api"]`: true, `["read_api","write_repository"]`: false} {
		client := mergeRequestClient(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
			_, _ = io.WriteString(w, `{"active":true,"scopes":`+scopes+`}`)
		})
		if got, err := client.CanDecide(t.Context(), "owner"); err != nil || got != want {
			t.Errorf("%s = %t, %v", scopes, got, err)
		}
	}
}

func TestPipelineFinished(t *testing.T) {
	for status, want := range map[string]bool{"success": true, "failed": true, "canceled": true, "skipped": true, "manual": true,
		"created": false, "waiting_for_resource": false, "pending": false, "running": false, "canceling": false, "scheduled": false} {
		if got := (Pipeline{Status: status}).Finished(); got != want {
			t.Errorf("%s = %t", status, got)
		}
	}
}

func TestMergeWriteConnectionEvidence(t *testing.T) {
	for _, fault := range []string{"dial", "lost", "server", "limited"} {
		t.Run(fault, func(t *testing.T) {
			var calls atomic.Int32
			client := mergeRequestClient(t, func(w http.ResponseWriter, r *http.Request, _ string) {
				calls.Add(1)
				if r.Method != http.MethodPut {
					t.Error(r.Method)
				}
				switch fault {
				case "lost":
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					conn.Close()
				case "limited":
					w.Header().Set("Retry-After", "37")
					w.WriteHeader(http.StatusTooManyRequests)
				default:
					w.WriteHeader(http.StatusBadGateway)
				}
			})
			if fault == "dial" {
				client.http.Transport = &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
					return nil, errors.New("unreachable")
				}}
			}
			err := client.MergePrepared(t.Context(), "owner", MergeRequestRef{Project: "team/api", IID: 12}, &MergeRequest{SHA: "head"}, false)
			if err == nil {
				t.Fatal("unexpected success")
			}
			if fault == "dial" {
				if !errors.Is(err, mergerequest.ErrNotSent) || calls.Load() != 0 {
					t.Fatal(err, calls.Load())
				}
				return
			}
			if calls.Load() != 1 || errors.Is(err, mergerequest.ErrNotSent) || errors.Is(err, ErrRateLimited) != (fault == "limited") {
				t.Fatal(err, calls.Load())
			}
		})
	}
}
