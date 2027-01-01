package mattermost

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"time"
)

const possibleDuplicateProp = "pandbox_possible_duplicate"

func markPossibleDuplicate(p post) post {
	const label = "Possible duplicate"
	props := maps.Clone(p.Props)
	if props == nil {
		props = make(map[string]any, 2)
	}
	if props[possibleDuplicateProp] == true {
		return p
	}
	cards, _ := props["attachments"].([]outputCard)
	if len(cards) == 0 {
		cards = []outputCard{newOutputCard(label, cardWarning)}
	} else {
		cards = slices.Clone(cards)
		cards[0].Title = label + " · " + cards[0].Title
	}
	props["attachments"], props[possibleDuplicateProp] = cards, true
	p.Props = props
	return p
}

// A receipt is held by the ordered sender while its event is uncheckpointed.
// Cold replay can also look for the marker when the in-memory receipt is gone.
type postReceipt struct {
	intent            time.Time
	confirmed         post
	pending           post
	tooLarge          error
	uploadedFileID    string
	settledWithoutAck bool
	proofFailed       bool
	rejectedRoot      bool
}

func (r *postReceipt) marked(ctx context.Context) bool {
	return isMarkedPost(ctx) || markedRecovery(ctx) && r.proofFailed
}

func (r *postReceipt) allowUnproven(ctx context.Context, err error) bool {
	var unavailable postProofUnavailable
	if !errors.As(err, &unavailable) {
		return false
	}
	r.proofFailed = true
	return r.marked(ctx)
}

func (r *postReceipt) create(ctx context.Context, c client, p post, key deliveryWriteKey, recovering bool,
	check func(context.Context) error,
	write func(context.Context, func(context.Context) error) error,
) partResult {
	if r.settledWithoutAck {
		return partResult{outcome: deliverySkipped}
	}
	var validate func(post) bool
	if len(p.FileIDs) != 0 {
		validate = validFilePostReceipt
	}
	if found, err := r.readback(ctx, c, key, recovering, check, validate); err != nil {
		return partResult{outcome: deliveryUnconfirmed, err: err}
	} else if found.ID != "" {
		return partResult{outcome: deliveryConfirmed, post: found}
	}
	if r.tooLarge != nil {
		return partResult{outcome: deliveryRefused, err: r.tooLarge, permanent: true}
	}
	marker := key.marker()

	if !r.intent.IsZero() {
		if r.rejectedRoot {
			r.pending.RootID = p.RootID
		}
		p = r.pending
	} else {
		p = markDeliveryPost(p, marker)
	}
	marked := r.marked(ctx)
	if marked {
		p = markPossibleDuplicate(p)
		ctx = markUnprovenPost(ctx)
	}
	var attempted bool
	result, uncertainSince, err := writePost(ctx, write, func(ctx context.Context) (post, error) {
		// Only a dispatched request gives the author repair evidence about
		// this post. A pacing or link check can fail without sending it.
		r.pending = p
		attempted = true
		created, err := c.createPost(ctx, p)
		if err != nil {
			return post{}, classifyPostRefusal(err, key, p.RootID, false)
		}
		if len(created.FileIDs) == 0 {
			created.FileIDs = p.FileIDs
		}
		if created.ID == "" || (created.ChannelID != "" && created.ChannelID != p.ChannelID) ||
			(validate != nil && !validate(created)) {
			return post{}, errResponse
		}
		return created, nil
	})
	if err == nil {
		preserveCreateMarker(&result, p)
		r.confirmed = result
		return partResult{outcome: deliveryConfirmed, post: result}
	}
	if marked && attempted && (!uncertainSince.IsZero() || rejectedMarkedPost(err)) {
		r.settledWithoutAck = true
		return partResult{outcome: deliverySkipped, err: err}
	}
	if marked && attempted && rejectedPostRoot(err) {
		// Let thread handling verify deletion and choose a new root.
		// Keep this part's original payload and delivery marker.
		r.rejectedRoot = true
		return partResult{outcome: deliveryRefused, err: err}
	}
	if r.intent.IsZero() && !uncertainSince.IsZero() {
		r.intent, r.pending = uncertainSince, p
	}
	if !r.intent.IsZero() {
		return partResult{outcome: deliveryUnconfirmed, err: err}
	}
	if errors.Is(err, statusError(http.StatusRequestEntityTooLarge)) {
		r.tooLarge = err
	}
	return partResult{outcome: deliveryRefused, err: err, permanent: r.tooLarge != nil}
}

func rejectedMarkedPost(err error) bool {
	if outputAccessReason(err) != "" || rejectedPostRoot(err) {
		return false
	}
	var refusal postContentRefusal
	return errors.As(err, &refusal) || errors.Is(err, statusError(http.StatusRequestEntityTooLarge)) ||
		errors.Is(err, statusError(http.StatusBadRequest))
}

func rejectedPostRoot(err error) bool {
	return hasPostError(err, http.StatusBadRequest, invalidRootError) ||
		hasPostError(err, http.StatusBadRequest, crossChannelRootError)
}

func (r *postReceipt) readback(ctx context.Context, c client, key deliveryWriteKey, recovering bool,
	check func(context.Context) error, validate func(post) bool) (post, error) {
	if r.confirmed.ID != "" {
		return r.confirmed, nil
	}
	if r.tooLarge != nil || r.marked(ctx) || (!recovering && r.intent.IsZero()) {
		return post{}, nil
	}
	if err := check(ctx); err != nil {
		return post{}, err
	}
	earliest := r.intent
	if scope, ok := ctx.Value(replayWriteContextKey{}).(replayWriteScope); ok && scope.writes != nil && earliest.IsZero() {
		earliest = scope.writes.eventAt
	}
	found, err := c.findDeliveryPost(ctx, key.link.ChannelID, key.botID, key.marker(), earliest)
	if err == nil && found.ID != "" && validate != nil && !validate(found) {
		err = historyProofError(withOperation(errResponse, "read_channel_posts"))
	}
	if err != nil {
		if r.allowUnproven(ctx, err) {
			return post{}, nil
		}
		return post{}, err
	}
	r.proofFailed = false
	if found.ID != "" {
		r.confirmed = found
	}
	return found, nil
}
