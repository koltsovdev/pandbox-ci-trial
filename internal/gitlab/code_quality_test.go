package gitlab

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/apiconnections"
)

// failedJobs is the answer about a pipeline whose jobs all failed with a
// Code Quality report.
func failedJobs(names ...string) string {
	jobs := make([]string, 0, len(names))
	for index, name := range names {
		jobs = append(jobs, fmt.Sprintf(`{"id":"gid://gitlab/Ci::Build/%d","name":%q,"status":"FAILED","stage":{"name":"test"},"artifacts":{"nodes":[{"fileType":"TRACE"},{"fileType":"CODEQUALITY"}]}}`, index+1, name))
	}
	return `{"data":{"project":{"pipeline":{"sha":"head","stages":{"nodes":[{"name":"test"}]},"jobs":{"nodes":[` + strings.Join(jobs, ",") + `]}}}}}`
}

// codeQualityOf reads the report of the only failed job, which GitLab
// answers with handle.
func codeQualityOf(t *testing.T, handle http.HandlerFunc) (*CodeQuality, *Client) {
	t.Helper()
	client := mergeRequestClient(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		if r.URL.Path == "/api/graphql" {
			_, _ = io.WriteString(w, failedJobs("lint"))
			return
		}
		if got := r.URL.EscapedPath() + "?" + r.URL.RawQuery; got != "/api/v4/projects/team%2Fapi/jobs/1/artifacts?file_type=codequality" {
			t.Errorf("report = %s", got)
		}
		handle(w, r)
	})
	client.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client.storage = client.http
	jobs, _, err := client.ReadPipelineJobs(t.Context(), "owner", MergeRequestRef{Project: "team/api"}, "", 42)
	if err != nil || len(jobs) != 1 || jobs[0].CodeQuality == nil {
		t.Fatalf("jobs = %+v, %v", jobs, err)
	}
	return jobs[0].CodeQuality, client
}

func TestCodeQualityFindings(t *testing.T) {
	report, client := codeQualityOf(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `[
			{"description":"Strange","severity":"odd","location":{"path":""}},
			{"description":"Note","severity":"info","location":{"path":"a.go"}},
			{"description":"Slow","severity":"minor","location":{"path":"./src/a b#.go","lines":{"begin":7}}},
			{"description":"Leak","severity":"BLOCKER","location":{"path":"b.go","positions":{"begin":{"line":3}}}}]`)
	})
	page := client.baseURL.String() + "/team/api/-/blob/head/"
	if want := (&CodeQuality{Findings: []Finding{
		{Severity: "blocker", Description: "Leak", Path: "b.go", Line: 3, URL: page + "b.go#L3"},
		{Severity: "minor", Description: "Slow", Path: "src/a b#.go", Line: 7, URL: page + "src/a%20b%23.go#L7"},
		{Severity: "info", Description: "Note", Path: "a.go", URL: page + "a.go"},
		{Severity: "odd", Description: "Strange"},
	}}); !reflect.DeepEqual(report, want) {
		t.Fatalf("report = %+v", report)
	}
}

func TestCodeQualityKeepsTheMostSevereFindings(t *testing.T) {
	report, _ := codeQualityOf(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `[`+strings.Repeat(`{"severity":"minor"},`, codeQualityFindings+1)+`{"severity":"critical"}]`)
	})
	if len(report.Findings) != codeQualityFindings || report.More != 2 || report.Findings[0].Severity != "critical" || report.Unreadable {
		t.Fatalf("%d findings, %d more, first %+v", len(report.Findings), report.More, report.Findings[0])
	}
}

// A report that could not be read must not look like one without findings.
func TestCodeQualityUnreadable(t *testing.T) {
	for name, handle := range map[string]http.HandlerFunc{
		"no access": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) },
		"expired":   func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) },
		"broken":    func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `[{"severity":"major"},`) },
		"not a list": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"message":"no"}`)
		},
		"too large": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `[{"description":"`+strings.Repeat("x", codeQualityBytes)+`"}]`)
		},
		"sign-in page": func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/users/sign_in", http.StatusFound) },
		"plain HTTP": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://storage.example/report", http.StatusFound)
		},
	} {
		t.Run(name, func(t *testing.T) {
			if report, _ := codeQualityOf(t, handle); !reflect.DeepEqual(report, &CodeQuality{Unreadable: true}) {
				t.Fatalf("report = %+v", report)
			}
		})
	}
}

func TestCodeQualityFromStorageWithoutTheToken(t *testing.T) {
	answer := `[{"severity":"major","description":"Found"}]`
	storage := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != "" || r.URL.RawQuery != "signature=1" {
			t.Errorf("storage was asked for %s with %v", r.URL, r.Header)
		}
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(storage.Close)
	redirect := func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, storage.URL+"/report?signature=1", http.StatusFound)
	}
	if report, _ := codeQualityOf(t, redirect); report.Unreadable || len(report.Findings) != 1 || report.Findings[0].Description != "Found" {
		t.Fatalf("report = %+v", report)
	}
	answer = `[{"description":"` + strings.Repeat("x", codeQualityBytes) + `"}]`
	if report, _ := codeQualityOf(t, redirect); !report.Unreadable {
		t.Fatalf("a large report = %+v", report)
	}
}

// A link must not lead to services of the machine Pandbox runs on.
func TestCodeQualityStorageIsNotThisMachine(t *testing.T) {
	client, err := NewClient("https://gitlab.example", fixedToken("secret"))
	if err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{"https://127.0.0.1/report", "https://169.254.169.254/latest"} {
		if _, err := client.download(t.Context(), link); !errors.Is(err, apiconnections.ErrDestinationDenied) {
			t.Errorf("%s = %v", link, err)
		}
	}
}

// Only the last run of a failed job is asked for its report.
func TestCodeQualityOnlyOfFailedJobs(t *testing.T) {
	client := mergeRequestClient(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		if r.URL.Path != "/api/graphql" {
			t.Errorf("read %s", r.URL)
		}
		answer := failedJobs("passed", "retried", "plain")
		answer = strings.Replace(answer, `"passed","status":"FAILED"`, `"passed","status":"SUCCESS"`, 1)
		answer = strings.Replace(answer, `"retried",`, `"retried","retried":true,`, 1)
		at := strings.Index(answer, `"plain"`)
		_, _ = io.WriteString(w, answer[:at]+strings.Replace(answer[at:], "CODEQUALITY", "ARCHIVE", 1))
	})
	jobs, _, err := client.ReadPipelineJobs(t.Context(), "owner", MergeRequestRef{Project: "team/api"}, "", 42)
	if err != nil || len(jobs) != 2 || jobs[0].CodeQuality != nil || jobs[1].CodeQuality != nil {
		t.Fatalf("jobs = %+v, %v", jobs, err)
	}
}
