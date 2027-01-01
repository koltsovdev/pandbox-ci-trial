package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/gitlab"
	"github.com/koltsovdev/pandbox/internal/mergerequest"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// aboutFields are the fields a client reads, in the form it gets them.
type aboutFields struct {
	Text     string `json:"text"`
	Card     any    `json:"card"`
	Decision any    `json:"decision"`
	Update   any    `json:"update"`
}

// fieldsOf reads a message from the browser's history. The event stream
// serves the same event without the fields.
func fieldsOf(t *testing.T, event Event) aboutFields {
	t.Helper()
	stream, err := json.Marshal(event.Wire())
	if err != nil {
		t.Fatal(err)
	}
	var wire struct{ Data map[string]any }
	if err := json.Unmarshal(stream, &wire); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"card", "decision", "update", "about"} {
		if _, found := wire.Data[field]; found || strings.Contains(string(stream), `"`+field+`":`) {
			t.Fatalf("the event stream serves %s: %s", field, stream)
		}
	}
	history, err := json.Marshal(event.historyWire())
	if err != nil {
		t.Fatal(err)
	}
	var page struct{ Data aboutFields }
	if err := json.Unmarshal(history, &page); err != nil {
		t.Fatal(err)
	}
	if page.Data.Text != wire.Data["text"] {
		t.Fatalf("texts differ: %s, %s", stream, history)
	}
	return page.Data
}

func (h *harness) lastFields() aboutFields {
	h.t.Helper()
	inputs := h.eventsOf(EventUserInput)
	if len(inputs) == 0 {
		h.t.Fatal("no message")
	}
	return fieldsOf(h.t, inputs[len(inputs)-1])
}

// asExample renames merge request 12 of the fixture to number 4 of the example,
// whose link is shorter as well.
func asExample(t *testing.T, fields aboutFields) (renamed aboutFields) {
	t.Helper()
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	names := strings.NewReplacer(mergeLink(12), "https://gitlab.example/4", "!12", "!4", "api#12", "api#4", "/pull/12", "/pull/4", `"reference":12`, `"reference":4`)
	if err := json.Unmarshal([]byte(names.Replace(string(raw))), &renamed); err != nil {
		t.Fatal(err)
	}
	return renamed
}

func askedYesNo(t *testing.T) *harness {
	rs, _ := newQuestionRooms(t)
	room := rs.running("room")
	if got := room.callQuestions("q1", questionAskRequest, questionArguments(func(arguments map[string]any) {
		arguments["question"] = "Keep the CSV export?"
		options := arguments["options"].([]any)[:2]
		options[0].(map[string]any)["label"], options[1].(map[string]any)["label"] = yesLabel, noLabel
		arguments["options"] = options
	})); !got.OK {
		t.Fatalf("ask = %+v", got)
	}
	return room
}

func askedChoice(t *testing.T) *harness {
	rs, _ := newQuestionRooms(t)
	room := rs.running("room")
	room.ask("q1")
	return room
}

// Every place that writes a message about a card, against the example the
// clients are built on: the same text and the same fields.
func TestMessagesAboutCardsMatchTheExamples(t *testing.T) {
	raw, err := os.ReadFile("../mobileview/testdata/feed_answers.json")
	if err != nil {
		t.Fatal(err)
	}
	var examples struct {
		Items []struct {
			Data struct {
				ID string `json:"id"`
				aboutFields
			} `json:"data"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &examples); err != nil {
		t.Fatal(err)
	}

	answered := func(ask func(*testing.T) *harness, choice int, text string) func(*testing.T) *harness {
		return func(t *testing.T) *harness {
			room := ask(t)
			if _, err := room.answer("a1", 1, choice, text); err != nil {
				t.Fatal(err)
			}
			return room
		}
	}
	decided := func(action, text string) func(*testing.T) *harness {
		return func(t *testing.T) *harness {
			room := newMergeRooms(t).opened()
			if err := room.decide(action, "head", text); err != nil {
				t.Fatal(err)
			}
			return room
		}
	}
	// seen is an open card, then what the next read shows.
	seen := func(change func(*gitlab.MergeRequest)) func(*testing.T) *harness {
		return func(t *testing.T) *harness {
			rs := newMergeRooms(t)
			room := rs.opened()
			rs.gitlab.set(12, change)
			rs.read()
			return room
		}
	}
	merged := func(after func(mergeRooms, *harness)) func(*testing.T) *harness {
		return func(t *testing.T) *harness {
			rs := newMergeRooms(t)
			room := rs.opened()
			if err := room.decide(MergeKeepBranch, "head", ""); err != nil {
				t.Fatal(err)
			}
			after(rs, room)
			rs.read()
			return room
		}
	}
	pipelineAfter := func(status string, change func(*mergerequest.Pipeline)) func(*testing.T) *harness {
		return merged(func(rs mergeRooms, _ *harness) {
			pipeline := pipelineOf(status, time.Unix(1000, 0))
			change(&pipeline)
			rs.gitlab.fault(func() { rs.gitlab.pipelines["merge-of-head"] = pipeline })
		})
	}
	github := func(before func(*fakePullRequests)) func(*testing.T) *harness {
		return func(t *testing.T) *harness {
			rs, gh := bothMergeHosts(t)
			room := rs.running("room")
			room.askPullRequest(12, 1)
			before(gh)
			rs.read()
			return room
		}
	}
	unreadable := func(err error, reads int) func(*testing.T) *harness {
		return func(t *testing.T) *harness {
			rs := newMergeRooms(t)
			room := rs.opened()
			rs.gitlab.fault(func() { rs.gitlab.readErr = err })
			for range reads {
				rs.read()
			}
			return room
		}
	}

	writers := map[string]func(*testing.T) *harness{
		"choice":         answered(askedChoice, 2, ""),
		"choice-comment": answered(askedChoice, 2, " Start with new clients. "),
		"yes":            answered(askedYesNo, 1, ""),
		"no-comment":     answered(askedYesNo, 2, "Not this week."),
		"own":            answered(askedChoice, 0, "Ask the clients first."),
		"own-yes-no":     answered(askedYesNo, 0, "Only for admins."),
		"merge-delete":   decided(MergeDeleteBranch, "Thanks!"),
		"merge-keep":     decided(MergeKeepBranch, ""),
		"close":          decided(MergeClose, "Not needed."),
		"return":         decided(MergeReturn, "Check the tests."),
		"return-earlier-commit": func(t *testing.T) *harness {
			rs, room := deferredMerge(t)
			room.action(room.decisionRequest("A", MergeReturn), AnswerPending)
			rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.SHA = "new-head" })
			room.clock.Add(answerDelay)
			rs.read()
			return room
		},
		"merged": seen(func(m *gitlab.MergeRequest) { m.State = "merged" }),
		"merged-github": github(func(gh *fakePullRequests) {
			gh.set(12, func(m *mergerequest.MergeRequest) { m.State = "merged" })
		}),
		"closed": seen(func(m *gitlab.MergeRequest) { m.State = "closed" }),
		"pipeline-success": pipelineAfter("success", func(p *mergerequest.Pipeline) {
			p.OptionalFailedJobs = []string{"lint"}
		}),
		"pipeline-failed": pipelineAfter("failed", func(p *mergerequest.Pipeline) { p.FailedJobs = []string{"deploy:v1"} }),
		"no-pipeline":     merged(func(_ mergeRooms, room *harness) { room.clock.Add(pipelineWait) }),
		"failed-many": seen(func(m *gitlab.MergeRequest) {
			withPipeline("failed")(m)
			m.Pipeline.FailedJobs = []string{"unit 1", "unit 2", "unit 3", "unit 4", "unit 5", "unit 6", "unit 7", "unit 8"}
			m.Pipeline.OptionalFailedJobs, m.Pipeline.FailedJobsMore = []string{"lint", "docs"}, true
		}),
		"failed-github": github(func(gh *fakePullRequests) {
			gh.set(12, func(m *mergerequest.MergeRequest) {
				withPipeline("failed")(m)
				m.Pipeline.URL, m.Pipeline.FailedJobs = m.URL+"/checks", []string{"unit"}
			})
		}),
		"canceled":                  seen(withPipeline("canceled")),
		"draft":                     seen(func(m *gitlab.MergeRequest) { m.Draft = true }),
		"stopped-token-cannot-read": github(func(gh *fakePullRequests) { gh.denied = 12 }),
		"stopped-not-connected":     unreadable(gitlab.ErrAuthorizationRejected, 1),
		"stopped-not-found": func(t *testing.T) *harness {
			rs := newMergeRooms(t)
			room := rs.running("room")
			if got := room.callMerge("m1", 12); !got.OK {
				t.Fatalf("request_merge = %+v", got)
			}
			rs.read()
			return room
		},
		"stopped-read-failed": unreadable(errors.New("status 502"), mergeReadLimit),
		"stopped-decision-unknown": func(t *testing.T) *harness {
			rs, room := deferredMerge(t)
			room.action(room.decisionRequest("key", MergeKeepBranch), AnswerPending)
			rs.gitlab.fault(func() { rs.gitlab.changeErr = context.DeadlineExceeded })
			room.clock.Add(answerDelay)
			rs.read()
			room.waitDecision(DecisionChecking)
			rs.gitlab.fault(func() { rs.gitlab.readErr = gitlab.ErrAuthorizationRejected })
			room.clock.Add(decisionGrace)
			rs.read()
			return room
		},
	}
	if len(writers) != len(examples.Items) {
		t.Errorf("%d writers, %d examples", len(writers), len(examples.Items))
	}
	for _, item := range examples.Items {
		example := item.Data
		t.Run(example.ID, func(t *testing.T) {
			write := writers[example.ID]
			if write == nil {
				t.Fatal("nothing writes this example")
			}
			if got := asExample(t, write(t).lastFields()); !reflect.DeepEqual(got, example.aboutFields) {
				t.Errorf("message =\n%+v\nexample\n%+v", got, example.aboutFields)
			}
		})
	}
}

// A card somebody else finished reports an update, also while the owner's own
// decision on it waits.
func TestAnotherOutcomeIsNotTheOwnersDecision(t *testing.T) {
	rs, room := deferredMerge(t)
	room.action(room.decisionRequest("A", MergeKeepBranch), AnswerPending)
	rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.State = "closed" })
	rs.read()
	if got := room.lastFields(); got.Decision != nil || !reflect.DeepEqual(got.Update, map[string]any{"type": updateClosed}) {
		t.Fatalf("fields = %+v", got)
	}
}

// The chat can refuse the message of a decision whose outcome is unknown. The
// watch then ends on a later read, whose own reason would hide that the merge
// may have happened.
func TestUnknownDecisionIsToldByALaterRead(t *testing.T) {
	gone := func(g *fakeGitLab) {
		g.readErr = nil
		clear(g.requests)
	}
	for name, tc := range map[string]struct {
		then  func(*fakeGitLab)
		reads int
		text  string
	}{
		"not connected": {func(*fakeGitLab) {}, 1, "is not connected to Pandbox"},
		"not found":     {gone, 1, "Pandbox cannot read it"},
		"read failed":   {func(g *fakeGitLab) { g.readErr = errors.New("status 502") }, mergeReadLimit, "failed attempts to read it"},
	} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, restart %t", name, restart), func(t *testing.T) {
				rs, room := lostDecision(t)
				if restart {
					rs.restart(nil)
				}
				rs.gitlab.fault(func() { tc.then(rs.gitlab) })
				for range tc.reads {
					rs.read()
				}
				got := room.lastFields()
				if update, _ := got.Update.(map[string]any); len(room.texts()) != 1 || got.Decision != nil || update["reason_code"] != stoppedDecisionUnknown || !strings.Contains(got.Text, tc.text) {
					t.Fatalf("messages = %q, fields = %+v", room.texts(), got)
				}
				room.wantMerges()
			})
		}
	}

	// Seen open again, the card showed the failed decision to the owner.
	rs, room := lostDecision(t)
	rs.gitlab.fault(func() { rs.gitlab.readErr = nil })
	rs.read()
	room.wantMerges("1 open")
	rs.gitlab.fault(func() { gone(rs.gitlab) })
	rs.read()
	if update, _ := room.lastFields().Update.(map[string]any); update["reason_code"] != stoppedNotFound {
		t.Fatalf("update = %+v", update)
	}
}

// lostDecision is a card whose merge was sent before the access was lost. The
// chat did not take the message about it.
func lostDecision(t *testing.T) (mergeRooms, *harness) {
	t.Helper()
	rs, room := deferredMerge(t)
	in := room.decisionRequest("key", MergeKeepBranch)
	room.action(in, AnswerPending)
	rs.gitlab.fault(func() { rs.gitlab.changeErr = context.DeadlineExceeded })
	room.clock.Add(answerDelay)
	rs.read()
	room.waitDecision(DecisionChecking)
	rs.gitlab.fault(func() { rs.gitlab.readErr = gitlab.ErrAuthorizationRejected })
	room.fault(func(repo *memoryRepository, _ *fakeExecutions) { repo.failPayloads = 1 })
	room.clock.Add(decisionGrace)
	rs.read()
	if a := room.action(in, AnswerFailed); a.ReasonCode != "outcome_unconfirmed" || len(room.texts()) != 0 {
		t.Fatalf("action = %+v, messages = %q", a, room.texts())
	}
	return rs, room
}

// A return without Undo can carry a comment about a commit the page still
// showed. The agent reads what it read before.
func TestReturnAboutAnEarlierCommit(t *testing.T) {
	for sha, earlier := range map[string]bool{"head": false, "before-head": true, "": false} {
		room := newMergeRooms(t).opened()
		if err := room.decide(MergeReturn, sha, "Check the tests."); err != nil {
			t.Fatal(err)
		}
		if got := room.eventsOf(EventUserInput)[0].About.Decision; got.Type != decisionReturn || got.EarlierCommit != earlier {
			t.Errorf("return about %q = %+v", sha, got)
		}
		room.wantTexts(fromPage + "returned to you: Check the tests.\nIt is still open. After the changes call request_merge again.")
	}
}

// The message is stored before the save that admits it. What a repeat admits
// says the same, whatever became of the card meanwhile.
func TestRepeatedMessageKeepsItsFields(t *testing.T) {
	rs := newMergeRooms(t)
	room := rs.opened()
	room.fault(func(m *memoryRepository, _ *fakeExecutions) {
		m.failReplace = func(c Conversation) bool { return len(c.Inbox) != 0 }
	})
	if err := room.decide(MergeReturn, "head", "Check the tests."); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("unconfirmed return = %v", err)
	}
	if inputs := room.eventsOf(EventUserInput); len(inputs) != 0 {
		t.Fatal("published before its save")
	}
	stored, err := room.repo.CommandByKey(t.Context(), room.pair.ID, "key-"+MergeReturn)
	if err != nil || stored.Payload == nil || stored.Payload.About == nil {
		t.Fatalf("stored message = %+v, %v", stored, err)
	}
	// The Manager ends before the save: only the stored message is left.
	rs.restart(func() { room.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil }) })
	room.wantMerges("1 open")
	rs.gitlab.set(12, func(m *gitlab.MergeRequest) { m.Title = "Retry twice" })
	rs.read()
	if err := room.decide(MergeReturn, "head", "Check the tests."); err != nil {
		t.Fatal(err)
	}
	inputs := room.eventsOf(EventUserInput)
	if len(inputs) != 1 || !reflect.DeepEqual(inputs[0].About, stored.Payload.About) || inputs[0].About.Card.Text != "Retry once" {
		t.Fatalf("messages after the repeat = %+v", inputs)
	}
}

func TestEditedAnswerHasNoFields(t *testing.T) {
	rs, _ := newQuestionRooms(t)
	request := roomRequest("owner", "room", false)
	request.AskQuestions = true
	request.Primary = AgentSpec{Kind: "codex", Model: catalogModel("codex"), Effort: "high"}
	room := rs.open(request)
	room.start()
	room.ask("q1")
	// The answer waits behind a message the agent has not taken.
	room.holdCodexStarts()
	first, err := room.send("k1", Primary, "first")
	if err != nil {
		t.Fatal(err)
	}
	room.eventually("sending", func() bool { return room.message(first.ID).State == MessageSending })
	message, err := room.answer("a1", 1, 2, "")
	if err != nil || message.State != MessageAccepted {
		t.Fatalf("answer = %+v, %v", message, err)
	}
	if _, err := room.service.EditMessage(t.Context(), EditRequest{OwnerID: "owner", ConversationID: room.pair.ID, MessageID: message.ID,
		Text: "Neither.", ExpectedRevision: 1}); err != nil {
		t.Fatal(err)
	}
	edited := room.eventsOf(EventMessageEdited)
	if len(edited) != 1 || edited[0].About != nil {
		t.Fatalf("edit = %+v", edited)
	}
	if got := fieldsOf(t, edited[0]); got != (aboutFields{Text: "Neither."}) {
		t.Fatalf("fields of the edit = %+v", got)
	}
	inbox := room.stored().Inbox
	if payload, err := room.repo.MessagePayload(t.Context(), room.pair.ID, message.ID, inbox[len(inbox)-1].PayloadRef); err != nil || payload.Text != "Neither." || payload.About != nil {
		t.Fatalf("edited message = %+v, %v", payload, err)
	}
}

// Its comment is stored whole beside the text, so the message takes twice the
// room. It stays far from every limit, also in the characters that take most.
func TestLongestAnswerIsStoredWhole(t *testing.T) {
	for name, letter := range map[string]string{"two bytes": "é", "emoji": "🌍", "escaped": "<"} {
		t.Run(name, func(t *testing.T) {
			room := askedChoice(t)
			text := strings.Repeat(letter, maxMessageChars)
			message, err := room.answer("long", 1, 2, text)
			if err != nil {
				t.Fatal(err)
			}
			event := room.inputOf(message.ID)
			if event.About.Decision.Comment != text {
				t.Fatal("the comment was cut")
			}
			payload, err := room.repo.CommandByKey(t.Context(), room.pair.ID, "long")
			if err != nil {
				t.Fatal(err)
			}
			raw, err := bson.Marshal(payload.Payload)
			if size := eventSize(event); err != nil || size > eventLargeTextLimit || size > room.service.outboxLimit/2 || len(raw) > eventLargeTextLimit {
				t.Fatalf("event of %d bytes, payload of %d, outbox %d: %v", size, len(raw), room.service.outboxLimit, err)
			}
			if page, err := json.Marshal(event.historyWire()); err != nil || len(page) > historyPageBytes/4 {
				t.Fatalf("%d bytes in the history: %v", len(page), err)
			}
		})
	}
}

func TestCardTextAndLinksAreBounded(t *testing.T) {
	question := Question{QuestionForm: QuestionForm{Question: strings.Repeat("🌍", questionLineLimit)}}
	card := question.aboutAnswer(0, "", "Neither.").Card
	if card.Text != strings.Repeat("🌍", messageCardTextBytes/4) || !card.Truncated {
		t.Fatalf("card = %+v", card)
	}
	for link, want := range map[string]string{
		"https://gitlab.example/a%2Fb/4":                 "https://gitlab.example/a%2Fb/4",
		"https://user:secret@gitlab.example/p?token=1#x": "https://gitlab.example/p",
		"http://gitlab.example/p":                        "",
		"javascript:alert(1)":                            "",
		"":                                               "",
	} {
		if got := PublicLink(link); got != want {
			t.Errorf("link %q = %q", link, got)
		}
	}
}
