package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestMarkedPostChecksChannelBeforeReposting(t *testing.T) {
	for _, scenario := range []struct {
		name      string
		wantCalls string
	}{
		{name: "found", wantCalls: "POST GET"},
		{name: "miss", wantCalls: "POST GET POST"},
		{name: "miss then refusal", wantCalls: "POST GET POST"},
		{name: "denied", wantCalls: "POST GET"},
		{name: "wrong channel", wantCalls: "POST GET"},
		{name: "page error", wantCalls: "POST GET"},
		{name: "malformed", wantCalls: "POST GET"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			key := deliveryWriteKey{link: Link{Instance: "server", ChannelID: "room", ConversationID: "conversation"},
				generation: "generation", botID: "bot", seq: 7, kind: "event", part: "text/0"}
			var calls []string
			var saved post
			c := newClient("https://mattermost.invalid", "fixture")
			c.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
				calls = append(calls, req.Method)
				if req.Method == http.MethodPost {
					var candidate post
					if err := json.NewDecoder(req.Body).Decode(&candidate); err != nil {
						t.Fatal(err)
					}
					if candidate.PendingPostID != "pandbox-delivery-"+key.marker() ||
						candidate.Props[deliveryMarkerProp] != key.marker() || candidate.Props["role"] != "primary" {
						t.Fatalf("unexpected write: %+v", candidate)
					}
					candidate.ID, candidate.UserID = "receipt", "bot"
					if saved.ID == "" {
						saved = candidate
						return nil, errors.New("lost acknowledgment")
					}
					if scenario.name == "miss then refusal" {
						if candidate.RootID != saved.RootID || candidate.Message != saved.Message {
							t.Fatalf("retry changed the original write: %+v", candidate)
						}
						return &http.Response{StatusCode: http.StatusBadRequest, Body: http.NoBody}, nil
					}
					return receiptResponse(t, candidate), nil
				}
				if req.URL.Path != "/api/v4/channels/room/posts" || req.URL.Query().Get("collapsedThreads") != "false" {
					t.Fatalf("unexpected lookup URL: %s", req.URL)
				}
				switch scenario.name {
				case "found":
					return receiptResponse(t, receiptPage(saved)), nil
				case "miss then refusal":
					return receiptResponse(t, receiptPage()), nil
				case "miss":
					forged := saved
					forged.UserID, forged.ID = "foreign", "copy"
					return receiptResponse(t, receiptPage(forged)), nil
				case "wrong channel":
					wrongChannel := saved
					wrongChannel.ChannelID = "other"
					return receiptResponse(t, receiptPage(wrongChannel)), nil
				case "denied":
					return &http.Response{StatusCode: http.StatusForbidden, Body: http.NoBody}, nil
				case "page error":
					return nil, errors.New("history unavailable")
				default:
					return receiptResponse(t, struct{}{}), nil
				}
			})
			check := func(context.Context) error { return nil }
			write := func(ctx context.Context, send func(context.Context) error) error { return send(ctx) }
			var receipt postReceipt
			p := post{ChannelID: "room", RootID: "thread", Message: "original", Props: map[string]any{"role": "primary"}}
			if result := receipt.create(t.Context(), c, p, key, false, check, write); result.outcome != deliveryUnconfirmed {
				t.Fatalf("lost ACK result: %+v", result)
			}
			result := receipt.create(t.Context(), c, p, key, false, check, write)
			if got := strings.Join(calls, " "); got != scenario.wantCalls {
				t.Fatalf("calls %q, want %q", got, scenario.wantCalls)
			}
			if scenario.name == "found" || scenario.name == "miss" {
				if result.outcome != deliveryConfirmed || result.post.ID != "receipt" || result.post.RootID != "thread" {
					t.Fatalf("recovered result: %+v", result)
				}
			} else if result.outcome != deliveryUnconfirmed || result.err == nil {
				t.Fatalf("failed scan result: %+v", result)
			}
			if scenario.name == "miss then refusal" && (!errors.Is(result.err, statusError(http.StatusBadRequest)) || result.permanent) {
				t.Fatalf("the refusal after an uncertain write settled it: %+v", result)
			}
			if _, changed := p.Props[deliveryMarkerProp]; changed {
				t.Fatal("delivery marker changed caller's post properties")
			}
		})
	}
}

func TestMattermostColdReceiptAcceptsSupplementalThreadParent(t *testing.T) {
	key := deliveryWriteKey{link: Link{ChannelID: "channel"}, botID: "bot", seq: 7, kind: "event"}
	reply := markDeliveryPost(post{ID: "reply", RootID: "parent", ChannelID: "channel", UserID: "bot", CreateAt: 2}, key.marker())
	parent := post{ID: "parent", ChannelID: "channel", UserID: "bot", CreateAt: 1}
	for _, extra := range []string{"parent", "unexplained"} {
		t.Run(extra, func(t *testing.T) {
			page := channelPostList{Order: []string{reply.ID}, Posts: map[string]post{reply.ID: reply, extra: parent}}
			c := newClient("https://mattermost.invalid", "fixture")
			c.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet {
					t.Errorf("replayed a receipt with an unexpected %s", req.Method)
				}
				return receiptResponse(t, page), nil
			})
			var receipt postReceipt
			result := receipt.create(t.Context(), c, post{ChannelID: "channel"}, key, true,
				func(context.Context) error { return nil },
				func(ctx context.Context, send func(context.Context) error) error { return send(ctx) })
			if extra == "parent" {
				if result.outcome != deliveryConfirmed || result.post.ID != reply.ID {
					t.Fatalf("the ordered receipt was lost with a supplemental parent: %+v", result)
				}
			} else if result.outcome != deliveryUnconfirmed || !errors.Is(result.err, errResponse) {
				t.Fatalf("unexpected supplemental entry was trusted: %+v", result)
			}
		})
	}
}

func TestMattermostProofUsesOnePageAndRequiresTimeCoverage(t *testing.T) {
	attemptedAt := time.Now()
	page := make([]post, deliveryLookupPageSize)
	for i := range page {
		page[i] = post{ID: fmt.Sprint(i), ChannelID: "channel", UserID: "bot",
			CreateAt: attemptedAt.Add(-time.Duration(i) * time.Second).UnixMilli()}
	}
	reads := 0
	c := newClient("https://mattermost.invalid", "fixture")
	c.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
		reads++
		if query := req.URL.Query(); query.Get("per_page") != "50" || query.Has("before") || query.Has("since") {
			t.Fatalf("unbounded or displaced history lookup: %v", query)
		}
		return receiptResponse(t, receiptPage(page...)), nil
	})
	if _, err := c.findDeliveryPost(t.Context(), "channel", "bot", "marker", attemptedAt); !errors.Is(err, errDeliveryProofWindow) || reads != 1 {
		t.Fatalf("recent page without coverage: reads=%d err=%v", reads, err)
	}
	page[len(page)-1].CreateAt = attemptedAt.Add(-deliveryLookupIntentMargin - time.Second).UnixMilli()
	if found, err := c.findDeliveryPost(t.Context(), "channel", "bot", "marker", attemptedAt); err != nil || found.ID != "" || reads != 2 {
		t.Fatalf("covering page: found=%+v reads=%d err=%v", found, reads, err)
	}
	page[0].Props = map[string]any{deliveryMarkerProp: "first"}
	page[1].Props = map[string]any{deliveryMarkerProp: "second"}
	ctx := context.WithValue(t.Context(), proofPageKey{}, &proofPage{})
	for i, marker := range []string{"first", "second"} {
		if found, err := c.findDeliveryPost(ctx, "channel", "bot", marker, attemptedAt); err != nil || found.ID != page[i].ID || reads != 3 {
			t.Fatalf("shared proof page for %s: found=%+v reads=%d err=%v", marker, found, reads, err)
		}
	}
}

func TestMattermostEditRemainsUnconfirmedAfterReadbackMissAndRefusal(t *testing.T) {
	key := deliveryWriteKey{link: Link{ChannelID: "room"}, botID: "bot", seq: 7, kind: "event"}
	ctx := context.WithValue(t.Context(), replayWriteContextKey{}, replayWriteScope{
		key: key, writes: &replayWrites{receipts: make(map[deliveryWriteKey]*postReceipt)},
	})
	existing := post{ID: "target", UserID: "bot", ChannelID: "room"}
	var reads, writes int
	var originalMarker string
	c := newClient("https://mattermost.invalid", "fixture")
	c.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && req.URL.Path == "/api/v4/posts/target" {
			reads++
			return receiptResponse(t, existing), nil
		}
		if req.Method != http.MethodPut || req.URL.Path != "/api/v4/posts/target/patch" {
			t.Fatalf("unexpected write after unconfirmed edit: %s %s", req.Method, req.URL.Path)
		}
		var update post
		if err := json.NewDecoder(req.Body).Decode(&update); err != nil || update.Message != "original" {
			t.Fatalf("unexpected update: %+v, %v", update, err)
		}
		writes++
		if writes == 1 {
			originalMarker, _ = update.Props[deliveryEditMarkerProp].(string)
			return nil, errors.New("unknown edit outcome")
		}
		if originalMarker == "" || update.Props[deliveryEditMarkerProp] != originalMarker {
			t.Fatal("edit retry changed its marker")
		}
		return &http.Response{StatusCode: http.StatusBadRequest,
			Body: io.NopCloser(strings.NewReader(`{"id":"` + postEditTimeLimitError + `"}`))}, nil
	})
	sender := testEventSender(&worker{client: c}, "room")
	edit := func(ctx context.Context, p post) error { return c.editPost(ctx, "target", p.Message, p.Props) }
	if result := sender.editReplayPost(ctx, "target", post{Message: "original"}, edit); result.outcome != deliveryUnconfirmed {
		t.Fatalf("first edit = %+v", result)
	}
	result := sender.editReplayPost(ctx, "target", post{Message: "changed"}, edit)
	if result.outcome != deliveryUnconfirmed || !hasPostError(result.err, http.StatusBadRequest, postEditTimeLimitError) || reads != 2 || writes != 2 {
		t.Fatalf("retry result = %+v, %d reads, %d writes", result, reads, writes)
	}
}

func TestMarkedPostColdReplayAndKeyScopes(t *testing.T) {
	key := deliveryWriteKey{link: Link{Instance: "server", ChannelID: "channel", ConversationID: "conversation"},
		generation: "first", botID: "bot", seq: 8, kind: "event", part: "text/0"}
	marker := key.marker()
	other := key
	other.kind = "refusal"
	left, right := key, key
	left.part, right.part = "text/0/0", "text/0/1"
	relink := key
	relink.generation = "relinked"
	markers := map[string]struct{}{}
	for _, write := range []deliveryWriteKey{key, other, left, right, relink} {
		markers[write.marker()] = struct{}{}
	}
	if len(markers) != 5 {
		t.Fatalf("logical writes shared marker: %v", markers)
	}
	c := newClient("https://mattermost.invalid", "fixture")
	c.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet {
			t.Fatalf("replayed write posted again: %s", req.Method)
		}
		return receiptResponse(t, receiptPage(post{ID: "saved", ChannelID: "channel", UserID: "bot",
			Props: map[string]any{deliveryMarkerProp: marker}})), nil
	})
	var receipt postReceipt
	result := receipt.create(t.Context(), c, post{ChannelID: "channel"}, key, true,
		func(context.Context) error { return nil },
		func(context.Context, func(context.Context) error) error {
			t.Fatal("cold recovery attempted a write")
			return nil
		})
	if result.outcome != deliveryConfirmed || result.post.ID != "saved" {
		t.Fatalf("cold recovery result: %+v", result)
	}
}

func receiptPage(posts ...post) any {
	page := struct {
		Order []string        `json:"order"`
		Posts map[string]post `json:"posts"`
	}{Order: make([]string, 0, len(posts)), Posts: make(map[string]post, len(posts))}
	for _, p := range posts {
		if p.CreateAt == 0 {
			p.CreateAt = 1
		}
		page.Order = append(page.Order, p.ID)
		page.Posts[p.ID] = p
	}
	return page
}

func receiptResponse(t *testing.T, body any) *http.Response {
	t.Helper()
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(payload)))}
}

func TestReplayedAnswerPartsDoNotCreditAnOrdinalForDifferentText(t *testing.T) {
	key := deliveryWriteKey{seq: 1, kind: "event"}
	ctx := context.WithValue(t.Context(), replayWriteContextKey{}, replayWriteScope{key: key})
	restarted := context.WithValue(t.Context(), replayWriteContextKey{}, replayWriteScope{key: key, writes: &replayWrites{recovering: true}})
	marker := func(ctx context.Context, index int, text string) string {
		part := replayTextPart(ctx, index, text).Value(replayWriteContextKey{}).(replayWriteScope)
		return part.key.marker()
	}
	first := marker(ctx, 0, "first part")
	if first == marker(ctx, 0, "different split") ||
		first == marker(ctx, 1, "first part") ||
		first != marker(restarted, 0, "first part") {
		t.Fatal("answer marker did not pin the index and the exact text")
	}
}

func TestMattermostEditReadbackPreservesCreateAndInvocationMarkers(t *testing.T) {
	key := deliveryWriteKey{link: Link{ChannelID: "room"}, botID: "bot", seq: 7, kind: "event"}
	ctx := context.WithValue(t.Context(), replayWriteContextKey{}, replayWriteScope{
		key: key, writes: &replayWrites{receipts: make(map[deliveryWriteKey]*postReceipt)},
	})
	existing := post{ID: "target", UserID: "bot", ChannelID: "room",
		Props: map[string]any{deliveryMarkerProp: "create marker", "pandbox_tool_invocation": "tool marker"}}
	var puts int
	c := newClient("https://mattermost.invalid", "fixture")
	c.http.Transport = fileTestTransport(func(req *http.Request) (*http.Response, error) {
		switch req.Method {
		case http.MethodGet:
			return receiptResponse(t, existing), nil
		case http.MethodPut:
			puts++
			var update post
			if err := json.NewDecoder(req.Body).Decode(&update); err != nil {
				t.Fatal(err)
			}
			if update.Props[deliveryMarkerProp] != "create marker" ||
				update.Props["pandbox_tool_invocation"] != "tool marker" ||
				update.Props[deliveryEditMarkerProp] == nil {
				t.Fatalf("edit lost markers: %+v", update)
			}
			existing.Message, existing.Props = update.Message, update.Props
			return nil, errors.New("lost edit ACK")
		default:
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
			return nil, errors.New("unexpected request")
		}
	})
	sender := testEventSender(&worker{client: c}, "room")
	edit := func(ctx context.Context, update post) error {
		return c.editPost(ctx, "target", update.Message, update.Props)
	}
	update := post{Message: "settled", Props: map[string]any{"card": "new"}}
	if result := sender.editReplayPost(ctx, "target", update, edit); result.outcome != deliveryUnconfirmed {
		t.Fatalf("ambiguously applied edit: %+v", result)
	}
	if result := sender.editReplayPost(ctx, "target", update, edit); result.outcome != deliveryConfirmed || puts != 1 {
		t.Fatalf("readback of edit: %+v and %d writes", result, puts)
	}
	otherKey := key
	otherKey.seq++
	otherCtx := context.WithValue(t.Context(), replayWriteContextKey{}, replayWriteScope{
		key: otherKey, writes: &replayWrites{receipts: make(map[deliveryWriteKey]*postReceipt)},
	})
	existing.UserID = "foreign"
	if result := sender.editReplayPost(otherCtx, "target", update, edit); result.outcome == deliveryConfirmed || puts != 1 {
		t.Fatalf("foreign post used for edit: %+v and %d writes", result, puts)
	}
}
