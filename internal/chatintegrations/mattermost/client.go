package mattermost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
)

const (
	actionPath         = "/api/v1/integrations/mattermost/action"
	restRequestTimeout = 12 * time.Second
)

type client struct {
	base  string
	token string
	http  *http.Client
}

func newClient(base, token string) client {
	return client{base: base, token: token, http: &http.Client{
		// The owner configured the destination of the bot token.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

type statusError int

func (e statusError) Error() string { return fmt.Sprintf("Mattermost returned HTTP %d", e) }

type postAPIError struct {
	status statusError
	id     string
}

func (e postAPIError) Error() string { return e.status.Error() }
func (e postAPIError) Unwrap() error { return e.status }

var errTransport = errors.New("could not reach Mattermost")
var errResponse = errors.New("could not read Mattermost response")
var errRequestTimeout = fmt.Errorf("request to Mattermost timed out: %w", errTransport)

type operationError struct {
	error
	operation string
}

func (e operationError) Unwrap() error { return e.error }

func withOperation(err error, operation string) error {
	if err != nil {
		return operationError{error: err, operation: operation}
	}
	return nil
}

type rateLimitError struct{ wait time.Duration }

func (rateLimitError) Error() string { return statusError(http.StatusTooManyRequests).Error() }

func (e rateLimitError) Unwrap() []error {
	return []error{statusError(http.StatusTooManyRequests), delivery.RateLimited{RetryAfter: e.wait}}
}

func retryAfter(value string) time.Duration {
	seconds, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
	if err == nil || errors.Is(err, strconv.ErrRange) {
		const maxSeconds = uint64(math.MaxInt64 / int64(time.Second))
		return time.Duration(min(seconds, maxSeconds)) * time.Second
	}
	if date, err := http.ParseTime(value); err == nil {
		return max(0, time.Until(date))
	}
	return 0
}

func (c client) request(ctx context.Context, method, path string, input, result any) error {
	ctx, cancel := context.WithTimeout(ctx, restRequestTimeout)
	defer cancel()
	var body io.Reader
	if input != nil {
		b, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	resp, err := c.do(ctx, method, path, body, "application/json")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if result != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(result); err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
				return errRequestTimeout
			}
			return errResponse
		}
	}
	return nil
}

func (c client) do(ctx context.Context, method, path string, body io.Reader, contentType string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+"/api/v4"+path, body)
	if err != nil {
		return nil, errors.New("could not build Mattermost request")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	if err := delivery.CheckMutation(ctx); err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, errRequestTimeout
		}
		return nil, errTransport
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		resp.Body.Close()
		return nil, rateLimitError{wait: retryAfter(resp.Header.Get("Retry-After"))}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		status := statusError(resp.StatusCode)
		if (status == http.StatusBadRequest && method == http.MethodPost && path == "/posts") ||
			(status == http.StatusBadRequest && method == http.MethodPut && strings.HasPrefix(path, "/posts/") && strings.HasSuffix(path, "/patch")) ||
			(status == http.StatusNotFound && method == http.MethodGet && strings.HasPrefix(path, "/posts/")) {
			var body struct {
				ID string `json:"id"`
			}
			if json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&body) == nil {
				return nil, postAPIError{status: status, id: body.ID}
			}
		}
		return nil, status
	}
	return resp, nil
}

type user struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	IsBot    bool   `json:"is_bot"`
}

func (c client) identity(ctx context.Context) (user, error) {
	var result user
	err := c.request(ctx, http.MethodGet, "/users/me", nil, &result)
	return result, err
}

type post struct {
	channelType   string         // authenticated WebSocket delivery hint
	ID            string         `json:"id,omitempty"`
	ChannelID     string         `json:"channel_id,omitempty"`
	UserID        string         `json:"user_id,omitempty"`
	RootID        string         `json:"root_id,omitempty"`
	CreateAt      int64          `json:"create_at,omitempty"`
	DeleteAt      int64          `json:"delete_at,omitempty"`
	Message       string         `json:"message"`
	Type          string         `json:"type,omitempty"`
	FileIDs       []string       `json:"file_ids,omitempty"`
	Props         map[string]any `json:"props,omitempty"`
	PendingPostID string         `json:"pending_post_id,omitempty"`

	// Local rendering metadata for the exact post under an active receipt.
	authorFallback string
	authorStripped bool
}

func (c client) createPost(ctx context.Context, input post) (post, error) {
	var result post
	err := c.request(ctx, http.MethodPost, "/posts", input, &result)
	return result, withOperation(err, "create_post")
}

func (c client) editPost(ctx context.Context, id, text string, props map[string]any) error {
	err := c.request(ctx, http.MethodPut, "/posts/"+url.PathEscape(id)+"/patch", post{Message: text, Props: props}, nil)
	return withOperation(err, "edit_post")
}

func (c client) getPost(ctx context.Context, id string) (post, error) {
	var result post
	err := c.request(ctx, http.MethodGet, "/posts/"+url.PathEscape(id), nil, &result)
	return result, withOperation(err, "read_post")
}

type channelPostList struct {
	Order []string        `json:"order"`
	Posts map[string]post `json:"posts"`
}

func (c client) channelPosts(ctx context.Context, channel, after string, limit int) (channelPostList, error) {
	query := url.Values{"per_page": {strconv.Itoa(limit)}, "page": {"0"}, "collapsedThreads": {"false"}}
	if after != "" {
		query.Set("after", after)
	}
	return c.readChannelPosts(ctx, channel, query)
}

func (c client) readChannelPosts(ctx context.Context, channel string, query url.Values) (channelPostList, error) {
	var list channelPostList
	err := c.request(ctx, http.MethodGet, "/channels/"+url.PathEscape(channel)+"/posts?"+query.Encode(), nil, &list)
	return list, withOperation(err, "read_channel_posts")
}

type channel struct {
	Name      string          `json:"name"`
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	Header    string          `json:"header"`
	CcSession json.RawMessage `json:"cc_session,omitempty"`
}

func (c client) channel(ctx context.Context, id string) (channel, error) {
	var result channel
	err := c.request(ctx, http.MethodGet, "/channels/"+url.PathEscape(id), nil, &result)
	return result, err
}

func (c client) patchChannelHeader(ctx context.Context, id, header string) error {
	return c.request(ctx, http.MethodPut, "/channels/"+url.PathEscape(id)+"/patch", map[string]string{"header": header}, nil)
}

func (c client) patchChannelCcSession(ctx context.Context, id string, state ccSession) error {
	return c.request(ctx, http.MethodPut, "/channels/"+url.PathEscape(id)+"/patch", map[string]ccSession{"cc_session": state}, nil)
}

func (c client) typing(ctx context.Context, botID, channelID string) error {
	return c.request(ctx, http.MethodPost, "/users/"+url.PathEscape(botID)+"/typing", map[string]string{"channel_id": channelID}, nil)
}

func (c client) directBetween(ctx context.Context, id, botID, userID string) bool {
	var members []struct {
		UserID string `json:"user_id"`
	}
	if c.request(ctx, http.MethodGet, "/channels/"+url.PathEscape(id)+"/members?per_page=3", nil, &members) != nil || len(members) != 2 {
		return false
	}
	return (members[0].UserID == botID && members[1].UserID == userID) ||
		(members[1].UserID == botID && members[0].UserID == userID)
}

func (c client) member(ctx context.Context, channelID, userID string) error {
	return c.request(ctx, http.MethodGet, "/channels/"+url.PathEscape(channelID)+"/members/"+url.PathEscape(userID), nil, nil)
}

type clientConfig struct {
	postLimit               int
	fileLimit               int64
	fileAttachmentsDisabled bool
	identity                identityFlags
}

func (c client) clientConfig(ctx context.Context) (clientConfig, error) {
	var config map[string]string
	if err := c.request(ctx, http.MethodGet, "/config/client?format=old", nil, &config); err != nil {
		return clientConfig{}, err
	}
	limit, err := strconv.Atoi(config["MaxPostSize"])
	if err != nil || limit <= 0 {
		return clientConfig{}, errors.New("post size limit is missing from the Mattermost client configuration")
	}
	fileLimit, _ := strconv.ParseInt(config["MaxFileSize"], 10, 64)
	return clientConfig{postLimit: limit, fileLimit: fileLimit, fileAttachmentsDisabled: config["EnableFileAttachments"] == "false", identity: identityFlags{
		username: config["EnablePostUsernameOverride"],
		icon:     config["EnablePostIconOverride"],
	}}, nil
}

type socketEvent struct {
	Event     string                     `json:"event"`
	Data      map[string]json.RawMessage `json:"data"`
	Broadcast struct {
		ChannelID string `json:"channel_id"`
	} `json:"broadcast"`
}

func (event socketEvent) value(key string) string {
	var result string
	_ = json.Unmarshal(event.Data[key], &result)
	return result
}
