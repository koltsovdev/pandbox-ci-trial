package tools

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
)

// Component kinds are installation details. The public picker presents one
// ranked catalog, with descriptions explaining what each component does.
type Component struct {
	Kind        string   `json:"kind"`
	ID          string   `json:"short"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Purpose     string   `json:"purpose"`
	Symbol      string   `json:"symbol"`
	Aliases     []string `json:"aliases,omitempty"`
	Featured    bool     `json:"featured,omitempty"`
	Backend     string   `json:"backend,omitempty"`
	Unavailable string   `json:"unavailable_reason,omitempty"`
}
type ComponentSearchResult struct {
	Total      int         `json:"total_count"`
	Components []Component `json:"components"`
	NextPage   *int        `json:"next_page"`
	CheckedAt  time.Time   `json:"checked_at"`
}

func componentMetadata(id, kind string) Component {
	c := Component{Kind: kind, ID: id, Name: id, Purpose: "Available in the terminal", Symbol: strings.ToUpper(id[:min(2, len(id))])}
	switch kind + ":" + id {
	case "tools:claude":
		c.Name = "Claude Code"
		c.Symbol = "CL"
		c.Description = "Coding agent with Claude subscription"
		c.Featured = true
	case "tools:codex":
		c.Name = "Codex"
		c.Symbol = "CX"
		c.Description = "Coding agent for your terminal"
		c.Featured = true
	case "tools:gitlab-cli":
		c.Name = "GitLab CLI"
		c.Symbol = "GL"
		c.Description = "Work with GitLab from the terminal"
		c.Aliases = []string{"glab", "gitlab"}
		c.Featured = true
	case "tools:github-cli":
		c.Name = "GitHub CLI"
		c.Symbol = "GH"
		c.Description = "Work with GitHub from the terminal"
		c.Aliases = []string{"gh", "github"}
		c.Featured = true
	case "tools:go":
		c.Name = "Go"
		c.Symbol = "GO"
		c.Description = "Go programming language"
		c.Aliases = []string{"golang"}
		c.Featured = true
	case "tools:node":
		c.Name = "Node.js"
		c.Symbol = "JS"
		c.Description = "JavaScript runtime"
		c.Aliases = []string{"nodejs", "node.js"}
		c.Featured = true
	case "tools:python":
		c.Name = "Python"
		c.Symbol = "Py"
		c.Description = "Python programming language"
		c.Aliases = []string{"python3"}
		c.Featured = true
	case "tools:ruby":
		c.Name = "Ruby"
		c.Symbol = "Rb"
		c.Description = "Ruby programming language"
	case "tools:rust":
		c.Name = "Rust"
		c.Symbol = "Rs"
		c.Description = "Rust toolchain"
		c.Aliases = []string{"rustc", "cargo"}
	case "tools:java":
		c.Name = "Java"
		c.Symbol = "Ja"
		c.Description = "Java development kit"
		c.Aliases = []string{"jdk", "openjdk"}
	case "tools:bun":
		c.Name = "Bun"
		c.Symbol = "Bn"
		c.Description = "JavaScript runtime and package manager"
	case "tools:deno":
		c.Name = "Deno"
		c.Symbol = "Dn"
		c.Description = "JavaScript and TypeScript runtime"

	case "services:mongo":
		c.Name = "MongoDB"
		c.Symbol = "MG"
		c.Description = "Database server · standalone or replica set"
		c.Aliases = []string{"mongodb"}
		c.Featured = true
	case "services:postgres":
		c.Name = "PostgreSQL"
		c.Symbol = "PG"
		c.Description = "Database server · starts with your sandbox"
		c.Aliases = []string{"postgresql"}
		c.Featured = true
	case "services:redis":
		c.Name = "Redis"
		c.Symbol = "RD"
		c.Description = "In-memory database · starts with your sandbox"
		c.Aliases = nil
		c.Featured = true
	case "browser:playwright-chromium":
		c.Name = "Chromium + Playwright"
		c.Symbol = "PW"
		c.Description = "Browser and automation tools for browser testing"
		c.Purpose = "Browser automation with Chromium"
		c.Aliases = []string{"chromium", "playwright", "browser"}
		c.Featured = true
	}
	if kind == "services" {
		c.Purpose = "Starts with your sandbox"
	}
	if kind == "tools" && (id == "psql" || id == "postgres" || id == "postgresql") {
		c.Name = "psql"
		c.Symbol = "PG"
		c.Description = "PostgreSQL client · connect to a database from the terminal"
		c.Aliases = []string{"postgres", "postgresql client"}
	}
	return c
}
func (s *Service) SearchComponents(ctx context.Context, query string, page, perPage int, excluded ...string) (ComponentSearchResult, error) {
	if !validComponentSearch(query, page, perPage) {
		return ComponentSearchResult{}, session.ErrInvalidInput
	}
	// The full persisted registry is required: relevance must precede pagination.
	repo, ok := s.repository.(interface {
		MiseRegistry(context.Context) (MiseRegistryState, error)
	})
	if !ok {
		return ComponentSearchResult{}, ErrCatalogUnavailable
	}
	state, err := repo.MiseRegistry(ctx)
	if err != nil {
		return ComponentSearchResult{}, ErrCatalogUnavailable
	}
	all := make([]Component, 0, len(state.Entries)+4)
	canonical := make(map[string]int, len(state.Entries))
	for _, entry := range state.Entries {
		id := entry.ID
		// The registry calls this tool glab; profiles and credential setup use
		// gitlab-cli. Normalize before exclusions, ranking, and pagination.
		if id == "glab" {
			id = "gitlab-cli"
		}
		c := componentMetadata(id, "tools")
		c.Backend = entry.Backend
		c.Unavailable = entry.Unavailable
		if c.Description == "" {
			c.Description = entry.Description
		}
		c.Aliases = append(c.Aliases, entry.Aliases...)
		if index, exists := canonical[id]; exists {
			previous := all[index]
			if previous.Unavailable != "" && c.Unavailable == "" {
				c.Aliases = append(c.Aliases, previous.Aliases...)
				all[index] = c
			} else {
				all[index].Aliases = append(previous.Aliases, c.Aliases...)
			}
			continue
		}
		canonical[id] = len(all)
		all = append(all, c)
	}
	for _, id := range []string{"mongo", "postgres", "redis"} {
		all = append(all, componentMetadata(id, "services"))
	}
	all = append(all, componentMetadata("playwright-chromium", "browser"))
	exclude := make(map[string]bool, len(excluded))
	for _, key := range excluded {
		exclude[key] = true
	}
	items := make([]Component, 0)
	score := func(c Component) int {
		return componentScore(append([]string{c.ID, c.Name}, c.Aliases...), c.Description, query)
	}
	for _, c := range all {
		if (normalizeSearch(query) != "" || c.Featured) && score(c) < 5 && !exclude[c.Kind+":"+c.ID] {
			items = append(items, c)
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if score(a) != score(b) {
			return score(a) < score(b)
		}
		if (a.Unavailable == "") != (b.Unavailable == "") {
			return a.Unavailable == ""
		}
		return strings.ToLower(a.Name) < strings.ToLower(b.Name)
	})
	result, next := pageItems(items, page, perPage)
	return ComponentSearchResult{Total: len(items), Components: result, NextPage: next, CheckedAt: state.CheckedAt}, nil
}
func validComponentSearch(query string, page, perPage int) bool {
	return page >= 1 && page <= 10000 && perPage >= 1 && perPage <= 100 && len(query) <= 200
}
func validComponent(kind, id string) bool {
	return (kind == "tools" || kind == "services" || kind == "browser") && miseCatalogID.MatchString(id)
}

// Support is established from persisted metadata; a read never discovers tools.
func (s *Service) validateComponent(ctx context.Context, kind, id string) error {
	if !validComponent(kind, id) {
		return session.ErrInvalidInput
	}
	id = s.config.ComponentKey(kind, id).ID
	if componentMetadata(id, kind).Description != "" {
		return nil
	}
	if kind != "tools" {
		return ErrComponentUnsupported
	}
	reader, ok := s.repository.(interface {
		MiseRegistry(context.Context) (MiseRegistryState, error)
	})
	if !ok {
		return ErrCatalogUnavailable
	}
	registry, err := reader.MiseRegistry(ctx)
	if err != nil {
		return err
	}
	for _, entry := range registry.Entries {
		if s.config.ComponentKey("tools", entry.ID).ID == id {
			return nil
		}
	}
	return ErrComponentUnsupported
}

// Catalog reads are deliberately side-effect free: only commands may request
// discovery, and only the existing tools worker may contact a provider.
func (s *Service) SearchComponentVersions(ctx context.Context, kind, id, query string, page, perPage int, expectedRevision ...int64) (ComponentVersionResult, error) {
	if !validComponentSearch(query, page, perPage) {
		return ComponentVersionResult{}, session.ErrInvalidInput
	}
	if err := s.validateComponent(ctx, kind, id); err != nil {
		return ComponentVersionResult{}, err
	}
	repo, ok := s.repository.(ComponentCatalogRepository)
	if !ok {
		return ComponentVersionResult{}, ErrCatalogUnavailable
	}
	key := s.config.ComponentKey(kind, id)
	catalog, err := repo.ReadComponentCatalog(ctx, key)
	if errors.Is(err, ErrComponentCatalogAbsent) {
		catalog = ComponentCatalog{Key: key, Refresh: CatalogRefresh{Phase: CatalogIdle}}
	} else if err != nil {
		return ComponentVersionResult{}, err
	}
	if len(expectedRevision) > 0 && expectedRevision[0] != catalog.Revision {
		return ComponentVersionResult{}, ErrCatalogRevisionConflict
	}
	meta := componentMetadata(key.ID, key.Kind)
	return componentVersionResult(catalog, normalizeComponentVersionQuery(id, query, append(meta.Aliases, meta.Name)...), page, perPage, s.now()), nil
}

func componentVersionResult(c ComponentCatalog, query string, page, perPage int, now time.Time) ComponentVersionResult {
	c = c.ForLookup("")
	versions := make([]MiseVersion, 0, len(c.Releases))
	for _, r := range c.Releases {
		versions = append(versions, MiseVersion{Version: r.Version})
	}
	matched := rankedVersions(versions, query)
	items, next := pageItems(matched, page, perPage)
	out := ComponentVersionResult{HistoryProgress: CatalogHistoryProgress{Pages: c.Refresh.Continuation.Page, Scanned: c.Refresh.Continuation.ScanComplete}, ServerTime: now.UTC(), Versions: items, SavedReleaseCount: len(c.Releases), Revision: c.Revision, Complete: c.Complete && !c.HistoryLimited, Fresh: c.Fresh(now), PublishedAt: c.PublishedAt, Latest: c.Latest, Refresh: c.Refresh, NextPage: next, RetryAfterMS: 2000}
	if c.Refresh.Failure != nil {
		failure := *c.Refresh.Failure
		failure.Message = trimLegacySavedReleaseClaim(failure.Message)
		if failure.Code != "executor_dependency_missing" && failure.Code != "executor_unavailable" {
			if out.SavedReleaseCount > 0 {
				failure.Message += " Previously saved versions remain available."
			} else {
				failure.Message += " No saved versions are available."
			}
		} else if out.SavedReleaseCount > 0 {
			failure.Message += " Previously saved versions remain available."
		}
		out.Refresh.Failure = &failure
	}
	// A history cut at the provider's ceiling is not the whole history, so it
	// reports no total and a missing match stays inconclusive.
	if out.Complete {
		total := len(matched)
		out.Total = &total
	}
	if c.PublishedAt != nil {
		out.CheckedAt = *c.PublishedAt
	}
	if c.Latest != nil {
		version := c.Latest.Release.Version
		out.LatestVersion = &version
		out.Backend = c.Latest.Release.Backend
	}
	if c.Refresh.NextAttemptAt != nil && c.Refresh.NextAttemptAt.After(now) {
		out.RetryAfterMS = c.Refresh.NextAttemptAt.Sub(now).Milliseconds()
	}
	if at := c.Refresh.RetryAvailableAt; c.Refresh.Phase == CatalogFailed && at != nil && at.After(now) {
		out.RetryAfterMS = max(out.RetryAfterMS, at.Sub(now).Milliseconds())
	}
	return out
}

func trimLegacySavedReleaseClaim(message string) string {
	message = strings.TrimSpace(message)
	for _, claim := range []string{"Previously saved versions remain available.", "Saved versions remain available.", "No saved versions are available."} {
		message = strings.TrimSpace(strings.TrimSuffix(message, claim))
	}
	return message
}

func (s *Service) RequestComponentVersions(ctx context.Context, kind, id string, request CatalogRequest) (ComponentVersionResult, error) {
	if err := s.validateComponent(ctx, kind, id); err != nil {
		return ComponentVersionResult{}, err
	}
	repo, ok := s.repository.(ComponentCatalogRepository)
	if !ok {
		return ComponentVersionResult{}, ErrCatalogUnavailable
	}
	catalog, err := repo.RequestComponentCatalog(ctx, s.config.ComponentKey(kind, id), request, s.now().UTC())
	if err != nil {
		return ComponentVersionResult{}, err
	}
	return componentVersionResult(catalog, "", 1, 20, s.now()), nil
}
