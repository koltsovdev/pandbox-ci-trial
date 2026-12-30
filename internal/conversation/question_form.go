package conversation

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/session"
)

// The question an agent puts to the user: its fields, their limits, what
// the agent is told about them and the check of its arguments. The tools
// reach the process with its start (peerServerEnvironment), so all of it
// changes here and applies from the next process.
const (
	askUserTool       = "ask_user"
	closeQuestionTool = "close_question"
	requestMergeTool  = "request_merge"

	// questionToolsVariable carries the tool definitions as JSON.
	questionToolsVariable = "PANDBOX_QUESTION_TOOLS"

	questionLineLimit    = 200
	questionContextLimit = 600
	questionProblemLimit = 800
	optionLabelLimit     = 120
	optionTextLimit      = 300
	questionReasonLimit  = 400
	questionDetailsLimit = 6000
	maxQuestionImages    = 10
	imageCaptionLimit    = 120
	closeReasonLimit     = 400
	mergeLinkLimit       = 500
	mergeTextLimit       = 600
	minQuestionOptions   = 2
	maxQuestionOptions   = 5
	maxEffortHours       = 1000
	maxQuestionNumber    = 1 << 40

	// A question is stored in the conversation document, which every save
	// writes whole: its form and its answer are bounded together.
	questionFormBytes   = 12 << 10
	questionAnswerBytes = 4 << 10

	// formProblemLimit bounds the problems one refusal names.
	formProblemLimit = 8

	// Two options are a yes/no question: the page answers it with a swipe,
	// so its labels are fixed.
	yesLabel = "yes"
	noLabel  = "no"
)

// questionInstructions tell the primary when to ask and how to write. Both
// providers use the same text.
const questionInstructions = `Questions to the user:
- Use ask_user only for what the user decides: product behavior, money, access, anything irreversible. Decide reversible things yourself and mention them in your report.
- One call, one decision. Write for a CEO who remembers nothing about this task and will not open anything: no jargon, abbreviations or internal numbers. Use the user's language.
- When asking for design approval, attach the images to the question instead of sending them in the chat.
- The call returns at once and the answer arrives later as a user message. Do not wait, poll or repeat the question in the chat. Do work that does not depend on the answer, or end your turn.
- If another agent gave you the task, ask that agent instead.
- If the question is no longer needed or the user answered it in the chat, call close_question.
`

// mergeInstructions follow questionInstructions when the agent has
// request_merge.
const mergeInstructions = `- When a merge request or pull request is ready for the user, call request_merge instead of asking in the chat or with ask_user.
- Do not merge it yourself and do not poll its checks. Pandbox reports both.
- After failed checks or a return, fix it, push and call request_merge again.
`

// QuestionOption is one offered decision.
type QuestionOption struct {
	Label string `bson:"label" json:"label"`
	Pros  string `bson:"pros" json:"pros"`
	Cons  string `bson:"cons" json:"cons"`
	// EffortHours is a rough estimate; 0 means no work.
	EffortHours float64 `bson:"effort_hours" json:"effort_hours"`
}

// QuestionForm is what the agent fills in. Recommended is the number of an
// option, starting at 1.
type QuestionForm struct {
	Question    string           `bson:"question" json:"question"`
	Context     string           `bson:"context,omitempty" json:"context,omitempty"`
	Problem     string           `bson:"problem,omitempty" json:"problem,omitempty"`
	Options     []QuestionOption `bson:"options,omitempty" json:"options,omitempty"`
	Recommended int              `bson:"recommended,omitempty" json:"recommended,omitempty"`
	Reason      string           `bson:"reason,omitempty" json:"reason,omitempty"`
	BlocksTask  bool             `bson:"blocks_task" json:"blocks_task"`
	Details     string           `bson:"details,omitempty" json:"details,omitempty"`
}

// yesNo tells a question that is answered yes or no from a choice.
func (f QuestionForm) yesNo() bool { return len(f.Options) == 2 }

// The JSON of the tools as the MCP server shows them, without and with
// request_merge.
var questionToolDefinitions, mergeToolDefinitions = toolDefinitions(false), toolDefinitions(true)

func toolDefinitions(merges bool) string {
	text := func(limit int, description string) map[string]any {
		return map[string]any{"type": "string", "minLength": 1, "maxLength": limit, "description": description}
	}
	object := func(properties map[string]any, required ...string) map[string]any {
		return map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
	}
	option := object(map[string]any{
		"label":        text(optionLabelLimit, "What will be done and who does it; exactly yes or no in a yes/no question."),
		"pros":         text(optionTextLimit, "What is good about it, in one sentence."),
		"cons":         text(optionTextLimit, "What is bad about it, in one sentence."),
		"effort_hours": map[string]any{"type": "number", "minimum": 0, "maximum": maxEffortHours, "description": "Very rough hours of work for an ordinary developer; 0 means no work."},
	}, "label", "pros", "cons", "effort_hours")
	tools := []map[string]any{
		{
			"name": askUserTool,
			"description": "Put one decision to the user as a card with options. Returns the question's number at once; the answer arrives later as a user message. " +
				"All fields except details and images are required.",
			"inputSchema": object(map[string]any{
				"question": text(questionLineLimit, "The decision to make, in one sentence."),
				"context":  text(questionContextLimit, "1-2 sentences: what is going on and why, for someone who remembers nothing."),
				"problem":  text(questionProblemLimit, "What has to be decided, why, and what happens without a decision."),
				"options": map[string]any{"type": "array", "minItems": minQuestionOptions, "maxItems": maxQuestionOptions, "items": option,
					"description": "3-5 different decisions, or exactly 2 for a yes/no question: the first with the label `yes`, the second with the label `no`, exactly these lowercase words whatever language the user writes in. Pros, cons and hours are required in both cases."},
				"recommended": map[string]any{"type": "integer", "minimum": 1, "maximum": maxQuestionOptions, "description": "The number of the option you recommend, starting at 1."},
				"reason":      text(questionReasonLimit, "Why you recommend it."),
				"blocks_task": map[string]any{"type": "boolean", "description": "true if the task cannot be finished without the decision."},
				"details":     text(questionDetailsLimit, "Optional Markdown, for example a table. Shown collapsed."),
				"images": map[string]any{"type": "array", "minItems": 1, "maxItems": maxQuestionImages,
					"description": fmt.Sprintf("PNG, JPEG, GIF or WebP. Up to %d MiB each and %d MiB total. Captions count toward the %d KiB question limit.",
						session.MaxUploadBytes>>20, questionImagesBytes>>20, questionFormBytes>>10),
					"items": object(map[string]any{
						"path":    text(session.MaxWorkspaceFilePathBytes, "A file path relative to /workspace, for example repo/mockup.png."),
						"caption": text(imageCaptionLimit, "What this image shows."),
					}, "path", "caption")},
			}, "question", "context", "problem", "options", "recommended", "reason", "blocks_task"),
		},
		{
			"name":        closeQuestionTool,
			"description": "Withdraw your open question: it is no longer needed, or the user answered it in the chat.",
			"inputSchema": object(map[string]any{
				"id":     map[string]any{"type": "integer", "minimum": 1, "description": "The number ask_user returned."},
				"reason": text(closeReasonLimit, "Why the question is closed, in one sentence for the user."),
			}, "id", "reason"),
		},
	}
	if merges {
		tools = append(tools, map[string]any{
			"name": requestMergeTool,
			"description": "Ask the user to accept one GitLab merge request or GitHub pull request. Once its checks have passed, Pandbox shows them a card to merge it, close it or return it to you. " +
				"Returns its number at once; the outcome arrives as a message, and after a merge so does the result of checks on the merged commit. Withdraw it with " + closeQuestionTool + ".",
			"inputSchema": object(map[string]any{
				"url":       text(mergeLinkLimit, "The link to the merge request on the connected GitLab or pull request on github.com."),
				"done":      text(mergeTextLimit, "What changes for the user, in 1-3 sentences, without jargon."),
				"checked":   text(mergeTextLimit, "How it was tested, and what was not."),
				"attention": text(mergeTextLimit, "What to look at or what can go wrong; say so if there is nothing."),
			}, "url", "done", "checked", "attention"),
		})
	}
	encoded, err := json.Marshal(tools)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

// formReader reads the arguments of a tool call and collects every problem
// by the name of its field, so one refusal is enough to correct the call.
type formReader struct{ problems []string }

func (f *formReader) problem(field, format string, args ...any) {
	f.problems = append(f.problems, field+" "+fmt.Sprintf(format, args...)+".")
}

// refusal is the text for the agent, empty when the form is valid.
func (f *formReader) refusal() string {
	if extra := len(f.problems) - formProblemLimit; extra > 0 {
		return strings.Join(f.problems[:formProblemLimit], " ") + fmt.Sprintf(" And %d more.", extra)
	}
	return strings.Join(f.problems, " ")
}

// object reads one JSON object with only the known fields. path names it,
// empty for the arguments themselves.
func (f *formReader) object(raw json.RawMessage, path string, known ...string) formObject {
	object := formObject{reader: f, path: path}
	if json.Unmarshal(raw, &object.fields) != nil || object.fields == nil {
		name := path
		if name == "" {
			name = "arguments"
		}
		f.problem(name, "must be an object")
		object.invalid = true
		return object
	}
	unknown := []string{}
	for name := range object.fields {
		if !slices.Contains(known, name) {
			unknown = append(unknown, name)
		}
	}
	slices.Sort(unknown)
	for _, name := range unknown {
		f.problem(object.name(bounded(name, nameLimit)), "is not a known field")
	}
	return object
}

type formObject struct {
	reader  *formReader
	path    string
	fields  map[string]json.RawMessage
	invalid bool // reported already: its fields are not
}

func (o formObject) name(field string) string {
	if o.path == "" {
		return field
	}
	return o.path + "." + field
}

// value returns a field that is present and not null.
func (o formObject) value(field string, required bool) (json.RawMessage, bool) {
	raw, ok := o.fields[field]
	if ok && string(raw) != "null" {
		return raw, true
	}
	if required && !o.invalid {
		o.reader.problem(o.name(field), "is required")
	}
	return nil, false
}

func (o formObject) text(field string, limit int, required bool) string {
	raw, ok := o.value(field, required)
	if !ok {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) != nil {
		o.reader.problem(o.name(field), "must be a string")
		return ""
	}
	text = strings.TrimSpace(text)
	switch count := utf8.RuneCountInString(text); {
	case count == 0 && required:
		o.reader.problem(o.name(field), "must not be empty")
	case count > limit:
		o.reader.problem(o.name(field), "has %d characters, the limit is %d", count, limit)
	}
	return text
}

// line is text on one line.
func (o formObject) line(field string, limit int) string {
	return strings.Join(strings.Fields(o.text(field, limit, true)), " ")
}

func (o formObject) number(field string, low, high float64, whole bool) float64 {
	raw, ok := o.value(field, true)
	if !ok {
		return 0
	}
	var number float64
	if json.Unmarshal(raw, &number) != nil || number < low || number > high || whole && number != math.Trunc(number) {
		kind := "a number"
		if whole {
			kind = "a whole number"
		}
		o.reader.problem(o.name(field), "must be %s from %.0f to %.0f", kind, low, high)
		return 0
	}
	return number
}

func (o formObject) boolean(field string) bool {
	raw, ok := o.value(field, true)
	if !ok {
		return false
	}
	var value bool
	if json.Unmarshal(raw, &value) != nil {
		o.reader.problem(o.name(field), "must be true or false")
	}
	return value
}

// Source paths are used only while preparing the question.
type questionInput struct {
	QuestionForm
	sources []questionImageSource
}

type questionImageSource struct{ path, caption string }

// readQuestionForm checks the arguments of ask_user. refusal names every
// wrong field; it is empty for a valid form.
func readQuestionForm(arguments json.RawMessage) (form questionInput, refusal string) {
	var reader formReader
	object := reader.object(arguments, "", "question", "context", "problem", "options", "recommended", "reason", "blocks_task", "details", "images")
	form.Question = object.line("question", questionLineLimit)
	form.Context = object.text("context", questionContextLimit, true)
	form.Problem = object.text("problem", questionProblemLimit, true)
	if raw, ok := object.value("options", true); ok {
		var options []json.RawMessage
		if json.Unmarshal(raw, &options) != nil || len(options) < minQuestionOptions || len(options) > maxQuestionOptions {
			reader.problem("options", "must be a list of %d to %d options", minQuestionOptions, maxQuestionOptions)
		} else {
			for index, raw := range options {
				option := reader.object(raw, fmt.Sprintf("option %d", index+1), "label", "pros", "cons", "effort_hours")
				form.Options = append(form.Options, QuestionOption{
					Label: option.line("label", optionLabelLimit), Pros: option.line("pros", optionTextLimit), Cons: option.line("cons", optionTextLimit),
					EffortHours: option.number("effort_hours", 0, maxEffortHours, false),
				})
			}
			if form.yesNo() && (form.Options[0].Label != yesLabel || form.Options[1].Label != noLabel) {
				reader.problem("options", "must be labeled %s and %s, in this order, when there are 2: ask a yes/no question, or offer 3 to %d options", yesLabel, noLabel, maxQuestionOptions)
			}
		}
	}
	highest := maxQuestionOptions
	if len(form.Options) > 0 {
		highest = len(form.Options)
	}
	form.Recommended = int(object.number("recommended", 1, float64(highest), true))
	form.Reason = object.text("reason", questionReasonLimit, true)
	form.BlocksTask = object.boolean("blocks_task")
	form.Details = object.text("details", questionDetailsLimit, false)
	if raw, present := object.fields["images"]; present {
		var images []json.RawMessage
		if json.Unmarshal(raw, &images) != nil || len(images) < 1 || len(images) > maxQuestionImages {
			reader.problem("images", "must be a list of 1 to %d images", maxQuestionImages)
		} else {
			for i, raw := range images {
				item := reader.object(raw, fmt.Sprintf("image %d", i+1), "path", "caption")
				var path string
				if value, ok := item.value("path", true); ok && (json.Unmarshal(value, &path) != nil || !session.ValidWorkspaceFilePath(path)) {
					reader.problem(item.name("path"), "must be a file path relative to /workspace")
				}
				form.sources = append(form.sources, questionImageSource{path, item.line("caption", imageCaptionLimit)})
			}
		}
	}
	if size := form.bytes(); len(reader.problems) == 0 && size > questionFormBytes {
		return form, fmt.Sprintf("The question takes %d bytes, the limit is %d. Shorten details first.", size, questionFormBytes)
	}
	return form, reader.refusal()
}

// bytes is the size of the form's texts, which make up nearly all of it.
func (f questionInput) bytes() int {
	size := len(f.Question) + len(f.Context) + len(f.Problem) + len(f.Reason) + len(f.Details)
	for _, option := range f.Options {
		size += len(option.Label) + len(option.Pros) + len(option.Cons)
	}
	for _, source := range f.sources {
		size += len(source.caption)
	}
	return size
}

// readQuestionClose checks the arguments of close_question.
func readQuestionClose(arguments json.RawMessage) (number int64, reason, refusal string) {
	var reader formReader
	object := reader.object(arguments, "", "id", "reason")
	number = int64(object.number("id", 1, maxQuestionNumber, true))
	reason = object.line("reason", closeReasonLimit)
	return number, reason, reader.refusal()
}

// readMergeForm checks the arguments of request_merge.
func readMergeForm(arguments json.RawMessage) (form MergeForm, refusal string) {
	var reader formReader
	object := reader.object(arguments, "", "url", "done", "checked", "attention")
	form.URL = object.text("url", mergeLinkLimit, true)
	form.Done = object.text("done", mergeTextLimit, true)
	form.Checked = object.text("checked", mergeTextLimit, true)
	form.Attention = object.text("attention", mergeTextLimit, true)
	return form, reader.refusal()
}
