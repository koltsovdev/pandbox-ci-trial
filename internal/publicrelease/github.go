package publicrelease

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const repository = "koltsovdev/pandbox"
const latestReleaseURL = "https://api.github.com/repos/" + repository + "/releases/latest"
const releaseNotesURL = "https://github.com/" + repository + "/releases/tag/"
const requestTimeout = 5 * time.Second
const responseLimit = 1 << 20

func newClient() *http.Client {
	return &http.Client{
		Timeout: requestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (c *Checker) latest(ctx context.Context) (string, time.Duration) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, latestReleaseURL, nil)
	if err != nil {
		return "", 0
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("User-Agent", "Pandbox")
	response, err := c.client.Do(request)
	if err != nil {
		return "", 0
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusForbidden, http.StatusTooManyRequests:
		return "", rateLimitDelay(response.Header, time.Now())
	case http.StatusOK:
		return decodeLatest(response.Body), 0
	default:
		return "", 0
	}
}

func decodeLatest(reader io.Reader) string {
	body, err := io.ReadAll(io.LimitReader(reader, responseLimit+1))
	if err != nil || len(body) > responseLimit {
		return ""
	}
	var release struct {
		Tag        string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if json.Unmarshal(body, &release) != nil || release.Draft || release.Prerelease || !stableTag(release.Tag) {
		return ""
	}
	return release.Tag
}

func rateLimitDelay(headers http.Header, now time.Time) time.Duration {
	var delay time.Duration
	value := strings.TrimSpace(headers.Get("Retry-After"))
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 {
		delay = time.Duration(min(seconds, math.MaxInt64/int64(time.Second))) * time.Second
	} else if until, err := http.ParseTime(value); err == nil {
		delay = max(0, until.Sub(now))
	}
	if reset, err := strconv.ParseInt(strings.TrimSpace(headers.Get("X-RateLimit-Reset")), 10, 64); err == nil {
		delay = max(delay, time.Unix(reset, 0).Sub(now))
	}
	return delay
}
