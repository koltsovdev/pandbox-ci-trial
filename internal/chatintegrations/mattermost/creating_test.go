package mattermost

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type createdRoomLinks struct {
	historyLinks
	accepted conversation.Conversation
}

func (s *createdRoomLinks) MattermostCreatedRooms(_ context.Context, owner string, binding conversation.MattermostBinding, channel string) ([]Link, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.accepted
	if p.ID == "" || p.OwnerID != owner || p.MattermostOrigin == nil || p.MattermostOrigin.MattermostBinding != binding ||
		channel != "" && p.MattermostOrigin.ChannelID != channel {
		return nil, nil
	}
	return []Link{{Instance: binding.Instance, ChannelID: p.MattermostOrigin.ChannelID, ConversationID: p.ID}}, nil
}

func (s *createdRoomLinks) InsertMattermostCreatedLink(_ context.Context, link Link, seq uint64, pos InputPosition) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.link != (Link{}) {
		return delivery.ErrLinkChanged
	}
	s.link, s.input = link, &pos
	s.cursor = delivery.Checkpoint{Generation: "created-generation", Seeded: true, Seq: seq}
	return nil
}

type acceptedCreationFixture struct {
	Conversations
	links        *createdRoomLinks
	calls        int
	retireErr    error
	acknowledged bool
}

func (s *acceptedCreationFixture) Create(ctx context.Context, request conversation.CreateRequest) (conversation.Conversation, error) {
	s.calls++
	s.links.mu.Lock()
	defer s.links.mu.Unlock()
	// The room was accepted but its caller never got the acknowledgement.
	s.links.accepted = conversation.Conversation{ID: "accepted-room", OwnerID: request.OwnerID, SessionID: "accepted-sandbox",
		Status: conversation.StatusActive, EventSeq: 9, MattermostOrigin: request.MattermostOrigin}
	if s.acknowledged {
		s.links.accepted.Status = conversation.StatusProvisioning
		return s.links.accepted.Clone(), nil
	}
	return conversation.Conversation{}, context.DeadlineExceeded
}

type waitingGitLabSandbox struct{}

func (waitingGitLabSandbox) Get(_ context.Context, _ string, id string) (session.Record, error) {
	return session.Record{ID: id, Status: session.StateProvisioning, Provisioning: &session.ProvisioningProjection{
		State: "retry_wait", ReasonCode: appRuntime.GitLabRateLimitedReason,
	}}, nil
}

func TestMattermostAttachesAcceptedRoomDuringGitLabCooldown(t *testing.T) {
	f, worker, room := newRoomSettingsFixture(t, false)
	f.seedRecent(t)
	links := &createdRoomLinks{}
	source := &acceptedCreationFixture{Conversations: f, links: links, acknowledged: true}
	worker.service.deps.Links = links
	worker.service.deps.Conversations = source
	worker.service.deps.Sandboxes = waitingGitLabSandbox{}
	openRoomWizard(t, worker, room)
	action := roomButton(t, worker, room, "Create 1")
	response, err := worker.service.Action(action)
	if err != nil || response.Update == nil || response.EphemeralText != "" {
		t.Fatalf("create action = %+v, %v", response, err)
	}
	f.applyActionUpdate(action.PostID, response.Update)
	room.mu.Lock()
	wizardClosed := room.wizard == nil
	room.mu.Unlock()
	worker.cancel()
	worker.tasks.Wait()
	if !wizardClosed || source.calls != 1 || links.link.ConversationID != links.accepted.ID || links.link.ChannelID != room.id {
		t.Fatalf("cooldown lost the accepted link: calls=%d link=%+v", source.calls, links.link)
	}
	if messages := strings.Join(f.messages(), "\n"); !strings.Contains(messages, "Waiting for GitLab rate limit to reset.") {
		t.Fatalf("GitLab wait was not shown: %s", messages)
	}
}

func TestMattermostReportsGitLabDeadlineFailureDuringCreate(t *testing.T) {
	f, worker, room := newRoomSettingsFixture(t, false)
	f.seedRecent(t)
	f.createError = &session.ProvisioningError{Session: session.Record{
		ID: "failed-project", Status: session.StateFailed,
		Provisioning: &session.ProvisioningProjection{ReasonCode: appRuntime.GitLabRateLimitExhaustedReason},
	}}
	openRoomWizard(t, worker, room)
	pressRoomButton(t, worker, room, "Create 1")
	messages := strings.Join(f.messages(), "\n")
	if !strings.Contains(messages, session.GitLabRateLimitFailureMessage) ||
		strings.Contains(messages, "could not confirm creation") || len(f.creates) != 1 ||
		room.wizard != nil || f.link.link != (Link{}) {
		t.Fatalf("failed GitLab creation did not close the wizard and show its reason: %s", messages)
	}
}

func (s *acceptedCreationFixture) Get(_ context.Context, owner, id string) (conversation.Conversation, error) {
	s.links.mu.Lock()
	defer s.links.mu.Unlock()
	if p := s.links.accepted; id == p.ID && owner == p.OwnerID {
		return p.Clone(), nil
	}
	return conversation.Conversation{}, conversation.ErrNotFound
}

func (s *acceptedCreationFixture) RetireMattermostOrigin(_ context.Context, owner, id string, expected conversation.MattermostOrigin) error {
	s.links.mu.Lock()
	defer s.links.mu.Unlock()
	p := &s.links.accepted
	if p.OwnerID != owner || p.ID != id || p.MattermostOrigin == nil || *p.MattermostOrigin != expected {
		return conversation.ErrConflict
	}
	if s.retireErr != nil {
		return s.retireErr
	}
	p.MattermostOrigin = nil
	return nil
}

func TestMattermostRecoversAcceptedCreateAfterRestart(t *testing.T) {
	for _, scenario := range []string{"discover", "new command", "rollback collision", "stopped", "binding changed"} {
		t.Run(scenario, func(t *testing.T) {
			f, worker, room := newRoomSettingsFixture(t, false)
			f.seedRecent(t)
			links := &createdRoomLinks{}
			source := &acceptedCreationFixture{Conversations: f, links: links}
			worker.service.deps.Links = links
			worker.service.deps.Conversations = source
			var invalidations [][2]string
			worker.service.deps.ConversationChanged = func(owner, sandbox string) {
				invalidations = append(invalidations, [2]string{owner, sandbox})
			}
			openRoomWizard(t, worker, room)
			pressRoomButton(t, worker, room, "Create 1")
			worker.cancel()
			worker.tasks.Wait()
			if source.calls != 1 || links.link != (Link{}) {
				t.Fatalf("unconfirmed Create made a channel link: calls=%d link=%+v", source.calls, links.link)
			}
			origin := links.accepted.MattermostOrigin
			if origin == nil || origin.Instance != worker.server || origin.BindingID != worker.scope.ID ||
				origin.UserID != "new-owner" || origin.ChannelID != room.id || origin.ReadPosition.PostID != "creation-boundary" {
				t.Fatalf("accepted room lost its verified origin: %+v", origin)
			}
			boundary := InputPosition(origin.ReadPosition)
			var want Link
			switch scenario {
			case "rollback collision":
				want = Link{Instance: worker.server, ChannelID: room.id, ConversationID: "relinked-during-rollback"}
				links.link = want
			case "stopped":
				links.accepted.Status = conversation.StatusStopped
			case "binding changed":
				links.accepted.MattermostOrigin.UserID = "previous-owner"
			default:
				want = Link{Instance: worker.server, ChannelID: room.id, ConversationID: "accepted-room"}
			}
			restarted := connectMembershipTestWorker(t, worker.service, worker.config.ServerURL)
			if scenario == "new command" {
				restarted.onPost(restarted.room(room.id), post{ID: "retry", ChannelID: room.id, UserID: "new-owner", Message: "new"})
			} else {
				restarted.discover()
			}
			if source.calls != 1 || links.link != want {
				t.Fatalf("restart did not preserve channel binding: Create calls=%d link=%+v want=%+v", source.calls, links.link, want)
			}
			if scenario == "rollback collision" {
				if links.accepted.MattermostOrigin != nil {
					t.Fatal("discovery did not retire the losing origin")
				}
				generation, err := links.MattermostLinkGeneration(t.Context(), want)
				if err != nil {
					t.Fatal(err)
				}
				if err := links.DeleteMattermostLink(t.Context(), want, generation); err != nil {
					t.Fatal(err)
				}
				restarted.discover()
				if _, err := restarted.link(t.Context(), restarted.room(room.id)); !errors.Is(err, ErrNoLink) {
					t.Fatalf("the loser attached after the winner was closed: %v", err)
				}
			}
			if want.ConversationID == links.accepted.ID {
				if len(invalidations) != 1 || invalidations[0] != [2]string{worker.owner, "accepted-sandbox"} {
					t.Fatalf("confirmed attachment did not invalidate its conversation list: %v", invalidations)
				}
				checkpoint, err := links.MattermostCheckpoint(t.Context(), want)
				if err != nil || !checkpoint.Seeded || checkpoint.Seq != origin.DeliveredSeq {
					t.Fatalf("checkpoint skipped progress made after acceptance: %+v, %v", checkpoint, err)
				}
				if position := waitInputPosition(t, &links.historyLinks, boundary.PostID); position != boundary {
					t.Fatalf("recovery moved the initial input boundary: %+v", position)
				}
			} else if len(invalidations) != 0 {
				t.Fatalf("attachment that did not occur invalidated a conversation list: %v", invalidations)
			}
		})
	}
}

func TestMattermostCloseFencesUnlinkUntilCompetingOriginRetires(t *testing.T) {
	f, worker, room := newRoomSettingsFixture(t, false)
	winner := Link{Instance: worker.server, ChannelID: room.id, ConversationID: "channel-winner"}
	loser := conversation.Conversation{ID: "accepted-orphan", OwnerID: worker.owner, Status: conversation.StatusActive,
		MattermostOrigin: &conversation.MattermostOrigin{MattermostBinding: worker.creationBinding(), ChannelID: room.id}}
	links := &createdRoomLinks{historyLinks: historyLinks{replayLinkStore: replayLinkStore{link: winner}}, accepted: loser}
	source := &acceptedCreationFixture{Conversations: f, links: links, retireErr: conversation.ErrUnconfirmed}
	worker.service.deps.Links, worker.service.deps.Conversations = links, source
	close := terminal.CloseOperation{ID: "close-winner", State: terminal.CloseKept}
	room.mu.Lock()
	room.beginCommand("", "existing-link")
	worker.presentClose(t.Context(), room, winner, close, false)
	room.mu.Unlock()
	if links.link != winner || links.accepted.MattermostOrigin == nil {
		t.Fatal("unconfirmed retirement allowed the winner to be unlinked")
	}

	worker.cancel()
	worker.tasks.Wait()
	restarted := connectMembershipTestWorker(t, worker.service, worker.config.ServerURL)
	source.retireErr = nil
	room = restarted.room(room.id)
	room.mu.Lock()
	room.beginCommand("", "existing-link")
	restarted.presentClose(t.Context(), room, winner, close, false)
	room.mu.Unlock()
	restarted.discover()
	if links.link != (Link{}) || links.accepted.ID != loser.ID || links.accepted.MattermostOrigin != nil {
		t.Fatalf("closed room = %+v, losing room = %+v", links.link, links.accepted)
	}
}

func TestMattermostInsertCollisionRetiresOnlyTheLosingOrigin(t *testing.T) {
	f, worker, room := newRoomSettingsFixture(t, false)
	winner := Link{Instance: worker.server, ChannelID: room.id, ConversationID: "channel-winner"}
	loser := conversation.Conversation{ID: "accepted-orphan", OwnerID: worker.owner, Status: conversation.StatusActive,
		MattermostOrigin: &conversation.MattermostOrigin{MattermostBinding: worker.creationBinding(), ChannelID: room.id}}
	links := &createdRoomLinks{historyLinks: historyLinks{replayLinkStore: replayLinkStore{link: winner}}, accepted: loser}
	worker.service.deps.Links = links
	worker.service.deps.Conversations = &acceptedCreationFixture{Conversations: f, links: links}
	room.mu.Lock()
	err := worker.attachCreatedRoom(t.Context(), room, links, loser)
	room.mu.Unlock()
	if !errors.Is(err, conversation.ErrMattermostAttachRefused) || links.link != winner || links.accepted.MattermostOrigin != nil {
		t.Fatalf("collision result = %v, link = %+v, origin = %+v", err, links.link, links.accepted.MattermostOrigin)
	}
}
