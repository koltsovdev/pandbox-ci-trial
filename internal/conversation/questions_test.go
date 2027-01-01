package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/session"
)

// questionBook is the question store of the tests.
type questionBook struct {
	repo *memoryRepository
	mu   sync.Mutex
	last map[string]int64
	err  error
	// branches are the remembered choices by repository.
	branches  map[mergeRepository]BranchChoice
	branchErr error
}

func (b *questionBook) NextQuestionNumber(_ context.Context, owner string) (int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return 0, b.err
	}
	b.last[owner]++
	return b.last[owner], nil
}

func (b *questionBook) QuestionRooms(_ context.Context, owner string) ([]QuestionRoom, error) {
	b.repo.mu.Lock()
	defer b.repo.mu.Unlock()
	var rooms []QuestionRoom
	for _, c := range b.repo.pairs {
		if c.OwnerID != owner || len(c.Questions)+len(c.MergeRequests) == 0 {
			continue
		}
		room := QuestionRoom{Conversation: c.Clone(), Repository: "team/" + c.SessionID, Outcomes: map[string]string{}}
		for _, question := range c.Questions {
			if outcome, found := b.repo.outcomes[c.ID+"/"+question.MessageID]; found {
				room.Outcomes[question.MessageID] = outcome.State
			}
		}
		rooms = append(rooms, room)
	}
	return rooms, nil
}

func (b *questionBook) RememberBranchChoice(_ context.Context, choice BranchChoice) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.branchErr != nil {
		return b.branchErr
	}
	repository := mergeRepository{choice.Host, choice.Project}
	if choice.DecidedAt.After(b.branches[repository].DecidedAt) {
		if b.branches == nil {
			b.branches = map[mergeRepository]BranchChoice{}
		}
		b.branches[repository] = choice
	}
	return nil
}

func (b *questionBook) BranchChoices(_ context.Context, owner string) ([]BranchChoice, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var choices []BranchChoice
	for _, choice := range b.branches {
		if choice.OwnerID == owner {
			choices = append(choices, choice)
		}
	}
	return choices, b.branchErr
}

func (b *questionBook) fail(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.err = err
}

// questionRooms opens rooms whose primary can put questions to the user.
type questionRooms struct{ *rooms }

func newQuestionRooms(t *testing.T) (questionRooms, *questionBook) {
	t.Helper()
	rs := newRooms(t)
	book := &questionBook{repo: rs.repo, last: map[string]int64{}}
	rs.questions = book
	rs.service.SetQuestionStore(book)
	return questionRooms{rs}, book
}

func (rs questionRooms) running(key string) *harness {
	rs.t.Helper()
	request := roomRequest("owner", key, false)
	request.AskQuestions = true
	room := rs.open(request)
	room.start()
	return room
}

// callQuestions makes the room's primary call a question tool and returns
// what the agent reads.
func (h *harness) callQuestions(requestID, kind string, arguments any) execution.PeerDecision {
	h.t.Helper()
	id := h.stored().View(Primary).ExecutionID
	h.pushQuestions(id, requestID, kind, arguments)
	return h.reply(id, requestID)
}

func (h *harness) pushQuestions(id, requestID, kind string, arguments any) {
	h.t.Helper()
	encoded := encodeArguments(h.t, map[string]any{"type": kind, "peer_request_id": requestID,
		"deadline_at": h.clock.Now().Add(30 * time.Second), "arguments": arguments})
	h.executions.push(id, "peer", string(encoded))
}

// ask creates a question that must be accepted.
func (h *harness) ask(requestID string) {
	h.t.Helper()
	if got := h.callQuestions(requestID, questionAskRequest, questionArguments(nil)); !got.OK {
		h.t.Fatalf("ask %s = %+v", requestID, got)
	}
}

func (h *harness) answer(key string, number int64, choice int, text string) (Message, error) {
	return h.service.AnswerQuestion(context.Background(), AnswerRequest{OwnerID: "owner", ConversationID: h.pair.ID,
		Number: number, Choice: choice, Text: text, IdempotencyKey: key})
}

// questionStates lists the stored questions as "number state".
func (h *harness) questionStates() []string {
	states := []string{}
	for _, question := range h.stored().Questions {
		states = append(states, fmt.Sprintf("%d %s", question.Number, question.State))
	}
	return states
}

func (h *harness) wantQuestions(want ...string) {
	h.t.Helper()
	if got := h.questionStates(); !slices.Equal(got, want) {
		h.t.Fatalf("questions = %v, want %v", got, want)
	}
}

// A question outlives its process and a Manager restart; its answer wakes
// the agent as an ordinary user message that makes sense alone.
func TestAnswerToAQuestionWakesTheAgent(t *testing.T) {
	rs, _ := newQuestionRooms(t)
	room := rs.running("room")
	got := room.callQuestions("q1", questionAskRequest, questionArguments(nil))
	if !got.OK || !strings.HasPrefix(got.Message, "Question #1 is open.") {
		t.Fatalf("ask = %+v", got)
	}
	asked := room.eventsOf(EventUserQuestion)
	if len(asked) != 1 || asked[0].Role != Primary {
		t.Fatalf("events = %+v", asked)
	}
	wire := asked[0].historyWire().Data
	options, _ := wire["options"].([]map[string]any)
	if wire["phase"] != "asked" || wire["blocks_task"] != true || wire["problem"] == nil || len(options) != 3 || options[1]["label"] != "Slow the answers down" {
		t.Fatalf("event on the wire = %+v", wire)
	}

	room.idleOut()
	rs.restart(nil)
	room.wantQuestions("1 open")
	message, err := room.answer("a1", 1, 2, " Start with new clients. ")
	if err != nil {
		t.Fatal(err)
	}
	room.deliveredCount(1)
	want := "Answer from the Questions page:\n#1 What should clients see when they hit the limit? → 2. Slow the answers down. Start with new clients."
	process := room.executions.process(room.stored().View(Primary).ExecutionID)
	if inputs := claudeInputs(t, process); !slices.ContainsFunc(inputs, func(text string) bool { return strings.Contains(text, want) }) {
		t.Fatalf("the agent read %q", inputs)
	}
	question := room.stored().Questions[0]
	if question.State != QuestionAnswered || question.Choice != 2 || question.ChoiceLabel != "Slow the answers down" ||
		question.Answer != "Start with new clients." || question.MessageID != message.ID || question.ClosedAt == nil {
		t.Fatalf("answered question = %+v", question)
	}
	// The document keeps the wording and the decision, the event the form.
	if question.Question == "" || question.Problem != "" || question.Options != nil {
		t.Fatalf("closed question keeps its form: %+v", question)
	}
	events := room.eventsOf(EventUserQuestion)
	closed := events[len(events)-1].historyWire().Data
	if len(events) != 2 || closed["phase"] != QuestionAnswered || closed["choice_label"] != "Slow the answers down" || closed["message_id"] != message.ID || closed["question"] != question.Question {
		t.Fatalf("closing event = %+v", closed)
	}
	if input := room.inputOf(message.ID).historyWire().Data; input["question_id"] == nil {
		t.Fatalf("the message does not name its question: %+v", input)
	}

	// The same key is the same answer; any other one comes too late.
	if again, err := room.answer("a1", 1, 2, "Start with new clients."); err != nil || again.ID != message.ID {
		t.Fatalf("repeated answer = %+v, %v", again, err)
	}
	if _, err := room.answer("a2", 1, 1, ""); !errors.Is(err, ErrQuestionClosed) {
		t.Fatalf("second answer = %v", err)
	}
	if got := room.callQuestions("late", questionCloseRequest, map[string]any{"id": 1, "reason": "Moot."}); got.Code != "question_answered" {
		t.Fatalf("withdrawal after the answer = %+v", got)
	}
	room.wantQuestions("1 answered")
}

func TestAnswerText(t *testing.T) {
	question := Question{Number: 17, QuestionForm: QuestionForm{Question: "Which one?"}}
	for _, tc := range []struct {
		choice      int
		label, text string
		want        string
	}{
		{1, "Show an error", "", "#17 Which one? → 1. Show an error"},
		{1, "Show an error.", "But softly.", "#17 Which one? → 1. Show an error. But softly."},
		{0, "", "Neither.", "#17 Which one? → Neither."},
	} {
		if got := answerText(question, tc.choice, tc.label, tc.text); got != "Answer from the Questions page:\n"+tc.want {
			t.Errorf("text = %q", got)
		}
	}
	question.Options = []QuestionOption{{Label: yesLabel}, {Label: noLabel}}
	if got := answerText(question, 2, noLabel, "Not this week."); got != "Answer from the Questions page:\n#17 Which one? → no. Not this week." {
		t.Errorf("yes/no text = %q", got)
	}
}

func TestQuestionLimitAndWithdrawal(t *testing.T) {
	rs, _ := newQuestionRooms(t)
	room := rs.running("room")
	if got := room.callQuestions("bad", questionAskRequest, map[string]any{}); got.OK || got.Code != "invalid_question" || !strings.Contains(got.Message, "question is required.") {
		t.Fatalf("empty call = %+v", got)
	}
	for i := 1; i <= openQuestionLimit; i++ {
		room.ask(fmt.Sprintf("q%d", i))
	}
	if got := room.callQuestions("q4", questionAskRequest, questionArguments(nil)); got.Code != "too_many_questions" || !strings.Contains(got.Message, "#1, #2, #3 are still open") {
		t.Fatalf("fourth question = %+v", got)
	}
	if got := room.callQuestions("c2", questionCloseRequest, map[string]any{"id": 2, "reason": "Answered in the chat."}); !got.OK {
		t.Fatalf("withdrawal = %+v", got)
	}
	events := room.eventsOf(EventUserQuestion)
	if data := events[len(events)-1].historyWire().Data; data["phase"] != QuestionWithdrawn || data["close_reason"] != "Answered in the chat." || data["choice"] != nil {
		t.Fatalf("withdrawal event = %+v", data)
	}
	room.wantQuestions("1 open", "3 open", "2 withdrawn")
	for requestID, code := range map[string]string{"c2-again": "question_closed", "c9": "unknown_question"} {
		number := map[string]int{"c2-again": 2, "c9": 9}[requestID]
		if got := room.callQuestions(requestID, questionCloseRequest, map[string]any{"id": number, "reason": "Moot."}); got.Code != code {
			t.Fatalf("%s = %+v", requestID, got)
		}
	}
	if _, err := room.answer("a2", 2, 1, ""); !errors.Is(err, ErrQuestionClosed) {
		t.Fatalf("answer to a withdrawn question = %v", err)
	}
	room.ask("q5")
	room.wantQuestions("1 open", "3 open", "2 withdrawn", "4 open")
}

// A call the new Manager reads again gets the stored answer and leaves one
// question.
func TestQuestionIsCreatedOnceAcrossManagerRestart(t *testing.T) {
	rs, book := newQuestionRooms(t)
	room := rs.running("room")
	id := room.stored().View(Primary).ExecutionID
	// A partial line keeps the cursor before the request.
	room.executions.push(id, "stdout", `{"type":"system",`)
	room.ask("q1")
	rs.restart(nil)
	room.eventually("answered again", func() bool {
		replied := 0
		for _, requestID := range room.executions.process(id).replied {
			if requestID == "q1" {
				replied++
			}
		}
		return replied >= 2
	})
	room.wantQuestions("1 open")
	if events := room.eventsOf(EventUserQuestion); len(events) != 1 || book.last["owner"] != 1 {
		t.Fatalf("events = %d, last number = %d", len(events), book.last["owner"])
	}
}

func TestAnswerTheChatDidNotAcceptLeavesTheQuestionOpen(t *testing.T) {
	rs, _ := newQuestionRooms(t)
	room := rs.running("room")
	room.ask("q1")
	for name, tc := range map[string]struct {
		number int64
		choice int
		text   string
		want   error
	}{
		"unknown question": {9, 1, "", ErrQuestionNotFound},
		"unknown option":   {1, 4, "", ErrInvalidInput},
		"nothing":          {1, 0, "  ", ErrInvalidInput},
		"long":             {1, 0, strings.Repeat("🌍", maxMessageChars+1), ErrAnswerTooLong},
	} {
		if _, err := room.answer(name, tc.number, tc.choice, tc.text); !errors.Is(err, tc.want) {
			t.Errorf("%s = %v", name, err)
		}
	}
	foreign := AnswerRequest{OwnerID: "stranger", ConversationID: room.pair.ID, Number: 1, Choice: 1, IdempotencyKey: "foreign"}
	if _, err := room.service.AnswerQuestion(context.Background(), foreign); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another owner = %v", err)
	}

	room.setRecovery(session.RecoveryRequired)
	room.executions.end(room.executionOf(Primary), 1)
	room.eventually("unavailable", func() bool { return room.storedParticipant(Primary).StateReason == reasonRecoveryRequired })
	if _, err := room.answer("a1", 1, 1, ""); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("answer to a sandbox that needs recovery = %v", err)
	}
	room.wantQuestions("1 open")
	if inputs := room.eventsOf(EventUserInput); len(inputs) != 0 {
		t.Fatalf("refused answers reached the chat: %+v", inputs)
	}
}

// Two answers at once: one is the decision, the other learns that it is late.
func TestOnlyOneOfTwoAnswersIsAccepted(t *testing.T) {
	rs, _ := newQuestionRooms(t)
	room := rs.running("room")
	room.ask("q1")
	results := make(chan error, 2)
	for i := range 2 {
		go func() {
			_, err := room.answer(fmt.Sprintf("a%d", i), 1, i+1, "")
			results <- err
		}()
	}
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, ErrQuestionClosed) {
		t.Fatalf("answers = %v, %v", first, second)
	}
	room.wantQuestions("1 answered")
	if inputs := room.eventsOf(EventUserInput); len(inputs) != 1 {
		t.Fatalf("messages = %d", len(inputs))
	}
}

func TestEndedConversationClosesItsQuestions(t *testing.T) {
	rs, _ := newQuestionRooms(t)
	room := rs.running("room")
	room.ask("q1")
	room.ask("q2")
	if _, err := room.answer("a1", 1, 1, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := room.service.Stop(context.Background(), "owner", room.pair.ID); err != nil {
		t.Fatal(err)
	}
	room.eventually("ended", func() bool { return room.stored().Status.Terminal() })
	room.wantQuestions("1 answered", "2 room_closed")
	events := room.eventsOf(EventUserQuestion)
	if data := events[len(events)-1].historyWire().Data; data["phase"] != QuestionRoomClosed || data["choice"] != nil {
		t.Fatalf("last event = %+v", data)
	}
	if _, err := room.answer("a2", 2, 1, ""); !errors.Is(err, ErrQuestionClosed) {
		t.Fatalf("answer after the end = %v", err)
	}
}

func TestClosedQuestionsAreBounded(t *testing.T) {
	rs, _ := newQuestionRooms(t)
	room := rs.running("room")
	room.ask("open")
	for i := 2; i <= closedQuestionLimit+3; i++ {
		room.ask(fmt.Sprintf("q%d", i))
		if got := room.callQuestions(fmt.Sprintf("c%d", i), questionCloseRequest, map[string]any{"id": i, "reason": "Moot."}); !got.OK {
			t.Fatalf("withdrawal %d = %+v", i, got)
		}
	}
	states := room.questionStates()
	if len(states) != closedQuestionLimit+1 || states[0] != "1 open" || states[1] != "4 withdrawn" || states[len(states)-1] != fmt.Sprintf("%d withdrawn", closedQuestionLimit+3) {
		t.Fatalf("kept questions = %v", states)
	}
}

// A room gets questions only at its create: the choice is part of the
// create's identity, and an adoption cannot name it.
func TestQuestionsAreChosenAtTheCreate(t *testing.T) {
	rs, book := newQuestionRooms(t)
	ctx := context.Background()
	request := roomRequest("owner", "key", false)
	off := request
	request.AskQuestions = true
	room := rs.open(request)
	if stored := room.stored(); !stored.AsksQuestions() || !stored.Configuration.AskQuestions {
		t.Fatalf("configuration = %+v", stored.Configuration)
	}
	if replay, err := rs.service.Create(ctx, request); err != nil || replay.ID != room.pair.ID {
		t.Fatalf("replay = %q, %v", replay.ID, err)
	}
	if _, err := rs.service.Create(ctx, off); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("the same key without questions = %v", err)
	}
	sandbox := adoptableSandbox()
	rs.sandboxes.existing = map[string]session.Record{sandbox.ID: sandbox}
	adopt := CreateRequest{OwnerID: "owner", IdempotencyKey: "adopt", SessionID: sandbox.ID, Primary: request.Primary, AskQuestions: true}
	if _, err := rs.service.Create(ctx, adopt); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("an adoption with questions = %v", err)
	}
	adopt.AskQuestions = false
	if stored := rs.open(adopt).stored(); stored.AsksQuestions() {
		t.Fatal("an adopted conversation got questions")
	}

	room.start()
	book.fail(errors.New("mongo timeout"))
	if got := room.callQuestions("q1", questionAskRequest, questionArguments(nil)); got.Code != "store_unavailable" {
		t.Fatalf("call without the store = %+v", got)
	}
	room.wantQuestions()
}

// The chat wizards do not offer questions, so two entries that differ only by
// them would look the same: one entry keeps the last choice.
func TestRecentConfigurationRemembersTheLastChoiceOfQuestions(t *testing.T) {
	rs, _ := newQuestionRooms(t)
	for i, ask := range []bool{false, true, false} {
		rs.clock.Add(time.Minute)
		request := roomRequest("owner", fmt.Sprintf("key-%d", i), false)
		request.AskQuestions = ask
		room := rs.open(request)
		room.eventually("configuration recorded", func() bool { return room.stored().ConfigurationRecorded })
		recent, err := rs.service.RecentConfigurations(context.Background(), "owner")
		if err != nil || len(recent) != 1 || recent[0].AskQuestions != ask || recent[0].ConversationID != room.pair.ID {
			t.Fatalf("after choice %v: %+v, %v", ask, recent, err)
		}
	}
}

// Without the option an agent starts exactly as in a Manager that has no
// questions: no tool, no rule, no variable.
func TestRoomWithoutQuestionsStartsAsBefore(t *testing.T) {
	peer := AgentSpec{Kind: agents.Claude, Model: catalogModel(agents.Claude), Effort: "high"}
	for name, change := range map[string]func(*CreateRequest){
		"claude":           func(*CreateRequest) {},
		"claude messenger": func(r *CreateRequest) { r.Messenger = true },
		"codex": func(r *CreateRequest) {
			r.Primary = AgentSpec{Kind: agents.Codex, Model: catalogModel(agents.Codex), Effort: "high"}
		},
		"pair": func(r *CreateRequest) {
			r.Primary, r.Peer = AgentSpec{Kind: agents.Codex, Model: catalogModel(agents.Codex), Effort: "high"}, &peer
		},
	} {
		t.Run(name, func(t *testing.T) {
			started := func(rs *rooms) string {
				t.Helper()
				request := roomRequest("owner", "room", false)
				change(&request)
				room := rs.open(request)
				room.start()
				var text strings.Builder
				for _, role := range room.stored().Roles() {
					a := room.stored().View(role)
					process := room.executions.process(a.ExecutionID)
					written := fmt.Sprintf("%q\n%q\n", process.record.Argv, process.inputs)
					for own, same := range map[string]string{process.record.PeerKey: "<key>", process.record.ID: "<process>", a.ConversationID: "<session>", room.pair.ID: "<room>", room.pair.SessionID: "<sandbox>"} {
						if own != "" {
							written = strings.ReplaceAll(written, own, same)
						}
					}
					text.WriteString(written)
				}
				return text.String()
			}
			asking, _ := newQuestionRooms(t)
			with, without := started(asking.rooms), started(newRooms(t))
			if with != without {
				t.Fatalf("a room without questions started with\n%s\nwant\n%s", with, without)
			}
			for _, trace := range []string{askUserTool, closeQuestionTool, questionToolsVariable, "Questions to the user"} {
				if strings.Contains(with, trace) {
					t.Fatalf("a room without questions knows %q:\n%s", trace, with)
				}
			}
		})
	}
}

// Only the first agent of an ordinary chat gets the tools, on a runtime that
// has them.
func TestWhoGetsTheQuestionTools(t *testing.T) {
	for _, kind := range []string{agents.Codex, agents.Claude} {
		t.Run(kind, func(t *testing.T) {
			executions := newFakeExecutions()
			s := NewService(nil, nil, executions, nil)
			defer s.cancel()
			s.SetQuestionStore(&questionBook{last: map[string]int64{}})
			start := func(change func(*Conversation)) (*Participant, processTools) {
				conv := Conversation{ID: "room", OwnerID: "owner", SessionID: "workspace", Status: StatusActive, Configuration: &Configuration{AskQuestions: true},
					Participants: []Participant{{Role: Primary, Spec: AgentSpec{Kind: kind}}, {Role: Peer, Spec: AgentSpec{Kind: kind}}}}
				if change != nil {
					change(&conv)
				}
				r := newRunner(s, conv)
				defer r.cancel()
				r.nextGeneration(Primary, "key", false)
				if r.questionTools(Peer) {
					t.Fatal("the second agent of a pair got the tools")
				}
				return r.conv.Participant(Primary), r.startTools(Primary)
			}
			solo := func(c *Conversation) { c.Participants = c.Participants[:1] }
			a, tools := start(solo)
			if tools != (processTools{Questions: true}) || !strings.Contains(startInstructions(a, nil, tools), askUserTool) {
				t.Fatalf("solo tools = %+v", tools)
			}
			// No other tool comes with them: an unset list of groups would
			// offer send_to_peer to an agent without a partner.
			environment := peerServerEnvironment(Primary, "key", false, tools)
			if groups, set := environment["PANDBOX_PEER_TOOLS"]; !set || groups != "" || !json.Valid([]byte(environment[questionToolsVariable])) {
				t.Fatalf("environment = %v", environment)
			}
			if _, tools := start(nil); !tools.Questions {
				t.Fatalf("first agent of a pair = %+v", tools)
			}
			if _, tools := start(func(c *Conversation) { solo(c); c.ServiceControlled = true }); tools.Questions {
				t.Fatal("a conversation of a service got the tools")
			}
			for name, configuration := range map[string]*Configuration{"off": {}, "adopted": nil} {
				if _, tools := start(func(c *Conversation) { solo(c); c.Configuration = configuration }); tools != (processTools{}) {
					t.Fatalf("%s: tools = %+v", name, tools)
				}
			}
			executions.without = map[string]bool{"workspace": true}
			if _, tools := start(solo); tools.Questions {
				t.Fatal("a runtime without the capability got the tools")
			}
		})
	}
}

// The page reads the questions of all rooms: those that block a task first,
// each group oldest first, and tells whether an answer reached its agent.
func TestQuestionListOfAllRooms(t *testing.T) {
	rs, _ := newQuestionRooms(t)
	first, second := rs.running("first"), rs.running("second")
	ask := func(room *harness, requestID string, blocks bool) {
		t.Helper()
		rs.clock.Add(time.Minute)
		if got := room.callQuestions(requestID, questionAskRequest, questionArguments(func(a map[string]any) { a["blocks_task"] = blocks })); !got.OK {
			t.Fatalf("ask = %+v", got)
		}
	}
	list := func() QuestionList {
		t.Helper()
		got, err := rs.service.Questions(context.Background(), "owner")
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := list(); len(got.Open) != 0 || got.Open == nil || got.Closed == nil {
		t.Fatalf("empty list = %+v", got)
	}
	ask(first, "q1", false)
	ask(second, "q2", true)
	ask(first, "q3", true)
	ask(second, "q4", false)
	numbers := func(views []QuestionView) (numbers []int64) {
		for _, view := range views {
			numbers = append(numbers, view.Number)
		}
		return numbers
	}
	got := list()
	if !slices.Equal(numbers(got.Open), []int64{2, 3, 1, 4}) {
		t.Fatalf("open = %v", numbers(got.Open))
	}
	if view := got.Open[0]; view.ConversationID != second.pair.ID || view.SessionID != second.pair.SessionID || view.Repository != "team/"+second.pair.SessionID ||
		len(view.Options) != 3 {
		t.Fatalf("view = %+v", view)
	}
	answered, err := first.answer("a3", 3, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	first.deliveredCount(1)
	first.eventually("outcome stored", func() bool {
		got := list()
		return len(got.Closed) == 1 && got.Closed[0].MessageID == answered.ID && got.Closed[0].MessageState == MessageDelivered
	})
	rs.clock.Add(time.Minute)
	if got := second.callQuestions("c4", questionCloseRequest, map[string]any{"id": 4, "reason": "Moot."}); !got.OK {
		t.Fatalf("withdrawal = %+v", got)
	}
	if got := list(); !slices.Equal(numbers(got.Closed), []int64{4, 3}) || got.Closed[0].State != QuestionWithdrawn {
		t.Fatalf("closed = %+v", got.Closed)
	}
	if other, err := rs.service.Questions(context.Background(), "stranger"); err != nil || len(other.Open) != 0 || len(other.Closed) != 0 {
		t.Fatalf("another owner = %+v, %v", other, err)
	}
}

// The list signal also refreshes the sidebar. Neither opening nor
// withdrawing a question should schedule another activity-only read.
func TestQuestionChangesNotifyTheSidebar(t *testing.T) {
	rs, _ := newQuestionRooms(t)
	room := rs.running("room")
	var mu sync.Mutex
	var changes, activity int
	count := func(counter *int) func(string, string) {
		return func(owner, sessionID string) {
			if owner == room.pair.OwnerID && sessionID == room.pair.SessionID {
				mu.Lock()
				*counter++
				mu.Unlock()
			}
		}
	}
	room.onRunner(func(r *runner) {
		r.service.conversationChanged = count(&changes)
		r.service.conversationActivity = count(&activity)
	})
	check := func(want int) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if changes != want || activity != 0 {
			t.Fatalf("list signals = %d, activity signals = %d, want %d and 0", changes, activity, want)
		}
	}
	room.clock.Add(time.Second)
	room.ask("q1")
	check(1)
	room.clock.Add(time.Second)
	if got := room.callQuestions("c1", questionCloseRequest, map[string]any{"id": 1, "reason": "Moot."}); !got.OK {
		t.Fatalf("withdrawal = %+v", got)
	}
	check(2)
}
