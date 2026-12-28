package github

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	mr "github.com/koltsovdev/pandbox/internal/mergerequest"
)

const settings = `{"data":{"repository":{"id":"R_api","mergeCommitAllowed":true,"squashMergeAllowed":true,"rebaseMergeAllowed":true,
 "pullRequest":{"headRefName":"feature/topic","headRefOid":"reviewed","isCrossRepository":false}}}}`

func TestMergeAndCompareBeforeDelete(t *testing.T) {
	for _, tc := range []struct {
		name, method  string
		fork, keep    bool
		deletionError error
	}{
		{name: "prefer merge", method: "merge"},
		{name: "squash fork without deleting", method: "squash", fork: true},
		{name: "keep branch", method: "rebase", keep: true},
		{name: "branch advanced", method: "squash", deletionError: errIncomplete},
		{name: "limited during cleanup", method: "merge", deletionError: ErrRateLimited},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
			defer slog.SetDefault(previous)
			calls := 0
			c := pullClient(t, func(w http.ResponseWriter, r *http.Request, body string) {
				calls++
				switch calls {
				case 1:
					if r.Method != "POST" || r.URL.Path != "/graphql" || !strings.Contains(body, "isCrossRepository") || !strings.Contains(body, `"number":42`) || strings.Contains(body, "viewerDefaultMergeMethod") {
						t.Error("wrong settings query")
					}
					result := settings
					if tc.method != "merge" {
						result = strings.Replace(result, `"mergeCommitAllowed":true`, `"mergeCommitAllowed":false`, 1)
					}
					if tc.method == "rebase" {
						result = strings.Replace(result, `"squashMergeAllowed":true`, `"squashMergeAllowed":false`, 1)
					}
					if tc.fork {
						result = strings.Replace(result, `"isCrossRepository":false`, `"isCrossRepository":true`, 1)
					}
					io.WriteString(w, result)
				case 2:
					var got map[string]string
					if r.Method != "PUT" || r.URL.Path != "/repos/team/api/pulls/42/merge" || json.Unmarshal([]byte(body), &got) != nil || !reflect.DeepEqual(got, map[string]string{"sha": "reviewed", "merge_method": tc.method}) {
						t.Errorf("merge = %s %s %s", r.Method, r.URL.Path, body)
					}
					io.WriteString(w, `{"merged":true,"sha":"merged"}`)
				case 3:
					var q graphQuery
					input := map[string]any{"repositoryId": "R_api", "refUpdates": []any{map[string]any{"name": "refs/heads/feature/topic", "beforeOid": "reviewed", "afterOid": strings.Repeat("0", 40)}}}
					if r.Method != "POST" || r.URL.Path != "/graphql" || json.Unmarshal([]byte(body), &q) != nil || !strings.Contains(q.Query, "updateRefs") || !reflect.DeepEqual(q.Variables["input"], input) {
						t.Errorf("update = %s", body)
					}
					if tc.deletionError == ErrRateLimited {
						io.WriteString(w, `{"errors":[{"type":"RATE_LIMITED","message":"private response ghp_owner"}]}`)
					} else if tc.deletionError != nil {
						io.WriteString(w, `{"data":{"updateRefs":null},"errors":[{"message":"private response","path":["updateRefs"]}]}`)
					} else {
						io.WriteString(w, `{"data":{"updateRefs":{"clientMutationId":null}}}`)
					}
				default:
					t.Error("unexpected retry")
				}
			})
			if err := c.Merge(t.Context(), "owner", pullRef, "reviewed", !tc.keep); err != nil {
				t.Fatal(err)
			}
			want := 3
			if tc.fork || tc.keep {
				want = 2
			}
			if calls != want || (tc.deletionError != nil) != (log.Len() > 0) || strings.Contains(log.String(), "private response") || strings.Contains(log.String(), "ghp_owner") {
				t.Errorf("calls=%d log=%s", calls, log.String())
			}
			if tc.deletionError != nil && !strings.Contains(log.String(), fmt.Sprintf("error=%q", tc.deletionError)) {
				t.Errorf("missing reason: %s", log.String())
			}
			if tc.deletionError == ErrRateLimited && !errors.Is(c.Merge(t.Context(), "owner", pullRef, "reviewed", false), ErrRateLimited) {
				t.Error("cleanup did not pause GraphQL")
			}
		})
	}
}

func TestMergeRefusesMissingOrChangedHead(t *testing.T) {
	calls := 0
	c := pullClient(t, func(w http.ResponseWriter, _ *http.Request, _ string) { calls++; io.WriteString(w, settings) })
	if err := c.Merge(t.Context(), "owner", pullRef, "", true); !errors.Is(err, mr.ErrInvalidRequest) || calls != 0 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	if err := c.Merge(t.Context(), "owner", pullRef, "stale", true); !errors.Is(err, mr.ErrChanged) || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestMergeFailuresNeverDelete(t *testing.T) {
	for _, tc := range []struct {
		code         int
		header, body string
		want         error
	}{
		{409, "", "", mr.ErrChanged}, {405, "", "", mr.ErrInvalidRequest}, {422, "", "", mr.ErrInvalidRequest},
		{403, "", "", mr.ErrAuthorizationRejected}, {401, "", "", mr.ErrAuthorizationRejected}, {429, "", "", mr.ErrRateLimited},
		{403, "Retry-After", "", mr.ErrRateLimited}, {403, "X-RateLimit-Remaining", "", mr.ErrRateLimited},
		{403, "", "secondary rate limit", mr.ErrRateLimited}, {429, "Retry-After", "", mr.ErrRateLimited},
		{200, "", `{"merged":false}`, mr.ErrInvalidRequest},
	} {
		calls := 0
		c := pullClient(t, func(w http.ResponseWriter, r *http.Request, _ string) {
			calls++
			if calls == 1 {
				io.WriteString(w, settings)
				return
			}
			if tc.header != "" {
				w.Header().Set(tc.header, "0")
			}
			w.WriteHeader(tc.code)
			if tc.code != 200 {
				fmt.Fprintf(w, `{"message":"private response %s"}`, tc.body)
			} else {
				io.WriteString(w, tc.body)
			}
		})
		err := c.Merge(t.Context(), "owner", pullRef, "reviewed", true)
		if !errors.Is(err, tc.want) || calls != 2 || strings.Contains(err.Error(), "private response") {
			t.Errorf("status=%d calls=%d err=%v", tc.code, calls, err)
		}
	}
}

func TestCloseAndRedirect(t *testing.T) {
	for _, code := range []int{200, 307} {
		calls := 0
		c := pullClient(t, func(w http.ResponseWriter, r *http.Request, body string) {
			calls++
			if r.Method != "PATCH" || r.URL.Path != "/repos/team/api/pulls/42" || body != `{"state":"closed"}` {
				t.Error("wrong close request")
			}
			if code == 307 {
				w.Header().Set("Location", "/elsewhere")
			}
			w.WriteHeader(code)
			io.WriteString(w, `{"state":"closed"}`)
		})
		if err := c.Close(t.Context(), "owner", pullRef); (err == nil) != (code == 200) || calls != 1 {
			t.Fatalf("calls=%d err=%v", calls, err)
		}
	}
}

func TestPullRequestRatePauses(t *testing.T) {
	const limited = `{"errors":[{"type":"RATE_LIMITED"}]}`
	const other = `{"errors":[{"type":"FORBIDDEN","path":["q0"]}]}`
	start := time.Unix(1800000000, 0)
	reset := fmt.Sprint(start.Add(5 * time.Minute).Unix())
	type headers map[string]string
	primary := headers{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset}
	for _, tc := range []struct {
		name, method string
		code         int
		header       headers
		body         string
		wait         time.Duration
	}{
		{"merge retry takes priority", "PUT", 429, headers{"Retry-After": "12", "X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset}, "", 12 * time.Second},
		{"close reset", "PATCH", 403, primary, "", 5 * time.Minute},
		{"write fallback", "PATCH", 429, nil, "", time.Minute},
		{"GraphQL fallback", "POST", 200, nil, limited, time.Minute},
		{"GraphQL secondary", "POST", 200, headers{"Retry-After": "19"}, other, 19 * time.Second},
		{"GraphQL primary", "POST", 200, primary, other, 5 * time.Minute},
		{"GraphQL HTTP error", "POST", 403, primary, "", 5 * time.Minute},
		{"clock skew", "POST", 200, headers{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "2000000000"}, limited, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			rejected := false
			c := pullClient(t, func(w http.ResponseWriter, r *http.Request, body string) {
				calls++
				if !rejected && r.Method == tc.method {
					rejected = true
					for key, value := range tc.header {
						w.Header().Set(key, value)
					}
					w.WriteHeader(tc.code)
					io.WriteString(w, tc.body)
					return
				}
				switch r.Method {
				case "POST":
					if strings.Contains(body, "isCrossRepository") {
						io.WriteString(w, settings)
					} else {
						fmt.Fprintf(w, `{"data":{"q0":%s}}`, pullRepo("null"))
					}
				case "PUT":
					io.WriteString(w, `{"merged":true}`)
				case "PATCH":
					io.WriteString(w, `{"state":"closed"}`)
				}
			})
			now := start
			c.now = func() time.Time { return now }
			read := func() error {
				_, err := c.ReadMergeRequests(t.Context(), "owner", []mr.MergeRequestQuery{{MergeRequestRef: pullRef}})
				return err
			}
			merge := func() error { return c.Merge(t.Context(), "owner", pullRef, "reviewed", false) }
			closePR := func() error { return c.Close(t.Context(), "owner", pullRef) }
			operation := map[string]func() error{"POST": read, "PUT": merge, "PATCH": closePR}[tc.method]
			requests := 1
			if tc.method == "PUT" {
				requests++ // Merge reads the settings first.
			}
			if err := operation(); !errors.Is(err, ErrRateLimited) || calls != requests {
				t.Fatalf("first call: calls=%d, err=%v", calls, err)
			}
			blocked, allowed := closePR, read
			if tc.method == "POST" {
				blocked, allowed = read, closePR
			}
			now = start.Add(tc.wait - time.Nanosecond)
			for _, call := range []func() error{blocked, merge} {
				if err := call(); !errors.Is(err, ErrRateLimited) || calls != requests {
					t.Fatalf("during pause: calls=%d, want %d, err=%v", calls, requests, err)
				}
			}
			if err := allowed(); err != nil || calls != requests+1 {
				t.Fatalf("other budget: calls=%d, err=%v", calls, err)
			}
			now = start.Add(tc.wait)
			if err := operation(); err != nil || calls != requests+1+requests {
				t.Fatalf("after pause: calls=%d, err=%v", calls, err)
			}
		})
	}
}
