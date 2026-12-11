package mattermost

import (
	"context"
	"maps"
	"net/http"
)

const deliveryEditMarkerProp = "pandbox_delivery_update"

// An edit already has a target. Verify that exact post and keep its creation
// marker intact. Once readback is unprovable, post the same update separately
// and leave the unverified target alone.
func (s *eventSender) editReplayPost(ctx context.Context, id string, p post,
	edit func(context.Context, post) error) partResult {
	send := func(ctx context.Context) (post, error) {
		return post{ID: id}, edit(ctx, p)
	}
	scope, ok := ctx.Value(replayWriteContextKey{}).(replayWriteScope)
	if !ok {
		return deliverPart(ctx, s.write, send)
	}
	receipt, key := scope.editReceipt(id)
	if receipt.confirmed.ID != "" {
		return partResult{outcome: deliveryConfirmed, post: receipt.confirmed}
	}
	repost := func() partResult {
		p.ID, p.RootID = "", ""
		p.Props = maps.Clone(p.Props)
		delete(p.Props, deliveryEditMarkerProp)
		delete(p.Props, toolInvocationProp)
		return s.createPost(replayPart(markUnprovenPost(ctx), "edit-recovery/"+id), p, s.write, true)
	}
	if receipt.marked(ctx) {
		return repost()
	}
	if err := s.checkLink(ctx); err != nil {
		return receipt.failedEdit(err)
	}
	existing, err := s.worker.client.readPostForProof(ctx, id)
	if err != nil {
		// A verified deletion cannot still hold a visible edit.
		if hasPostError(err, http.StatusNotFound, missingPostError) {
			return partResult{outcome: deliveryRefused, err: err}
		}
		if receipt.allowUnproven(ctx, err) {
			return repost()
		}
		return receipt.failedEdit(err)
	}
	if existing.ID != id || existing.ChannelID != s.channelID || existing.UserID != key.botID {
		err := invalidPostProof()
		if receipt.allowUnproven(ctx, err) {
			return repost()
		}
		return receipt.failedEdit(err)
	}
	if existing.Props[deliveryEditMarkerProp] == key.marker() {
		receipt.confirmed = existing
		return partResult{outcome: deliveryConfirmed, post: existing}
	}
	props := maps.Clone(p.Props)
	if props == nil {
		props = make(map[string]any, 2)
	}
	for _, markerProp := range []string{deliveryMarkerProp, toolInvocationProp} {
		if marker, ok := existing.Props[markerProp].(string); ok {
			props[markerProp] = marker
		}
	}
	props[deliveryEditMarkerProp] = key.marker()
	p.Props = props
	if existing.Props[possibleDuplicateProp] == true {
		p = markPossibleDuplicate(p)
	}
	if !receipt.intent.IsZero() {
		p = receipt.pending
	}
	send = func(ctx context.Context) (post, error) {
		return post{ID: id}, classifyPostRefusal(edit(ctx, p), key, id, true)
	}
	result, uncertainSince, err := writePost(ctx, s.write, send)
	if err != nil {
		if receipt.intent.IsZero() && !uncertainSince.IsZero() {
			receipt.intent, receipt.pending = uncertainSince, p
		}
		return receipt.failedEdit(err)
	}
	receipt.confirmed = result
	return partResult{outcome: deliveryConfirmed, post: result}
}

// Optional cleanup may update an acknowledged post, but cannot hold the
// event or create a replacement after a provider failure.
func (s *eventSender) editVisiblePostOnce(ctx context.Context, id string, p post) partResult {
	if id == "" || s.pacer == nil || s.checkLink == nil {
		return partResult{outcome: deliveryIgnored}
	}
	request, cancel := context.WithTimeout(ctx, toolUpdateTimeout)
	defer cancel()
	if err := s.pacer.Attempt(request, s.checkLink, func(ctx context.Context) error {
		return s.worker.client.editPost(ctx, id, p.Message, p.Props)
	}); err != nil {
		return partResult{outcome: deliveryIgnored}
	}
	p.ID = id
	return partResult{outcome: deliveryConfirmed, post: p}
}

func invalidPostProof() error {
	return postProofUnavailable{withOperation(errResponse, "read_post")}
}

func (c client) readPostForProof(ctx context.Context, id string) (post, error) {
	ctx, cancel := context.WithTimeout(ctx, deliveryLookupBudget)
	defer cancel()
	p, err := c.getPost(ctx, id)
	return p, historyProofError(err)
}

func (s replayWriteScope) editReceipt(id string) (*postReceipt, deliveryWriteKey) {
	return s.receipt("edit/" + s.key.part + "/" + id)
}

func (r *postReceipt) failedEdit(err error) partResult {
	if !r.intent.IsZero() || postMayHaveSucceeded(err) {
		return partResult{outcome: deliveryUnconfirmed, err: err}
	}
	return partResult{outcome: deliveryRefused, err: err}
}

func preserveCreateMarker(target *post, created post) {
	if created.Props[possibleDuplicateProp] == true {
		*target = markPossibleDuplicate(*target)
	}
	if marker, ok := created.Props[deliveryMarkerProp].(string); ok {
		if target.Props == nil {
			target.Props = make(map[string]any, 1)
		}
		target.Props[deliveryMarkerProp] = marker
	}
}
