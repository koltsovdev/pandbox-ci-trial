package mattermost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"strconv"
	"time"
)

const (
	deliveryMarkerProp         = "pandbox_delivery"
	deliveryLookupPageSize     = 50
	deliveryLookupBudget       = 4 * time.Second
	deliveryLookupIntentMargin = 10 * time.Minute
)

var errDeliveryProofWindow = errors.New("recent Mattermost posts do not cover the delivery window")

type postProofUnavailable struct{ error }

func (e postProofUnavailable) Unwrap() error { return e.error }

func historyProofError(err error) error {
	if postMayHaveSucceeded(err) {
		return postProofUnavailable{err}
	}
	return err
}

type proofPageKey struct{}

// One delivery attempt may check a refusal marker and several parts. They
// can all use the same provider observation until the reader retries.
type proofPage struct {
	channel string
	posts   channelPostList
	err     error
}

func (c client) recentPostsForProof(ctx context.Context, channelID string) (channelPostList, error) {
	cache, _ := ctx.Value(proofPageKey{}).(*proofPage)
	if cache != nil && cache.channel == channelID {
		return cache.posts, cache.err
	}
	ctx, cancel := context.WithTimeout(ctx, deliveryLookupBudget)
	defer cancel()
	query := url.Values{
		"per_page":         {strconv.Itoa(deliveryLookupPageSize)},
		"skipFetchThreads": {"true"},
		"collapsedThreads": {"false"},
	}
	page, err := c.readChannelPosts(ctx, channelID, query)
	if cache != nil {
		cache.channel, cache.posts, cache.err = channelID, page, err
	}
	return page, err
}

// A write key names a logical operation, including the branch of a split or
// fallback. Neither an HTTP attempt nor the current rendering names a write.
type deliveryWriteKey struct {
	link       Link
	generation string
	botID      string
	seq        uint64
	kind       string
	part       string
}

func (key deliveryWriteKey) marker() string {
	hash := sha256.New()
	_, _ = fmt.Fprintf(hash, "%q\n%q\n%q\n%q\n%q\n%d\n%q\n%q",
		key.link.Instance, key.link.ChannelID, key.link.ConversationID, key.generation,
		key.botID, key.seq, key.kind, key.part)
	return "v1-" + hex.EncodeToString(hash.Sum(nil)[:16])
}

func markDeliveryPost(p post, marker string) post {
	if p.Props == nil {
		p.Props = make(map[string]any, 1)
	} else {
		p.Props = maps.Clone(p.Props)
	}
	p.Props[deliveryMarkerProp] = marker
	p.PendingPostID = "pandbox-delivery-" + marker
	return p
}

func (c client) findDeliveryPost(ctx context.Context, channelID, botID, marker string, intent time.Time) (post, error) {
	return c.findChannelPost(ctx, channelID, botID, intent, func(p post) bool {
		return p.DeleteAt == 0 && p.Props[deliveryMarkerProp] == marker
	})
}

func (c client) findChannelPost(ctx context.Context, channelID, botID string, intent time.Time, match func(post) bool) (post, error) {
	page, err := c.recentPostsForProof(ctx, channelID)
	if err != nil {
		return post{}, historyProofError(err)
	}
	if page.Order == nil || page.Posts == nil || len(page.Order) > deliveryLookupPageSize {
		return post{}, historyProofError(errResponse)
	}
	seen := make(map[string]struct{}, len(page.Order))
	parents := make(map[string]struct{})
	completeOrder := true
	var lastCreated int64
	var found post
	for _, id := range page.Order {
		item, ok := page.Posts[id]
		_, duplicate := seen[id]
		if !ok || duplicate || id == "" || id != item.ID ||
			item.ChannelID != channelID || item.UserID == "" || item.CreateAt <= 0 {
			return post{}, historyProofError(errResponse)
		}
		seen[id] = struct{}{}
		if item.RootID != "" {
			parents[item.RootID] = struct{}{}
		}
		if found.ID == "" && item.UserID == botID && match(item) {
			found = item
		}
		if lastCreated > 0 && item.CreateAt > lastCreated {
			completeOrder = false
		}
		lastCreated = item.CreateAt
	}
	// Mattermost includes a reply's parent in Posts even if the parent
	// falls outside this page. Only ordered rows can prove a delivery.
	for id := range page.Posts {
		_, ordered := seen[id]
		_, parent := parents[id]
		if !ordered && !parent {
			return post{}, historyProofError(errResponse)
		}
	}
	if found.ID != "" {
		return found, nil
	}
	// A full page proves absence only if its verified time range starts
	// before the earliest plausible write. Do not walk a large channel.
	if len(page.Order) < deliveryLookupPageSize ||
		(completeOrder && !intent.IsZero() && lastCreated < intent.Add(-deliveryLookupIntentMargin).UnixMilli()) {
		return post{}, nil
	}
	return post{}, postProofUnavailable{errDeliveryProofWindow}
}
