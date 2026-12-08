package conversation

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestMattermostCreateSavesOriginalOriginWithAcceptance(t *testing.T) {
	h := newBareHarness(t)
	h.fault(func(repo *memoryRepository, _ *fakeExecutions) {
		repo.lostInsertAcks = 1
	})
	request := h.createRequest("claude", "codex")
	origin := MattermostOrigin{
		MattermostBinding: MattermostBinding{Instance: "chat-server", BindingID: "verified-bot", UserID: "verified-user"},
		ChannelID:         "private-channel", DeliveredSeq: 99,
		ReadPosition: MattermostInputPosition{CreateAt: 10, PostID: "before-create", After: "before-create"},
	}
	request.MattermostOrigin = &origin
	want := origin
	want.DeliveredSeq = 0 // the accepted state precedes its first event
	p, err := h.service.Create(t.Context(), request)
	if err != nil || p.MattermostOrigin == nil || *p.MattermostOrigin != want {
		t.Fatalf("lost Insert acknowledgement = %+v, %v", p.MattermostOrigin, err)
	}
	stored, err := h.repo.ConversationByID(t.Context(), p.ID)
	if err != nil || stored.MattermostOrigin == nil || *stored.MattermostOrigin != want {
		t.Fatalf("accepted insert did not store its origin: %+v, %v", stored.MattermostOrigin, err)
	}

	newPosition := origin
	newPosition.ReadPosition = MattermostInputPosition{CreateAt: 20, PostID: "later", After: "later"}
	request.MattermostOrigin = &newPosition
	replay, err := h.service.Create(t.Context(), request)
	if err != nil || replay.ID != p.ID || replay.MattermostOrigin == nil || *replay.MattermostOrigin != want {
		t.Fatalf("same-key replay changed the seed: %q, %+v, %v", replay.ID, replay.MattermostOrigin, err)
	}
	newPosition.ChannelID = "another-channel"
	if _, err := h.service.Create(t.Context(), request); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("another channel reused the accepted create: %v", err)
	}
	public, err := json.Marshal(p)
	if err != nil || strings.Contains(string(public), want.ChannelID) || strings.Contains(string(public), want.UserID) {
		t.Fatalf("private Mattermost origin reached JSON: %s, %v", public, err)
	}
}

func TestMattermostRetirementSurvivesLostSaveAckAndRestart(t *testing.T) {
	h := newBareHarness(t)
	request := h.createRequest("claude", "codex")
	request.MattermostOrigin = &MattermostOrigin{
		MattermostBinding: MattermostBinding{Instance: "server", BindingID: "bot", UserID: "user"}, ChannelID: "channel",
		ReadPosition: MattermostInputPosition{CreateAt: 10, PostID: "before-create", After: "before-create"},
	}
	p, err := h.service.Create(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	h.pair = p
	origin := *p.MattermostOrigin
	wrong := origin
	wrong.ReadPosition.PostID = "different-boundary"
	if err := h.service.RetireMattermostOrigin(t.Context(), p.OwnerID, p.ID, wrong); !errors.Is(err, ErrConflict) {
		t.Fatalf("wrong origin returned %v", err)
	}
	h.fault(func(repo *memoryRepository, _ *fakeExecutions) {
		repo.failReplace = func(next Conversation) bool {
			if next.ID == p.ID && next.MattermostOrigin == nil {
				repo.lostAcks = 1
				repo.failReplace = nil
			}
			return false
		}
	})
	if err := h.service.RetireMattermostOrigin(t.Context(), p.OwnerID, p.ID, origin); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("lost retirement acknowledgement returned %v", err)
	}
	h.restart()
	if err := h.service.RetireMattermostOrigin(t.Context(), p.OwnerID, p.ID, origin); err != nil {
		t.Fatalf("repeated retirement: %v", err)
	}
	if stored := h.stored(); stored.MattermostOrigin != nil || stored.IdempotencyKey != request.IdempotencyKey || stored.SessionID != p.SessionID {
		t.Fatalf("retirement did not preserve the conversation and its key: %+v", stored)
	}
	if got, err := h.service.Create(t.Context(), request); !errors.Is(err, ErrMattermostAttachRefused) || got.ID != p.ID {
		t.Fatalf("retired origin could reuse its Create key: room=%q, error=%v", got.ID, err)
	}
}
