package publicrelease

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/installation"
	"golang.org/x/mod/semver"
)

const (
	startupJitter   = 5 * time.Minute
	checkInterval   = 6 * time.Hour
	intervalJitter  = 30 * time.Minute
	identityRetry   = time.Minute
	preferenceLimit = 3 * time.Second
	cacheLifetime   = 7 * time.Hour
)

var ErrUnsupported = errors.New("release checks require a stable public installation")

type PreferenceStore interface {
	LoadReleaseUpdatePreference(context.Context, string) (installation.ReleaseUpdatePreference, error)
	SaveReleaseUpdatePreference(context.Context, string, int64, bool) (installation.ReleaseUpdatePreference, error)
}

type Settings struct {
	Supported        bool     `json:"supported"`
	Enabled          bool     `json:"enabled"`
	Revision         int64    `json:"revision"`
	InstalledVersion string   `json:"installed_version,omitempty"`
	Available        *Release `json:"available,omitempty"`
}

type Release struct {
	Version  string `json:"version"`
	NotesURL string `json:"notes_url"`
	Command  string `json:"command"`
}

type cachedRelease struct {
	tag     string
	expires time.Time
}

type Checker struct {
	owner    string
	store    PreferenceStore
	identity func() (installedIdentity, bool)
	client   *http.Client

	mu     sync.Mutex
	cached cachedRelease
	cancel context.CancelFunc
}

func NewChecker(owner string, store PreferenceStore, installationID, platform string) *Checker {
	return &Checker{owner: owner, store: store, client: newClient(), identity: func() (installedIdentity, bool) {
		return readInstalledIdentity(installedIdentityPath, installationID, platform)
	}}
}

// Run alone contacts GitHub. Browser requests read the installation projection
// and the in-memory result independently of the polling schedule.
func (c *Checker) Run(ctx context.Context) {
	timer := time.NewTimer(time.Duration(rand.Int64N(int64(startupJitter))))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			timer.Reset(c.refresh(ctx))
		}
	}
}

func (c *Checker) refresh(ctx context.Context) time.Duration {
	if _, supported := c.identity(); !supported {
		c.mu.Lock()
		c.cached = cachedRelease{}
		c.mu.Unlock()
		return identityRetry
	}
	interval := checkInterval - intervalJitter + time.Duration(rand.Int64N(2*int64(intervalJitter)))
	attempt, cancel, ok := c.begin(ctx)
	if !ok {
		return interval
	}
	defer cancel()
	tag, retry := c.latest(attempt)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cancel = nil
	if attempt.Err() == nil {
		c.cached = cachedRelease{tag: tag, expires: time.Now().Add(cacheLifetime)}
	}
	return max(interval, retry)
}

func (c *Checker) begin(ctx context.Context) (context.Context, context.CancelFunc, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	read, stop := context.WithTimeout(ctx, preferenceLimit)
	preference, err := c.store.LoadReleaseUpdatePreference(read, c.owner)
	stop()
	if err != nil || !preference.Enabled || ctx.Err() != nil {
		c.cached = cachedRelease{}
		return nil, nil, false
	}
	attempt, cancel := context.WithCancel(ctx)
	c.cancel = cancel
	return attempt, cancel, true
}

func (c *Checker) Settings(ctx context.Context, owner string) (Settings, error) {
	local, supported := c.identity()
	if !supported {
		return Settings{}, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	preference, err := c.store.LoadReleaseUpdatePreference(ctx, owner)
	if err != nil {
		return Settings{}, err
	}
	return c.settings(local, preference), nil
}

func (c *Checker) SetEnabled(ctx context.Context, owner string, expected int64, enabled bool) (Settings, error) {
	local, supported := c.identity()
	if !supported {
		return Settings{}, ErrUnsupported
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	preference, err := c.store.SaveReleaseUpdatePreference(ctx, owner, expected, enabled)
	if err != nil {
		return Settings{}, err
	}
	if !preference.Enabled {
		c.cached = cachedRelease{}
		if c.cancel != nil {
			c.cancel()
		}
	}
	return c.settings(local, preference), nil
}

func (c *Checker) settings(local installedIdentity, preference installation.ReleaseUpdatePreference) Settings {
	result := Settings{Supported: true, Enabled: preference.Enabled, Revision: preference.Revision, InstalledVersion: local.Version}
	if tag := c.cached.tag; preference.Enabled && tag != "" && time.Now().Before(c.cached.expires) && semver.Compare(tag, local.Version) > 0 {
		result.Available = &Release{Version: tag, NotesURL: releaseNotesURL + tag, Command: updateCommand(local.StateDir, tag)}
	}
	return result
}
