package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/execution"
)

func TestMobileConversationContextGET(t *testing.T) {
	fixture, pair, token, _ := mobileConversationFixture(t)
	p := pair.pair.Participant(conversation.Peer)
	limit := int64(200000)
	p.Context = &execution.ClaudeContext{Model: p.Spec.Model, Used: 64000, Window: &limit, PercentageBase: "window"}
	get := func() string {
		w := fixture.serve(withBearer(httptest.NewRequest(http.MethodGet, "/v1/conversations/p1", nil), token))
		if w.Code != 200 {
			t.Fatal(w.Code)
		}
		return w.Body.String()
	}
	if body := get(); !strings.Contains(body, `"context":{"used":64000,"limit":200000}`) || strings.Contains(body, "percentage_base") {
		t.Fatal(body)
	}
	// The latest count survives a new generation. A compaction ID
	// alone cannot tell whether the count preceded compaction.
	p.Generation++
	p.Compacts = []string{"compact"}
	if body := get(); !strings.Contains(body, `"context":{"used":64000,"limit":200000}`) {
		t.Fatal(body)
	}
	// An idle participant can still hold the previous model's measurement.
	p.State, p.Spec.Model = conversation.AgentIdle, "new-model"
	if body := get(); strings.Contains(body, `"context"`) {
		t.Fatal(body)
	}
	// A resolved Claude model and its requested alias can differ.
	claude := pair.pair.Participant(conversation.Primary)
	claude.Spec.Model = "sonnet"
	claude.Context = &execution.ClaudeContext{Model: "claude-sonnet-4-5", Used: 12, Limit: &limit}
	if body := get(); !strings.Contains(body, `"context":{"used":12,"limit":200000}`) || strings.Contains(body, "64000") {
		t.Fatal(body)
	}
}

func TestMobileConversationContextSignal(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	synctest.Test(t, func(t *testing.T) {
		fixture := newPairServiceFixture()
		stream := startStream(mobileStreamHandler(f, fixture, newDeviceSlots(mobileStreamsPerDevice)), token)
		synctest.Wait()
		fixture.publish(conversation.Event{Seq: 1, Type: conversation.EventAgentContext, Role: conversation.Primary, Data: map[string]any{"used": 64000}}, false)
		synctest.Wait()
		fixture.publish(conversation.Event{Seq: 2, Type: conversation.EventAgentCompact, Role: conversation.Primary}, true)
		awaitEnd(t, stream, time.Second)
		body := stream.result.Body.String()
		if !strings.Contains(body, "id: 1\nevent: conversation\ndata: {\"seq\":1}") || !strings.Contains(body, "id: 2\nevent: conversation\ndata: {\"seq\":2}") || strings.Contains(body, "64000") {
			t.Fatal(body)
		}
	})
}
