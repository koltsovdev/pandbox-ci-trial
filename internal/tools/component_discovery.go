package tools

import (
	"bytes"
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

// Docker Hub serves anonymous tag history only up to this offset. Later pages
// answer 401/403 with this message, so the newest window is the whole history
// it will publish.
const (
	dockerHubCatalogSource          = "docker-hub-v1"
	dockerHubTagPageSize            = 100
	dockerHubAnonymousOffsetLimit   = 1000
	dockerHubCeilingPage            = dockerHubAnonymousOffsetLimit/dockerHubTagPageSize + 1
	dockerHubPaginationLimitMessage = "pagination offset too large"
)

// Catalog failure vocabulary shared by the HTTP adapters.
const (
	catalogStageDiscovery     = "discovery"
	catalogCodeUpstreamDenied = "upstream_denied"
	// catalogDenialBodyLimit bounds a 401/403 body kept for an adapter's own
	// classification. It is never logged or stored.
	catalogDenialBodyLimit = 4 << 10
)

// dockerHubCeilingDenialMigration matches the permanent failure that workers
// before the ceiling rule recorded when Docker Hub refused the anonymous page
// past offset 1000. Such a catalog is due again and its resumed scan now ends
// at the ceiling. Current workers never record it. Remove this migration once
// every installation runs a worker with the ceiling rule and each affected
// catalog has refreshed once.
func dockerHubCeilingDenialMigration(f CatalogFailure) bool {
	return f.Provider == dockerHubCatalogSource && f.Stage == catalogStageDiscovery && f.Code == catalogCodeUpstreamDenied &&
		(f.HTTPStatus == http.StatusUnauthorized || f.HTTPStatus == http.StatusForbidden) && f.Page >= dockerHubCeilingPage
}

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
	scan := serviceScan{client: r.Client, base: base, key: c.Key, alias: current, now: now}
	verify := func() error {
		latest, reset, err := scan.verifyLatest(ctx, continuation)
		if reset {
			out.Continuation = CatalogContinuation{Visited: []string{}, Releases: []ComponentRelease{}}
		}
		if latest != nil {
			out.Latest = latest
		}
		return err
	}
	// A Latest this generation already verified for the unchanged alias stays
	// published, so later chunks fetch only their page.
	verified := verifiedThisGeneration(c, current, now)
	if !continuation.ScanComplete {
		// Verify the alias from releases already collected before the next page,
		// so a failed later page cannot withhold an already provable Latest.
		if verified == nil {
			if err := verify(); err != nil {
				return out, err
			}
		}
		path := continuation.Next
		if path == "" {
			path = base + "?page_size=" + strconv.Itoa(dockerHubTagPageSize) + "&page=1&ordering=last_updated"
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
		var denial []byte
		err = catalogJSONDenial(ctx, r.Client, path, c.Key, continuation.Page+1, 8<<20, &page, &denial)
		limited := err != nil && dockerHubHistoryLimit(err, parsed, continuation.Page, denial)
		if err != nil && !limited {
			return out, err
		}
		if limited {
			// The anonymous history ends here: finish with the pages already
			// collected. Exact pins outside it still resolve by a single-tag fetch.
			continuation.HistoryLimited, continuation.ScanComplete = true, true
			out.Continuation = continuation
		} else {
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
			continuation.ScanComplete = page.Next == ""
			out.Releases = releases
			out.Continuation = continuation
		}
	}
	// Full numeric tags are verified before publishing the alias. The durable
	// ScanComplete checkpoint resumes this check without fetching page1.
	if out.Latest == nil && verified != nil && continuation.ScanComplete {
		out.Latest = verified
	}
	if out.Latest == nil && verified == nil {
		if err := verify(); err != nil {
			return out, err
		}
	}
	if continuation.ScanComplete {
		if out.Latest == nil {
			return out, metadataError(c.Key, continuation.Page, "catalog_incomplete", false)
		}
		out.Complete = true
	}
	return out, nil
}

// serviceScan is one chunk's view of a Docker Hub repository: where its tags
// live and the alias digests just observed.
type serviceScan struct {
	client *http.Client
	base   string
	key    ComponentCatalogKey
	alias  ComponentRelease
	now    time.Time
}

// verifyLatest returns the alias as Latest when a collected full version has
// the same digests and both that tag and the alias still agree. reset reports
// that the alias moved, so the traversal must start again.
func (s serviceScan) verifyLatest(ctx context.Context, continuation CatalogContinuation) (latest *ComponentLatest, reset bool, err error) {
	for _, release := range continuation.Releases {
		if release.IndexDigest != s.alias.IndexDigest || release.PlatformDigest != s.alias.PlatformDigest {
			continue
		}
		var exact dockerHubTag
		if err := catalogJSON(ctx, s.client, s.base+"/"+url.PathEscape(release.Version), s.key, continuation.Page, 8<<20, &exact); err != nil {
			return nil, false, err
		}
		verified, valid := serviceCatalogRelease(exact, s.key)
		if !valid || verified.Version != release.Version || verified.IndexDigest != s.alias.IndexDigest || verified.PlatformDigest != s.alias.PlatformDigest {
			return nil, true, metadataError(s.key, continuation.Page, "catalog_alias_changed", true)
		}
		var rechecked dockerHubTag
		if err := catalogJSON(ctx, s.client, s.base+"/latest", s.key, continuation.Page, 8<<20, &rechecked); err != nil {
			return nil, false, err
		}
		checked, valid := serviceCatalogRelease(rechecked, s.key)
		if !valid || checked.IndexDigest != s.alias.IndexDigest || checked.PlatformDigest != s.alias.PlatformDigest {
			return nil, true, metadataError(s.key, continuation.Page, "catalog_alias_changed", true)
		}
		return &ComponentLatest{Release: release, ObservedAt: s.now, ValidUntil: s.now.Add(CatalogObservationTTL)}, false, nil
	}
	return nil, false, nil
}

// verifiedThisGeneration returns the published Latest when this refresh
// generation verified it for the alias digests just observed and it is valid.
func verifiedThisGeneration(c ComponentCatalog, alias ComponentRelease, now time.Time) *ComponentLatest {
	latest := c.Latest
	if latest == nil || c.Refresh.StartedAt.IsZero() || latest.ObservedAt.Before(c.Refresh.StartedAt) || !now.Before(latest.ValidUntil) ||
		latest.Release.IndexDigest != alias.IndexDigest || latest.Release.PlatformDigest != alias.PlatformDigest {
		return nil
	}
	return latest
}

// dockerHubHistoryLimit recognizes the anonymous pagination ceiling. It needs a
// denied later page past the ceiling offset or Docker Hub's own limit message
// in the bounded denial body; a denied first page, alias or exact tag stays
// upstream_denied.
func dockerHubHistoryLimit(err error, page *url.URL, fetched int, denial []byte) bool {
	var denied *ProviderError
	if fetched < 1 || !errors.As(err, &denied) || denied.Failure.HTTPStatus != http.StatusUnauthorized && denied.Failure.HTTPStatus != http.StatusForbidden {
		return false
	}
	query := page.Query()
	number, numberErr := strconv.Atoi(query.Get("page"))
	size, sizeErr := strconv.Atoi(query.Get("page_size"))
	if numberErr == nil && sizeErr == nil && number > 1 && size > 0 {
		// Both factors are clamped to the limit, so the product cannot overflow.
		limit := dockerHubAnonymousOffsetLimit
		if min(number-1, limit)*min(size, limit) >= limit {
			return true
		}
	}
	return bytes.Contains(bytes.ToLower(denial), []byte(dockerHubPaginationLimitMessage))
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
	return &ProviderError{Failure: CatalogFailure{Provider: key.Source, Stage: catalogStageDiscovery, Page: page, Code: code, Retryable: retryable, Message: "Versions could not be refreshed. Saved versions remain available."}, Err: errors.New(code)}
}
func catalogJSON(ctx context.Context, client *http.Client, path string, key ComponentCatalogKey, page int, maxBytes int64, target any) error {
	return catalogJSONDenial(ctx, client, path, key, page, maxBytes, target, nil)
}

// catalogJSONDenial is catalogJSON that also hands a 401/403 body, bounded by
// catalogDenialBodyLimit, to the adapter for its own classification.
func catalogJSONDenial(ctx context.Context, client *http.Client, path string, key ComponentCatalogKey, page int, maxBytes int64, target any, denial *[]byte) (resultErr error) {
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
		if denial != nil && (response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden) {
			*denial, _ = io.ReadAll(io.LimitReader(response.Body, catalogDenialBodyLimit))
		}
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
	case http.StatusUnauthorized, http.StatusForbidden:
		code = catalogCodeUpstreamDenied
	case 429:
		code = "upstream_rate_limited"
		retry = true
	case 404:
		code = "invalid_metadata"
	}
	return &ProviderError{Failure: CatalogFailure{Provider: key.Source, Code: code, Stage: catalogStageDiscovery, Page: page, HTTPStatus: status, Retryable: retry, RetryAfter: retryAfter(response.Header.Get("Retry-After"), time.Now()), Message: "The version provider rejected the refresh. Saved versions remain available."}, Err: fmt.Errorf("HTTP %d", status)}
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
