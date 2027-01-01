package github

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mr "github.com/koltsovdev/pandbox/internal/mergerequest"
)

type fixedToken string

func (token fixedToken) GitHubToken(context.Context, string) (string, error) {
	return string(token), nil
}

func testClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	client, err := newClient(server.URL, fixedToken("ghp_owner"), server.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func userHandler(scopes *string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			http.Error(w, "unexpected", http.StatusBadRequest)
			return
		}
		if scopes != nil {
			w.Header().Set("X-OAuth-Scopes", *scopes)
		}
		_, _ = w.Write([]byte(`{"login":"octo"}`))
	}
}

func TestValidateTokenPolicy(t *testing.T) {
	scopes := func(value string) *string { return &value }
	for _, test := range []struct {
		name   string
		token  string
		scopes *string
		kind   TokenKind
		err    error
	}{
		{name: "classic with repo", token: "ghp_abc", scopes: scopes("read:org, repo, workflow"), kind: TokenClassic},
		{name: "classic without repo", token: "ghp_abc", scopes: scopes("read:org, public_repo"), err: ErrTokenScope},
		{name: "classic with no scopes", token: "ghp_abc", scopes: scopes(""), err: ErrTokenScope},
		{name: "classic without the scopes header is not proven", token: "ghp_abc", err: ErrTokenUnsupported},
		{name: "fine-grained", token: "github_pat_abc", kind: TokenFineGrained},
		{name: "fine-grained reporting scopes is inconsistent", token: "github_pat_abc", scopes: scopes("repo"), err: ErrTokenUnsupported},
		{name: "legacy unprefixed classic with repo", token: strings.Repeat("a", 40), scopes: scopes("repo"), kind: TokenClassic},
		{name: "missing header alone does not make a fine-grained token", token: strings.Repeat("a", 40), err: ErrTokenUnsupported},
		{name: "OAuth app token", token: "gho_abc", err: ErrTokenUnsupported},
		{name: "GitHub App token", token: "ghs_abc", err: ErrTokenUnsupported},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := testClient(t, userHandler(test.scopes))
			kind, err := client.ValidateToken(context.Background(), test.token)
			if test.err != nil {
				if !errors.Is(err, test.err) {
					t.Fatalf("err = %v, want %v", err, test.err)
				}
				return
			}
			if err != nil || kind != test.kind {
				t.Fatalf("kind, err = %q, %v; want %q", kind, err, test.kind)
			}
		})
	}
}

func TestValidateTokenRejectsUnauthorizedAndMalformedTokens(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	if _, err := client.ValidateToken(context.Background(), "ghp_revoked"); !errors.Is(err, ErrAuthorizationRejected) {
		t.Fatalf("err = %v", err)
	}
	for _, token := range []string{"", "ghp_a b", "ghp_a\nb"} {
		if _, err := client.ValidateToken(context.Background(), token); err == nil {
			t.Fatalf("token %q accepted", token)
		}
	}
}

func TestListRepositoriesReadsOnePushedOrderedPage(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if r.URL.Path != "/user/repos" || query.Get("affiliation") != "owner,collaborator,organization_member" || query.Get("sort") != "pushed" || query.Get("direction") != "desc" || query.Get("per_page") != "100" || query.Get("page") != "2" || r.Header.Get("Authorization") != "Bearer ghp_owner" {
			http.Error(w, "unexpected query", http.StatusBadRequest)
			return
		}
		w.Header().Set("Link", `<https://api.github.com/user/repos?page=3>; rel="next", <https://api.github.com/user/repos?page=9>; rel="last"`)
		_, _ = w.Write([]byte(`[{"id":7,"name":"app","full_name":"octo/app","default_branch":"main","clone_url":"https://github.com/octo/app.git","pushed_at":"2026-11-01T10:00:00Z"}]`))
	})
	repositories, hasNext, err := client.ListRepositories(context.Background(), "owner", 2)
	if err != nil || !hasNext || len(repositories) != 1 || repositories[0].FullName != "octo/app" || repositories[0].PushedAt == nil {
		t.Fatalf("repositories=%+v hasNext=%v err=%v", repositories, hasNext, err)
	}
}

func TestRepositoryByIDRequiresAGitHubCloneURL(t *testing.T) {
	body := `{"id":42,"name":"app","full_name":"octo/app","default_branch":"main","clone_url":"https://github.com/octo/app.git"}`
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repositories/42":
			_, _ = w.Write([]byte(body))
		case "/repositories/404":
			w.WriteHeader(http.StatusNotFound)
		case "/repositories/429":
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	})
	repository, err := client.Repository(context.Background(), "owner", 42)
	if err != nil || repository.FullName != "octo/app" {
		t.Fatalf("repository=%+v err=%v", repository, err)
	}
	if _, err := client.Repository(context.Background(), "owner", 404); !errors.Is(err, ErrResourceNotFound) {
		t.Fatalf("404 err = %v", err)
	}
	if _, err := client.Repository(context.Background(), "owner", 429); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("rate limit err = %v", err)
	}
	if _, err := client.Repository(context.Background(), "owner", 403); !errors.Is(err, ErrAuthorizationRejected) {
		t.Fatalf("403 err = %v", err)
	}
	for _, clone := range []string{"https://example.com/octo/app.git", "http://github.com/octo/app.git", "https://user:pw@github.com/octo/app.git", ""} {
		body = `{"id":42,"name":"app","full_name":"octo/app","default_branch":"main","clone_url":"` + clone + `"}`
		if _, err := client.Repository(context.Background(), "owner", 42); !errors.Is(err, ErrRepositoryNotCloneable) {
			t.Fatalf("clone URL %q err = %v", clone, err)
		}
	}
}

func TestTokenNeverAppearsInErrors(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	_, err := client.ValidateToken(context.Background(), "ghp_secretvalue")
	if err == nil || strings.Contains(err.Error(), "secretvalue") {
		t.Fatalf("err = %v", err)
	}
}

func TestTokenLoginNamesTheAccountOfTheGivenToken(t *testing.T) {
	var authorization string
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		authorization = r.Header.Get("Authorization")
		userHandler(nil)(w, r)
	})
	if login, err := client.TokenLogin(context.Background(), "ghp_materialized"); err != nil || login != "octo" || authorization != "Bearer ghp_materialized" {
		t.Fatalf("login = %q, %v (authorization %q)", login, err, authorization)
	}
	client = testClient(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) })
	if _, err := client.TokenLogin(context.Background(), "ghp_materialized"); err == nil {
		t.Fatal("a response without a login was accepted")
	}
	client = testClient(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	if _, err := client.TokenLogin(context.Background(), "ghp_revoked"); !errors.Is(err, ErrAuthorizationRejected) {
		t.Fatalf("revoked token err = %v", err)
	}
}

func TestRepositoryListIgnoresPullRequestPauses(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user/repos" {
			_, _ = w.Write([]byte(`[{"id":7}]`))
			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
	})
	if err := client.Close(t.Context(), "owner", pullRef); !errors.Is(err, ErrRateLimited) {
		t.Fatal(err)
	}
	if _, err := client.graphQL(t.Context(), "token", graphQuery{}); !errors.Is(err, ErrRateLimited) {
		t.Fatal(err)
	}
	repos, _, err := client.ListRepositories(t.Context(), "owner", 1)
	if err != nil || len(repos) != 1 || repos[0].ID != 7 {
		t.Fatal(repos, err)
	}
}

func TestReadRetriesAfterGatewayErrorAndBrokenBody(t *testing.T) {
	var calls atomic.Int32
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusBadGateway)
		case 2:
			w.Header().Set("Content-Length", "50")
			_, _ = w.Write([]byte(`{"login":`))
		default:
			userHandler(nil)(w, r)
		}
	})
	login, err := client.TokenLogin(t.Context(), "secret")
	if err != nil || login != "octo" || calls.Load() != 3 {
		t.Fatalf("login=%q calls=%d err=%v", login, calls.Load(), err)
	}
}

func TestGraphQLReadRetriesButUpdateRefsDoesNot(t *testing.T) {
	var reads, writes atomic.Int32
	client := pullClient(t, func(w http.ResponseWriter, r *http.Request, body string) {
		if strings.Contains(body, "updateRefs") {
			writes.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if !strings.Contains(body, "pullRequest(") || strings.Contains(body, "readOnly") {
			t.Errorf("unexpected request: %s", body)
		}
		if reads.Add(1) == 1 {
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		_, _ = w.Write([]byte(`{"errors":[{"type":"NOT_FOUND","path":["q0"]}]}`))
	})
	answers, err := client.ReadMergeRequests(t.Context(), "owner", []mr.MergeRequestQuery{{MergeRequestRef: pullRef}})
	if err != nil || len(answers) != 1 || answers[0].Err != nil || reads.Load() != 2 {
		t.Fatalf("reads=%d answers=%+v err=%v", reads.Load(), answers, err)
	}
	if err := client.deleteHead(t.Context(), "ghp_owner", "R_api", "topic", "head"); err == nil || writes.Load() != 1 {
		t.Fatalf("writes=%d err=%v", writes.Load(), err)
	}
}

func TestGraphQLRetryRespectsConcurrentPause(t *testing.T) {
	now := time.Now()
	var calls atomic.Int32
	pause := make(chan *ratePause, 1)
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			(<-pause).set(now, http.Header{"Retry-After": {"10"}})
		}
		w.WriteHeader(http.StatusBadGateway)
	})
	pause <- &client.graphPause
	client.now = func() time.Time { return now }
	_, err := client.ReadMergeRequests(t.Context(), "owner", []mr.MergeRequestQuery{{MergeRequestRef: pullRef}})
	if !errors.Is(err, ErrRateLimited) || calls.Load() != 1 || client.graphPause.active(now.Add(10*time.Second)) {
		t.Fatalf("calls=%d err=%v", calls.Load(), err)
	}
}
