package conversation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/agents"
)

// Attachments of a conversation message. The client uploads
// each file (PUT /v1/sessions/{id}/files/{name}) and names it; V1 appends
// the block of their paths that `new` gives the agent, once, at
// acceptance, and stores that text as the payload's.

// newBlock is the block of `new` for these paths, byte for byte as
// server/internal/mattermost/message_shared.go AppendAttachmentReferences
// writes it (golden: the leading blank line and the final newline).
func newBlock(paths ...string) string {
	block := "\n\n[Attached files — read them to see the content]\n"
	for _, path := range paths {
		block += "- " + path + "\n"
	}
	return block
}

func (h *harness) sendFiles(key string, to Role, text string, files ...string) (Message, error) {
	h.t.Helper()
	return h.service.SendMessage(context.Background(), SendRequest{OwnerID: "owner", ConversationID: h.pair.ID, IdempotencyKey: key, To: to, Text: text,
		Attachments: files})
}

// writtenInput is one stdin write that carries a message: the raw bytes,
// the provider method (Claude: user) and the text as the provider decodes
// it.
type writtenInput struct {
	raw          []byte
	method, text string
}

// writtenInputs are the writes of every process that carry message id.
func (h *harness) writtenInputs(id string) []writtenInput {
	h.executions.mu.Lock()
	order := slices.Clone(h.executions.order)
	h.executions.mu.Unlock()
	var inputs []writtenInput
	for _, execution := range order {
		for _, raw := range h.executions.process(execution).inputs {
			var row struct {
				UUID    string `json:"uuid"`
				Message struct {
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"message"`
				Method string `json:"method"`
				Params struct {
					ClientUserMessageID string `json:"clientUserMessageId"`
					Input               []struct {
						Text string `json:"text"`
					} `json:"input"`
				} `json:"params"`
			}
			if json.Unmarshal(raw, &row) != nil {
				continue
			}
			switch {
			case row.UUID == id && len(row.Message.Content) == 1:
				inputs = append(inputs, writtenInput{raw: raw, method: "user", text: row.Message.Content[0].Text})
			case row.Params.ClientUserMessageID == id && len(row.Params.Input) == 1:
				inputs = append(inputs, writtenInput{raw: raw, method: row.Method, text: row.Params.Input[0].Text})
			}
		}
	}
	return inputs
}

// Scenarios 1 and 2: the agent gets the text and the block of `new` with
// every path, Claude and Codex alike, into a new turn and into the running
// one; a message of files only (no text) too. A name that needs escaping in
// both provider encodings arrives as it is.
func TestAttachmentsReachTheAgentAsTheBlockOfNew(t *testing.T) {
	quoted := `q"uote\ünï <&>.txt`
	for _, kind := range []string{agents.Claude, agents.Codex} {
		for _, c := range []struct {
			name, text string
			steer      bool
		}{{"start", "Look at these", false}, {"steer", "Look at these", true}, {"files only", "", false}} {
			t.Run(kind+" "+c.name, func(t *testing.T) {
				h := newSoloHarness(t, kind)
				method := map[string]string{agents.Claude: "user", agents.Codex: "turn/start"}[kind]
				if c.steer {
					h.holdTurns(Primary)
					h.runningTurn("busy", "busy")
					if kind == agents.Codex {
						method = "turn/steer"
					}
				}
				m, err := h.sendFiles("k1", Primary, c.text, "screen.png", quoted)
				if err != nil {
					t.Fatal(err)
				}
				want := c.text + newBlock("/workspace/attachments/screen.png", "/workspace/attachments/"+quoted)
				h.eventually("written", func() bool { return len(h.writtenInputs(m.ID)) == 1 })
				input := h.writtenInputs(m.ID)[0]
				if input.text != want || input.method != method {
					t.Fatalf("written %s %q, want %s %q", input.method, input.text, method, want)
				}
				files := []FileAttachment{{"screen.png", "/workspace/attachments/screen.png"}, {quoted, "/workspace/attachments/" + quoted}}
				if m.Text != want || !slices.Equal(m.Attachments, files) {
					t.Fatalf("answer = %q %+v", m.Text, m.Attachments)
				}
			})
		}
	}
}

// oldFingerprint is the original text-only fingerprint.
func oldFingerprint(to Role, delivery, text string) string {
	h := sha256.New()
	for _, value := range []string{string(to), delivery, text} {
		var size [8]byte
		for i, n := 0, len(value); i < 8; i, n = i+1, n>>8 {
			size[i] = byte(n)
		}
		h.Write(size[:])
		h.Write([]byte(value))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Scenario 3: without attachments (absent or empty) the agent's input and
// the fingerprint are today's, byte for byte.
func TestAMessageWithoutAttachmentsIsUnchanged(t *testing.T) {
	for _, files := range [][]string{nil, {}} {
		h := newSoloHarness(t, agents.Codex)
		m, err := h.sendFiles("k1", Primary, "hello", files...)
		if err != nil {
			t.Fatal(err)
		}
		h.eventually("written", func() bool { return len(h.writtenInputs(m.ID)) == 1 })
		if input := h.writtenInputs(m.ID)[0]; input.text != "hello" || m.Text != "hello" || m.Attachments != nil {
			t.Fatalf("written %q, answer %+v", input.text, m)
		}
		payload := h.payloadOf(m.ID)
		if payload.Fingerprint != oldFingerprint(Primary, DeliverySteer, "hello") || payload.Files != nil || payload.Text != "hello" {
			t.Fatalf("payload = %+v", payload)
		}
		if _, found := h.eventsOf(EventUserInput)[0].Data["attachments"]; found {
			t.Fatal("user.input without attachments names some")
		}
	}
}

// payloadOf is the stored payload of a message's current version.
func (h *harness) payloadOf(id string) MessagePayload {
	h.t.Helper()
	m := h.message(id)
	payload, err := h.repo.MessagePayload(context.Background(), h.pair.ID, id, m.PayloadRef)
	if err != nil {
		h.t.Fatal(err)
	}
	return payload
}

// Scenario 2 and 4: a message needs a text or a file; a name follows the
// upload's rule (spaces around it dropped; ".", "..", a path, a control
// character refused); at most ten files, repeats counted and kept. A
// refused request admits nothing.
func TestAttachmentNamesFollowTheUploadRule(t *testing.T) {
	h := newSoloHarness(t, agents.Claude)
	eleven := slices.Repeat([]string{"a.txt"}, 11)
	for name, request := range map[string]struct {
		text  string
		files []string
	}{
		"no text, no files": {"", nil}, "blank text, no files": {"  \n", nil},
		"dot": {"x", []string{"."}}, "dot dot": {"x", []string{"..", "ok"}}, "spaced dot dot": {"x", []string{" .. "}},
		"a path": {"x", []string{"dir/file"}}, "the parent": {"x", []string{"../secret"}}, "empty name": {"x", []string{""}},
		"blank name": {"x", []string{"   "}}, "control character": {"x", []string{"a\nb"}}, "too long": {"x", []string{strings.Repeat("n", 256)}},
		"eleven files": {"x", eleven},
	} {
		if _, err := h.sendFiles("k-"+name, Primary, request.text, request.files...); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	h.repo.mu.Lock()
	payloads := len(h.repo.payloads)
	h.repo.mu.Unlock()
	if len(h.stored().Inbox) != 0 || payloads != 0 || len(h.eventsOf(EventUserInput)) != 0 {
		t.Fatalf("a refused request admitted something: inbox %d, payloads %d", len(h.stored().Inbox), payloads)
	}
	ten := slices.Repeat([]string{" a.txt "}, 10)
	m, err := h.sendFiles("k-ten", Primary, "", ten...)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Attachments) != 10 || m.Attachments[9] != (FileAttachment{"a.txt", "/workspace/attachments/a.txt"}) ||
		m.Text != newBlock(slices.Repeat([]string{"/workspace/attachments/a.txt"}, 10)...) {
		t.Fatalf("ten repeated files = %q %+v", m.Text, m.Attachments)
	}
}

// Scenario 5: the key answers the message of the same request; another
// list, or the same list in another order, is another request. A text into
// which the user typed the block by hand is not a request with attachments.
func TestAttachmentsArePartOfTheFingerprint(t *testing.T) {
	h := newSoloHarness(t, agents.Codex)
	first, err := h.sendFiles("k1", Primary, "look", "a.txt", "b.txt")
	if err != nil {
		t.Fatal(err)
	}
	again, err := h.sendFiles("k1", Primary, "look", " a.txt", "b.txt ")
	if err != nil || again.ID != first.ID || again.Text != first.Text || !slices.Equal(again.Attachments, first.Attachments) {
		t.Fatalf("the same request = %+v %v", again, err)
	}
	for _, files := range [][]string{{"b.txt", "a.txt"}, {"a.txt"}, {"a.txt", "b.txt", "b.txt"}, nil} {
		if _, err := h.sendFiles("k1", Primary, "look", files...); !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatalf("%v: %v", files, err)
		}
	}
	byHand := "look" + newBlock("/workspace/attachments/a.txt", "/workspace/attachments/b.txt")
	if _, err := h.sendFiles("k1", Primary, byHand); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("the block typed by hand under the key: %v", err)
	}
	typed, err := h.sendFiles("k2", Primary, byHand)
	if err != nil {
		t.Fatal(err)
	}
	if typed.Text != first.Text || h.payloadOf(typed.ID).Fingerprint == h.payloadOf(first.ID).Fingerprint || typed.Attachments != nil {
		t.Fatalf("typed by hand: %+v", typed)
	}
}

// Scenario 6: the user's text keeps its limit of 100 000 characters, the
// block counts only in the live-input bound: a full text with files is
// accepted; a text that fits one live input without the block and not with
// it is 413.
func TestTheBlockCountsInTheLiveInputBound(t *testing.T) {
	for _, kind := range []string{agents.Claude, agents.Codex} {
		t.Run(kind, func(t *testing.T) {
			h := newSoloHarness(t, kind)
			full := strings.Repeat("a", maxUserInputChars)
			m, err := h.sendFiles("full", Primary, full, "a.txt", "b.txt")
			if err != nil || len([]rune(m.Text)) <= maxUserInputChars || m.Text != full+newBlock("/workspace/attachments/a.txt", "/workspace/attachments/b.txt") {
				t.Fatalf("a full text with files: %v, %d characters", err, len([]rune(m.Text)))
			}
			// \x01 is at its largest JSON escape: the text fills one live
			// input to under one escape of its bound.
			var base int
			h.onRunner(func(r *runner) { base = r.encodedSize(Primary, "", "") })
			escaped := strings.Repeat("\x01", (liveInputLimit-base)/6)
			h.onRunner(func(r *runner) {
				if r.encodedSize(Primary, "", escaped) > liveInputLimit {
					t.Fatalf("the text alone does not fit")
				}
			})
			if _, err := h.sendFiles("over", Primary, escaped, "a.txt"); !errors.Is(err, ErrMessageTooLarge) {
				t.Fatalf("with the block: %v", err)
			}
			if _, err := h.sendFiles("fits", Primary, escaped); err != nil {
				t.Fatalf("without the block: %v", err)
			}
		})
	}
}

// Scenario 7: V1 never reads the sandbox at admission: a file nobody
// uploaded, and a sandbox V1 cannot read, are accepted all the same.
func TestAdmissionDoesNotReadTheSandbox(t *testing.T) {
	h := newSoloHarness(t, agents.Claude)
	h.sandboxes.mu.Lock()
	h.sandboxes.getErr = errors.New("sandbox store unavailable")
	h.sandboxes.mu.Unlock()
	m, err := h.sendFiles("k1", Primary, "look", "never-uploaded.bin")
	if err != nil || m.Attachments[0].Path != "/workspace/attachments/never-uploaded.bin" {
		t.Fatalf("message = %+v %v", m, err)
	}
	h.eventually("written", func() bool { return len(h.writtenInputs(m.ID)) == 1 })
}

// Scenario 8 (owner, 2026-11-09): an edit changes the text only. The
// files of the current version stay and their block is added to the new
// text once; the answer, a read, a replay of the original key and
// message.edited show the same files. An edit whose payload was not
// stored leaves the confirmed version; one whose save failed is either
// version, whole. A message without files is edited as before.
func TestATextEditKeepsTheAttachments(t *testing.T) {
	h := newSoloHarness(t, agents.Codex)
	// The first message stays sending (its turn/start unanswered): the
	// messages after it wait accepted behind it.
	h.holdCodexStarts()
	busy, _ := h.send("busy", Primary, "busy")
	h.eventually("sending", func() bool { return h.message(busy.ID).State == MessageSending })
	m, err := h.sendFiles("k1", Primary, "first", "a.txt", "b b.png")
	if err != nil {
		t.Fatal(err)
	}
	files := []FileAttachment{{"a.txt", "/workspace/attachments/a.txt"}, {"b b.png", "/workspace/attachments/b b.png"}}
	block := newBlock(files[0].Path, files[1].Path)
	same := func(what string, got, want Message) {
		t.Helper()
		if got.Text != want.Text || !slices.Equal(got.Attachments, want.Attachments) || got.Revision != want.Revision {
			t.Fatalf("%s = %d %q %+v, want %d %q %+v", what, got.Revision, got.Text, got.Attachments, want.Revision, want.Text, want.Attachments)
		}
	}
	check := func(answer Message) {
		t.Helper()
		same("read", h.message(m.ID), answer)
		replay, err := h.sendFiles("k1", Primary, "first", "a.txt", "b b.png")
		if err != nil {
			t.Fatal(err)
		}
		same("replay of the original key", replay, answer)
	}
	check(m)
	edit := func(id, text string, revision int) (Message, error) {
		return h.service.EditMessage(context.Background(), EditRequest{OwnerID: "owner", ConversationID: h.pair.ID, MessageID: id, Text: text, ExpectedRevision: revision})
	}
	edited, err := edit(m.ID, "second", 1)
	if err != nil {
		t.Fatal(err)
	}
	if edited.Text != "second"+block || !slices.Equal(edited.Attachments, files) || edited.Revision != 2 {
		t.Fatalf("edit = %+v", edited)
	}
	check(edited)
	if p := h.payloadOf(m.ID); p.Text != edited.Text || !slices.Equal(p.Files, files) {
		t.Fatalf("payload = %+v", p)
	}
	event := h.eventsOf(EventMessageEdited)[0]
	if data, _ := json.Marshal(event.Data["attachments"]); event.Data["text"] != edited.Text ||
		string(data) != `[{"file":"a.txt","path":"/workspace/attachments/a.txt"},{"file":"b b.png","path":"/workspace/attachments/b b.png"}]` {
		t.Fatalf("message.edited = %v", event.Data)
	}
	// The new version's payload not stored: the confirmed version stays.
	h.fault(func(repo *memoryRepository, _ *fakeExecutions) { repo.failPayloads = 1 })
	if _, err := edit(m.ID, "lost", 2); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("edit whose payload was not stored: %v", err)
	}
	check(edited)
	// The conversation save failed: the edit's outcome is unknown (kept in
	// memory, stored by a later save). Either version is read whole.
	h.fault(func(repo *memoryRepository, _ *fakeExecutions) { repo.failReplaces = 1 })
	if _, err := edit(m.ID, "third", 2); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("edit whose save failed: %v", err)
	}
	third := Message{Revision: 3, Text: "third" + block, Attachments: files}
	if read := h.message(m.ID); read.Revision == 2 {
		same("read before a later save", read, edited)
	} else {
		same("read before a later save", read, third)
	}
	replay, err := h.sendFiles("k1", Primary, "first", "a.txt", "b b.png") // its save stores the edit
	if err != nil {
		t.Fatal(err)
	}
	same("replay after the failed save", replay, third)
	check(third)
	// The text stays required, files or not; the marker is never parsed.
	if _, err := edit(m.ID, " ", 3); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("an edit without text: %v", err)
	}
	// A message without files: edited as before, no block, no attachments.
	plain, err := h.send("k2", Primary, "plain")
	if err != nil {
		t.Fatal(err)
	}
	plainEdited, err := edit(plain.ID, "plain edited", 1)
	if err != nil || plainEdited.Text != "plain edited" || plainEdited.Attachments != nil || plainEdited.Revision != 2 {
		t.Fatalf("edit without files = %+v %v", plainEdited, err)
	}
	edits := h.eventsOf(EventMessageEdited)
	if _, found := edits[len(edits)-1].Data["attachments"]; found || edits[len(edits)-1].Data["text"] != "plain edited" {
		t.Fatalf("message.edited of a message without files = %v", edits[len(edits)-1].Data)
	}
	// The next process gets the current version, its block once.
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = nil })
	h.executions.end(h.executionOf(Primary), 1)
	// A steer that finds the turn ended is refused and written again as a
	// turn of its own (message.requeued): each write is the current version.
	h.eventually("delivered", func() bool {
		return h.message(m.ID).State == MessageDelivered && h.message(plain.ID).State == MessageDelivered
	})
	for _, input := range h.writtenInputs(m.ID) {
		if input.text != third.Text || strings.Count(input.text, "[Attached files") != 1 {
			t.Fatalf("written %q, want the current version %q", input.text, third.Text)
		}
	}
	for _, input := range h.writtenInputs(plain.ID) {
		if input.text != "plain edited" {
			t.Fatalf("written %q", input.text)
		}
	}
	for _, id := range []string{m.ID, plain.ID} {
		requeued := 0
		for _, e := range h.eventsOf(EventMessageRequeued) {
			if e.Data["message_id"] == id {
				requeued++
			}
		}
		if writes := len(h.writtenInputs(id)); writes != 1+requeued {
			t.Fatalf("%s written %d times, %d refused", id, writes, requeued)
		}
	}
}

// The request text is the user's new text: a client that sends back the
// message's text (with its block) gets it with the block added again; V1
// never strips a marker by heuristics.
func TestAnEditDoesNotParseTheBlock(t *testing.T) {
	h := newSoloHarness(t, agents.Codex)
	h.holdCodexStarts()
	busy, _ := h.send("busy", Primary, "busy")
	h.eventually("sending", func() bool { return h.message(busy.ID).State == MessageSending })
	m, err := h.sendFiles("k1", Primary, "look", "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	edited, err := h.service.EditMessage(context.Background(), EditRequest{OwnerID: "owner", ConversationID: h.pair.ID, MessageID: m.ID, Text: m.Text, ExpectedRevision: 1})
	if err != nil || edited.Text != m.Text+newBlock("/workspace/attachments/a.txt") || len(edited.Attachments) != 1 {
		t.Fatalf("edit = %+v %v", edited, err)
	}
}

// Scenario 9: a write repeated after a lost answer is the same bytes; a
// requeued message is written again with the same text and block.
func TestARetriedOrRequeuedMessageCarriesTheSameBlock(t *testing.T) {
	for _, kind := range []string{agents.Claude, agents.Codex} {
		t.Run(kind+" lost answer", func(t *testing.T) {
			h := newSoloHarness(t, kind)
			id := h.executionOf(Primary)
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.lostInputAcks = 1 })
			m, err := h.sendFiles("k1", Primary, "look", "a.txt")
			if err != nil {
				t.Fatal(err)
			}
			h.eventually("written", func() bool { return len(h.writtenInputs(m.ID)) == 1 })
			sent := storedEntry(h.stored(), m.ID).Send
			// The next Manager repeats the write with its sequence: the
			// runtime finds the earlier one; the repeat is the same write.
			h.restart()
			h.attached(Primary)
			for range 3 {
				h.tick(inputStallLimit / 4)
			}
			h.executions.mu.Lock()
			calls := h.executions.inputCalls[id]
			h.executions.mu.Unlock()
			inputs := h.writtenInputs(m.ID)
			again := storedEntry(h.stored(), m.ID)
			digest := sha256.Sum256(inputs[0].raw)
			if calls < 2 || len(inputs) != 1 || again.Send.InputSeq != sent.InputSeq || again.Send.Digest != sent.Digest || sent.Digest != hex.EncodeToString(digest[:]) ||
				inputs[0].text != "look"+newBlock("/workspace/attachments/a.txt") {
				t.Fatalf("repeat: %d calls, %d writes, %+v was %+v", calls, len(inputs), again.Send, sent)
			}
		})
		t.Run(kind+" requeued", func(t *testing.T) {
			h := newSoloHarness(t, kind)
			execution := h.executionOf(Primary)
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.closedInputs = map[string]bool{execution: true} })
			m, err := h.sendFiles("k1", Primary, "look", "a.txt")
			if err != nil {
				t.Fatal(err)
			}
			h.eventually("requeued", func() bool { return len(h.eventsOf(EventMessageRequeued)) == 1 })
			h.executions.end(execution, 1)
			h.eventually("delivered", func() bool { return h.message(m.ID).State == MessageDelivered })
			inputs := h.writtenInputs(m.ID)
			if len(inputs) != 1 || inputs[0].text != "look"+newBlock("/workspace/attachments/a.txt") || h.payloadOf(m.ID).Text != inputs[0].text {
				t.Fatalf("written %+v", inputs)
			}
		})
	}
}

// Scenario 10: the view and the events name the files and their paths,
// never their content.
func TestTheViewAndEventsNameTheFiles(t *testing.T) {
	h := newSoloHarness(t, agents.Claude)
	m, err := h.sendFiles("k1", Primary, "look", "a.txt", "b b.png")
	if err != nil {
		t.Fatal(err)
	}
	want := []FileAttachment{{"a.txt", "/workspace/attachments/a.txt"}, {"b b.png", "/workspace/attachments/b b.png"}}
	if got := h.message(m.ID); !slices.Equal(got.Attachments, want) || got.Text != m.Text {
		t.Fatalf("read = %+v", got)
	}
	encoded, _ := json.Marshal(h.message(m.ID))
	if !strings.Contains(string(encoded), `"attachments":[{"file":"a.txt","path":"/workspace/attachments/a.txt"},{"file":"b b.png","path":"/workspace/attachments/b b.png"}]`) {
		t.Fatalf("view = %s", encoded)
	}
	input := h.eventsOf(EventUserInput)[0]
	data, _ := json.Marshal(input.Data)
	if input.Data["text"] != m.Text || !strings.Contains(string(data), `"attachments":[{"file":"a.txt","path":"/workspace/attachments/a.txt"},{"file":"b b.png","path":"/workspace/attachments/b b.png"}]`) {
		t.Fatalf("user.input = %s", data)
	}
}

// "No text" is Go's white space (unicode.IsSpace), the set the OpenAPI
// pattern of the send body names: U+0085 alone needs a file, U+FEFF is a
// text.
func TestWhiteSpaceOnlyTextNeedsAFile(t *testing.T) {
	h := newSoloHarness(t, agents.Claude)
	if _, err := h.send("k1", Primary, "\u0085 \u3000"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("white space only: %v", err)
	}
	if _, err := h.sendFiles("k2", Primary, "\u0085", "a.txt"); err != nil {
		t.Fatalf("white space with a file: %v", err)
	}
	if _, err := h.send("k3", Primary, "\uFEFF"); err != nil {
		t.Fatalf("U+FEFF: %v", err)
	}
}

// SplitComposedText gives back the user's text of every composed text,
// a block the user wrote included, and refuses a text without exactly
// the block of its files.
func TestSplitComposedTextInvertsComposedText(t *testing.T) {
	one, two := attachmentFiles([]string{"a.png"}), attachmentFiles([]string{"a.png", "notes 2.txt"})
	texts := []string{"", "hello", "line\n\n", "Hello ø 👋", composedText("quoted", one), "ends with\n- " + one[0].Path + "\n"}
	for _, files := range [][]FileAttachment{nil, one, two} {
		for _, text := range texts {
			if got, ok := SplitComposedText(composedText(text, files), files); !ok || got != text {
				t.Fatalf("Split(compose(%q, %d files)) = %q, %v", text, len(files), got, ok)
			}
		}
	}
	reversed := []FileAttachment{two[1], two[0]}
	for _, tc := range []struct {
		text  string
		files []FileAttachment
	}{
		{"hello", one},                              // no block
		{composedText("hello", one), two},           // fewer files than named
		{composedText("hello", two), reversed},      // another order
		{composedText("hello", two) + " ", two},     // something after the block
		{composedText("hello", one)[1:] + "x", one}, // a block that is not last
	} {
		if got, ok := SplitComposedText(tc.text, tc.files); ok || got != tc.text {
			t.Fatalf("Split(%q) = %q, %v; want the text unchanged and false", tc.text, got, ok)
		}
	}
}
