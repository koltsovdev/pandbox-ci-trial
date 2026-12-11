package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	godigest "github.com/opencontainers/go-digest"
)

// A chunk publishes at most one page. The next-page cursor and accumulated
// compact releases are committed together, so another claimant can resume it.
func (r ServiceImageResolver) DiscoverComponentChunk(ctx context.Context, c ComponentCatalog, now time.Time) (CatalogChunk, error) {
	endpoint := strings.TrimRight(r.Endpoint, "/")
	if endpoint == "" {
		endpoint = "https://hub.docker.com"
	}
	base := endpoint + "/v2/repositories/library/" + url.PathEscape(c.Key.ID) + "/tags"
	continuation := c.Refresh.Continuation
	out := CatalogChunk{Continuation: continuation}
	if continuation.Exact != "" {
		if !fullServiceVersion(c.Key.ID, continuation.Exact) {
			return out, metadataError(c.Key, continuation.Page, "invalid_metadata", false)
		}
		var tag dockerHubTag
		if err := catalogJSON(ctx, r.Client, base+"/"+url.PathEscape(continuation.Exact), c.Key, 0, 8<<20, &tag); err != nil {
			return out, err
		}
		release, ok := serviceCatalogRelease(tag, c.Key)
		if !ok || release.Version != continuation.Exact {
			return out, metadataError(c.Key, 0, "unsupported_platform", false)
		}
		out.Releases = []ComponentRelease{release}
		out.Complete = true
		out.ExactOnly = true
		return out, nil
	}
	// Observe the mutable alias independently of history coverage. A confirmed
	// numeric release can be published even if a later history page is denied.
	var alias dockerHubTag
	if err := catalogJSON(ctx, r.Client, base+"/latest", c.Key, 0, 8<<20, &alias); err != nil {
		return out, err
	}
	current, ok := serviceCatalogRelease(alias, c.Key)
	if !ok || alias.Name != "latest" {
		return out, metadataError(c.Key, 0, "unsupported_platform", false)
	}
	if previous := continuation.LatestAlias; previous != nil && (previous.IndexDigest != current.IndexDigest || previous.PlatformDigest != current.PlatformDigest) {
		// A changed alias invalidates traversal coverage, never the good snapshot.
		continuation = CatalogContinuation{Visited: []string{}, Releases: []ComponentRelease{}}
	}
	continuation.LatestAlias = &current
	continuation.AliasObservedAt = now
	out.Continuation = continuation
	if !continuation.ScanComplete {

		path := continuation.Next
		if path == "" {
			path = base + "?page_size=100&page=1&ordering=last_updated"
		}
		if continuation.Page >= CatalogMaxPages {
			return out, metadataError(c.Key, continuation.Page, "catalog_incomplete", false)
		}
		parsed, err := url.Parse(path)
		origin, _ := url.Parse(base)
		if err != nil {
			return out, metadataError(c.Key, continuation.Page, "invalid_metadata", false)
		}
		parsed = origin.ResolveReference(parsed)
		if parsed.Scheme != origin.Scheme || parsed.Host != origin.Host || parsed.Path != origin.Path || len(parsed.String()) > 2048 {
			return out, metadataError(c.Key, continuation.Page, "invalid_metadata", false)
		}
		path = parsed.String()
		for _, visited := range continuation.Visited {
			if visited == path {
				return out, metadataError(c.Key, continuation.Page, "catalog_incomplete", false)
			}
		}
		var page struct {
			Results []dockerHubTag `json:"results"`
			Next    string         `json:"next"`
		}
		if err := catalogJSON(ctx, r.Client, path, c.Key, continuation.Page+1, 8<<20, &page); err != nil {
			return out, err
		}
		releases := []ComponentRelease{}
		for _, tag := range page.Results {
			if !fullServiceVersion(c.Key.ID, tag.Name) {
				continue
			}
			if release, ok := serviceCatalogRelease(tag, c.Key); ok {
				releases = append(releases, release)
			}
		}
		accumulated, err := MergeComponentReleases(continuation.Releases, releases)
		if err != nil {
			return out, metadataError(c.Key, continuation.Page+1, "catalog_incomplete", false)
		}
		continuation.Releases = accumulated
		continuation.Visited = append(continuation.Visited, path)
		continuation.Page++
		continuation.Next = page.Next
		out.Releases = releases
		out.Continuation = continuation
		continuation.ScanComplete = page.Next == ""
		out.Continuation = continuation
	}
	// Full numeric tags are verified again before publishing the alias. The
	// durable ScanComplete checkpoint resumes this check without fetching page1.
	for _, release := range continuation.Releases {
		if release.IndexDigest != current.IndexDigest || release.PlatformDigest != current.PlatformDigest {
			continue
		}
		var exact dockerHubTag
		if err := catalogJSON(ctx, r.Client, base+"/"+url.PathEscape(release.Version), c.Key, continuation.Page, 8<<20, &exact); err != nil {
			return out, err
		}
		verified, valid := serviceCatalogRelease(exact, c.Key)
		if !valid || verified.Version != release.Version || verified.IndexDigest != current.IndexDigest || verified.PlatformDigest != current.PlatformDigest {
			out.Continuation = CatalogContinuation{Visited: []string{}, Releases: []ComponentRelease{}}
			return out, metadataError(c.Key, continuation.Page, "catalog_alias_changed", true)
		}
		var rechecked dockerHubTag
		if err := catalogJSON(ctx, r.Client, base+"/latest", c.Key, continuation.Page, 8<<20, &rechecked); err != nil {
			return out, err
		}
		checked, valid := serviceCatalogRelease(rechecked, c.Key)
		if !valid || checked.IndexDigest != current.IndexDigest || checked.PlatformDigest != current.PlatformDigest {
			out.Continuation = CatalogContinuation{Visited: []string{}, Releases: []ComponentRelease{}}
			return out, metadataError(c.Key, continuation.Page, "catalog_alias_changed", true)
		}
		out.Latest = &ComponentLatest{Release: release, ObservedAt: now, ValidUntil: now.Add(CatalogObservationTTL)}
		break
	}
	if continuation.ScanComplete {
		if out.Latest == nil {
			return out, metadataError(c.Key, continuation.Page, "catalog_incomplete", false)
		}
		out.Complete = true
	}
	return out, nil
}

func fullServiceVersion(id, version string) bool {
	if !serviceExactVersion.MatchString(version) {
		return false
	}
	parts := strings.Split(version, ".")
	if id == "postgres" {
		return len(parts) == 2 || (len(parts) == 3 && (parts[0] == "9" || parts[0] == "8"))
	}
	return len(parts) == 3
}
func serviceCatalogRelease(tag dockerHubTag, key ComponentCatalogKey) (ComponentRelease, bool) {
	index, err := godigest.Parse(tag.Digest)
	if err != nil || index.Algorithm() != godigest.SHA256 {
		return ComponentRelease{}, false
	}
	for _, image := range tag.Images {
		digest, err := godigest.Parse(image.Digest)
		if image.OS+"/"+image.Architecture == key.Platform && err == nil && digest.Algorithm() == godigest.SHA256 {
			return ComponentRelease{Version: tag.Name, Backend: "docker", SourceIdentity: "docker.io/library/" + key.ID + "@" + tag.Digest, IndexDigest: tag.Digest, PlatformDigest: image.Digest}, true
		}
	}
	return ComponentRelease{}, false
}

func (a PlaywrightBrowserAdapter) DiscoverComponentChunk(ctx context.Context, c ComponentCatalog, now time.Time) (CatalogChunk, error) {
	registry := strings.TrimRight(a.Registry, "/")
	if registry == "" {
		registry = "https://registry.npmjs.org"
	}
	var document struct {
		Tags     map[string]string `json:"dist-tags"`
		Versions map[string]struct {
			Dist struct {
				Integrity string `json:"integrity"`
				Tarball   string `json:"tarball"`
			} `json:"dist"`
		} `json:"versions"`
	}
	if err := catalogJSON(ctx, a.Client, registry+"/playwright", c.Key, 1, 64<<20, &document); err != nil {
		return CatalogChunk{}, err
	}
	releases := []ComponentRelease{}
	for version, entry := range document.Versions {
		if playwrightVersion.MatchString(version) && strings.HasPrefix(entry.Dist.Integrity, "sha512-") {
			releases = append(releases, ComponentRelease{Version: version, Backend: "npm", SourceIdentity: "npm:playwright@" + version, SourceURL: entry.Dist.Tarball, Integrity: entry.Dist.Integrity})
		}
	}
	releases, err := MergeComponentReleases(nil, releases)
	if err != nil {
		return CatalogChunk{}, metadataError(c.Key, 1, "catalog_incomplete", false)
	}
	for _, release := range releases {
		if release.Version == document.Tags["latest"] {
			return CatalogChunk{Releases: releases, Continuation: CatalogContinuation{Page: 1, ScanComplete: true, Releases: releases}, Latest: &ComponentLatest{Release: release, ObservedAt: now, ValidUntil: now.Add(CatalogObservationTTL)}, Complete: true}, nil
		}
	}
	return CatalogChunk{}, metadataError(c.Key, 1, "invalid_metadata", false)
}

func metadataError(key ComponentCatalogKey, page int, code string, retryable bool) error {
	return &ProviderError{Failure: CatalogFailure{Provider: key.Source, Stage: "discovery", Page: page, Code: code, Retryable: retryable, Message: "Versions could not be refreshed. Saved versions remain available."}, Err: errors.New(code)}
}
func catalogJSON(ctx context.Context, client *http.Client, path string, key ComponentCatalogKey, page int, maxBytes int64, target any) (resultErr error) {
	requestCtx, cancel := context.WithTimeout(ctx, CatalogHTTPTimeout)
	defer cancel()
	observation := newCatalogRequestObservation(requestCtx, path, key, page)
	defer func() { observation.finish(requestCtx, resultErr) }()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, path, nil)
	if err != nil {
		return metadataError(key, page, "invalid_metadata", false)
	}
	request.Header.Set("Accept", "application/json")
	if client == nil {
		client = &http.Client{}
	}
	response, err := client.Do(request)
	if err != nil {
		code := "upstream_transport"
		if requestCtx.Err() != nil {
			code = "upstream_timeout"
		}
		return &ProviderError{Failure: CatalogFailure{Provider: key.Source, Code: code, Stage: "discovery", Page: page, Retryable: true, Message: "The version provider could not be reached. Saved versions remain available."}, Err: err}
	}
	observation.diagnostic.HTTPStatus = response.StatusCode
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return catalogHTTPFailure(response, key, page)
	}
	observation.reading = true
	reader := io.LimitReader(response.Body, maxBytes+1)
	data, err := io.ReadAll(reader)
	if err != nil {
		return &ProviderError{Failure: CatalogFailure{Provider: key.Source, Code: "upstream_transport", Stage: "discovery", Page: page, Retryable: true, Message: "The version provider response was interrupted."}, Err: err}
	}
	if int64(len(data)) > maxBytes {
		return metadataError(key, page, "catalog_incomplete", false)
	}
	if err := json.Unmarshal(data, target); err != nil {
		return metadataError(key, page, "invalid_metadata", false)
	}
	return nil
}

func catalogHTTPFailure(response *http.Response, key ComponentCatalogKey, page int) error {
	status := response.StatusCode
	code := "upstream_unavailable"
	retry := status >= 500
	switch status {
	case 401, 403:
		code = "upstream_denied"
	case 429:
		code = "upstream_rate_limited"
		retry = true
	case 404:
		code = "invalid_metadata"
	}
	return &ProviderError{Failure: CatalogFailure{Provider: key.Source, Code: code, Stage: "discovery", Page: page, HTTPStatus: status, Retryable: retry, RetryAfter: retryAfter(response.Header.Get("Retry-After"), time.Now()), Message: "The version provider rejected the refresh. Saved versions remain available."}, Err: fmt.Errorf("HTTP %d", status)}
}

func retryAfter(value string, now time.Time) time.Duration {
	if seconds, err := strconv.ParseInt(value, 10, 32); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if date, err := http.ParseTime(value); err == nil {
		return max(0, date.Sub(now))
	}
	return 0
}
