//go:build integration

package mongodb

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestQuestionNumbersBelongToTheOwner(t *testing.T) {
	store := historyMongoStore(t)
	ctx := t.Context()
	for _, step := range []struct {
		owner string
		want  int64
	}{{"owner", 1}, {"owner", 2}, {"another-owner", 1}, {"owner", 3}} {
		if number, err := store.NextQuestionNumber(ctx, step.owner); err != nil || number != step.want {
			t.Fatalf("next number of %s = %d, %v, want %d", step.owner, number, err, step.want)
		}
	}
}

// A question reads back as it was stored, and goes with the messages of its
// conversation.
func TestQuestionsLeaveWithTheMessageSet(t *testing.T) {
	store := historyMongoStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	historyBase(t, store, now.Add(-time.Hour))
	ended, err := store.ConversationByID(ctx, "ended")
	if err != nil {
		t.Fatal(err)
	}
	ended.Revision++
	images := []conversation.QuestionImage{{Caption: "Overview", Type: "image/png", Width: 600, Height: 400, Size: 900, SHA256: strings.Repeat("a", 64)}}
	ended.Questions = []conversation.Question{{Number: 17, State: conversation.QuestionAnswered, AskedAt: now, ClosedAt: &now, Choice: 1, ChoiceLabel: "First", Images: images,
		QuestionForm: conversation.QuestionForm{Question: "Which one?", Options: []conversation.QuestionOption{{Label: "First", EffortHours: 1.5}}, BlocksTask: true}}}
	if replaced, err := store.ReplaceConversation(ctx, ended); err != nil || !replaced {
		t.Fatalf("replace = %v, %v", replaced, err)
	}
	read, err := store.ConversationByID(ctx, "ended")
	if err != nil || len(read.Questions) != 1 {
		t.Fatalf("read = %+v, %v", read.Questions, err)
	}
	if got := read.Questions[0]; !slices.Equal(got.Images, images) || got.Number != 17 || got.Question != "Which one?" || got.Options[0].EffortHours != 1.5 || !got.BlocksTask || !got.AskedAt.Equal(now) {
		t.Fatalf("question = %+v", got)
	}
	if err := store.removeMessageSet(ctx, "ended", ended.Revision, now); err != nil {
		t.Fatal(err)
	}
	if left, err := store.database.Collection(ConversationsCollection).CountDocuments(ctx, bson.M{"_id": "ended", "questions": bson.M{"$exists": true}}); err != nil || left != 0 {
		t.Fatalf("questions left = %d, %v", left, err)
	}
}

// The list needs what the Questions page shows and nothing of another
// owner: the room, its sandbox and whether the answer reached the agent.
func TestQuestionRoomsReadTheirSandboxesAndOutcomes(t *testing.T) {
	store := pairMongoStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	seedProviderSandbox(t, store, "asked", now)
	seedProviderSandbox(t, store, "merging", now)
	if _, err := store.database.Collection(SessionsCollection).UpdateOne(ctx, bson.M{"_id": "asked"},
		bson.M{"$set": bson.M{"repository_path": "team/api"}}); err != nil {
		t.Fatal(err)
	}
	pending := conversation.QuestionAction{ConversationID: "merging", Number: 7, ID: "answer-id", Kind: "answer", State: conversation.AnswerPending, Deadline: now.Add(time.Minute), Text: "One"}
	pending.Access.DeviceID = "phone"
	decision := conversation.QuestionAction{ConversationID: "merging", Number: 8, ID: "decision-id", Kind: "merge_decision", Decision: conversation.MergeClose, SHA: "head", TargetBranch: "main", State: conversation.DecisionChecking, Deadline: now.Add(-time.Second), StartedAt: now}
	for id, owner := range map[string]string{"room": "owner", "foreign": "other", "silent": "owner", "merging": "owner"} {
		room := conversation.Conversation{ID: id, SessionID: "asked", OwnerID: owner, IdempotencyKey: id, Fingerprint: strings.Repeat("f", 64),
			Status: conversation.StatusStopped, Revision: 1, CreatedAt: now, UpdatedAt: now, ActivityAt: now,
			Participants: []conversation.Participant{{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex"}}}}
		if id == "merging" {
			room.SessionID, room.Status = "merging", conversation.StatusActive
			room.Questions = []conversation.Question{{Number: pending.Number, State: conversation.QuestionOpen, AskedAt: now, Action: &pending}}
			room.MergeRequests = []conversation.MergeRequest{
				{Number: 8, Stage: conversation.MergeOpen, Since: now, IID: 13, SHA: "head", TargetBranch: "main", Action: &decision},
				{Number: 4, Stage: conversation.MergeChecks, Since: now}, {Number: 5, Stage: conversation.MergeMerged, MergeSHA: "merge", Since: now},
				{Number: 6, Project: "team/api", IID: 12, Stage: conversation.MergeOpen, Since: now, Title: "Retry once", SHA: "head", CanDecide: true,
					MergeForm: conversation.MergeForm{URL: "https://gitlab.example/12", Done: "Cards are retried."},
					Pipeline:  &conversation.MergePipeline{ID: 324, Status: "success", FinishedAt: &now}}}
		} else if id != "silent" {
			room.Questions = []conversation.Question{
				{Number: 1, State: conversation.QuestionAnswered, AskedAt: now, ClosedAt: &now, MessageID: "finished"},
				{Number: 2, State: conversation.QuestionAnswered, AskedAt: now, ClosedAt: &now, MessageID: "waiting"},
				{Number: 3, State: conversation.QuestionOpen, AskedAt: now, QuestionForm: conversation.QuestionForm{Question: "Which one?"}}}
			room.Inbox = []conversation.InboxEntry{{ID: "waiting", To: conversation.Primary, State: conversation.MessageAccepted, AcceptedAt: now}}
		}
		if inserted, err := store.InsertConversation(ctx, room); err != nil || !inserted {
			t.Fatalf("insert %s = %v, %v", id, inserted, err)
		}
	}
	if err := store.InsertMessageOutcome(ctx, conversation.Message{ConversationID: "room", ID: "finished", To: conversation.Primary,
		State: conversation.MessageFailed, PayloadRef: "ref", AcceptedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.InstallationID(ctx); err != nil {
		t.Fatal(err)
	}
	engine := conversation.NewService(store, nil, nil, nil)
	defer engine.Close()
	engine.SetQuestionStore(store)
	list, err := engine.Questions(ctx, "owner")
	if err != nil || len(list.Merges) != 1 || len(list.Open) != 1 || len(list.Closed) != 2 {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if card := list.Merges[0]; card.Number != 6 || card.ConversationID != "merging" || card.Question.Question != "Retry once" || card.Merge == nil ||
		card.Merge.SHA != "head" || card.Merge.Done != "Cards are retried." || card.Merge.Pipeline == nil || card.Merge.Pipeline.ID != 324 || !card.Merge.Pipeline.FinishedAt.Equal(now) {
		t.Fatalf("merge request = %+v", card)
	}
	// The sidebar counts only the cards the user has.
	sidebar, err := store.SessionConversations(ctx, "owner", []string{"merging"}, chatintegrations.ConversationLinks{})
	if err != nil || !slices.Equal(sidebar["merging"].OpenQuestions, []int64{6}) {
		t.Fatalf("sidebar = %+v, %v", sidebar, err)
	}
	if open := list.Open[0]; open.Question.Question != "Which one?" || open.ConversationID != "room" || open.SessionID != "asked" ||
		open.Repository != "team/api" || open.Sandbox == nil || open.Sandbox.Name == "" || open.Sandbox.Background == "" {
		t.Fatalf("open question = %+v", open)
	}
	if list.Closed[0].MessageState != conversation.MessageAccepted || list.Closed[1].MessageState != conversation.MessageFailed {
		t.Fatalf("message states = %q, %q", list.Closed[0].MessageState, list.Closed[1].MessageState)
	}
	t.Run("deferred answer", func(t *testing.T) {
		if len(list.Pending) != 2 || list.Pending[0].Action == nil || list.Pending[0].Action.ID != decision.ID || list.Pending[0].Action.CanUndo || list.Pending[0].Merge == nil || list.Pending[1].Action == nil || list.Pending[1].Action.ID != pending.ID || list.Pending[1].Action.Access.DeviceID != "" {
			t.Fatalf("pending cards = %+v", list.Pending)
		}
		room, err := store.ConversationByID(ctx, pending.ConversationID)
		if err != nil || len(room.Questions) != 1 || room.Questions[0].Action == nil || *room.Questions[0].Action != pending {
			t.Fatalf("read action: %+v %v", room.Questions, err)
		}
		if m := room.MergeRequests[0]; m.Action == nil || *m.Action != decision {
			t.Fatalf("stored decision: %+v", m.Action)
		}
		a := pending
		cmd := conversation.OperationCommand{ConversationID: room.ID, QuestionNumber: a.Number, OperationID: a.ID, IdempotencyKey: "key", Kind: "question_answer", Role: conversation.Primary, Fingerprint: strings.Repeat("f", 64), CreatedAt: now}
		if ok, err := store.InsertOperationCommand(ctx, cmd); err != nil || !ok {
			t.Fatal(ok, err)
		}
		other := cmd
		other.Kind, other.OperationID = "question_undo", "other"
		if ok, err := store.InsertOperationCommand(ctx, other); err != nil || ok {
			t.Fatal("competing key", ok, err)
		}
		read, err := store.CommandByKey(ctx, room.ID, "key")
		if err != nil || read.Operation == nil || *read.Operation != cmd {
			t.Fatal(read, err)
		}
		a.State, a.Access.DeviceID = conversation.AnswerCancelled, ""
		outcome := conversation.Operation{ConversationID: room.ID, ID: a.ID, Kind: cmd.Kind, Role: cmd.Role, State: conversation.OperationCompleted, RequestedAt: now, CompletedAt: &now, QuestionAction: &a}
		for range 2 {
			if err := store.InsertOperationOutcome(ctx, outcome); err != nil {
				t.Fatal(err)
			}
		}
		archived, err := store.OperationOutcome(ctx, room.ID, a.ID)
		if err != nil || !conversation.SameOperationOutcome(outcome, archived) {
			t.Fatal(archived, err)
		}
	})
}
