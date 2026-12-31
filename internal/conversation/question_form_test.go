package conversation

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// questionArguments is a valid call of ask_user; change edits it.
func questionArguments(change func(map[string]any)) map[string]any {
	option := func(label string, hours float64) map[string]any {
		return map[string]any{"label": label, "pros": "Clients know what happened", "cons": "Two clients must update", "effort_hours": hours}
	}
	arguments := map[string]any{
		"question":    "What should clients see when they hit the limit?",
		"context":     "Other companies load our event list through a program interface.",
		"problem":     "A client over the limit gets an empty page. Until this is decided, the limit stays off.",
		"options":     []any{option("Show an error with a retry time", 6), option("Slow the answers down", 13.5), option("Leave it as it is", 0)},
		"recommended": 1, "reason": "Clients can fix the cause themselves.", "blocks_task": true,
	}
	if change != nil {
		change(arguments)
	}
	return arguments
}

func encodeArguments(t *testing.T, arguments any) json.RawMessage {
	t.Helper()
	encoded, err := json.Marshal(arguments)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func TestQuestionFormNamesEveryWrongField(t *testing.T) {
	form, refusal := readQuestionForm(encodeArguments(t, questionArguments(func(a map[string]any) { a["question"] = "  Which\n one?  " })))
	if refusal != "" || form.Question != "Which one?" || len(form.Options) != 3 || form.Options[1].EffortHours != 13.5 || form.Recommended != 1 || !form.BlocksTask {
		t.Fatalf("valid form = %+v, %q", form, refusal)
	}
	option := func(a map[string]any, index int) map[string]any { return a["options"].([]any)[index].(map[string]any) }
	yesNo := func(a map[string]any, first, second string) {
		a["options"] = a["options"].([]any)[:2]
		option(a, 0)["label"], option(a, 1)["label"] = first, second
	}
	const yesNoRefusal = "options must be labeled yes and no, in this order, when there are 2: ask a yes/no question, or offer 3 to 5 options."
	form, refusal = readQuestionForm(encodeArguments(t, questionArguments(func(a map[string]any) { yesNo(a, "yes", "no") })))
	if refusal != "" || !form.yesNo() || form.Options[0].Label != yesLabel || form.Options[1].Label != noLabel {
		t.Fatalf("yes/no form = %+v, %q", form, refusal)
	}
	for _, tc := range []struct {
		name   string
		change func(map[string]any)
		want   string
	}{
		{"empty", func(a map[string]any) { a["context"] = "  " }, "context must not be empty."},
		{"null", func(a map[string]any) { a["reason"] = nil }, "reason is required."},
		{"type", func(a map[string]any) { a["blocks_task"] = "yes" }, "blocks_task must be true or false."},
		{"text type", func(a map[string]any) { a["problem"] = 5 }, "problem must be a string."},
		{"long", func(a map[string]any) { a["question"] = strings.Repeat("ø", 201) }, "question has 201 characters, the limit is 200."},
		{"unknown", func(a map[string]any) { a["urgency"] = "high" }, "urgency is not a known field."},
		{"one option", func(a map[string]any) { a["options"] = a["options"].([]any)[:1] }, "options must be a list of 2 to 5 options."},
		{"six options", func(a map[string]any) { a["options"] = append(a["options"].([]any), a["options"].([]any)...) }, "options must be a list of 2 to 5 options."},
		{"two choices", func(a map[string]any) { a["options"] = a["options"].([]any)[:2] }, yesNoRefusal},
		{"no before yes", func(a map[string]any) { yesNo(a, "no", "yes") }, yesNoRefusal},
		{"yes and no without hours", func(a map[string]any) { yesNo(a, "yes", "no"); delete(option(a, 1), "effort_hours") }, "option 2.effort_hours is required."},
		{"a third answer to yes and no", func(a map[string]any) { yesNo(a, "yes", "no"); a["recommended"] = 3 }, "recommended must be a whole number from 1 to 2."},
		{"option text", func(a map[string]any) { a["options"].([]any)[1] = "Slow" }, "option 2 must be an object."},
		{"option fields", func(a map[string]any) { delete(option(a, 2), "pros"); option(a, 2)["effort_hours"] = -1 },
			"option 3.pros is required. option 3.effort_hours must be a number from 0 to 1000."},
		{"recommended", func(a map[string]any) { a["recommended"] = 4 }, "recommended must be a whole number from 1 to 3."},
		{"fraction", func(a map[string]any) { a["recommended"] = 1.5 }, "recommended must be a whole number from 1 to 3."},
		{"details", func(a map[string]any) { a["details"] = strings.Repeat("a", 6001) }, "details has 6001 characters, the limit is 6000."},
		{"bytes", func(a map[string]any) { a["details"] = strings.Repeat("ø", 6000) }, "The question takes 12452 bytes, the limit is 12288. Shorten details first."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, refusal := readQuestionForm(encodeArguments(t, questionArguments(tc.change))); refusal != tc.want {
				t.Fatalf("refusal = %q, want %q", refusal, tc.want)
			}
		})
	}
	for _, arguments := range []string{"[]", "null", `"text"`, ""} {
		if _, refusal := readQuestionForm(json.RawMessage(arguments)); refusal != "arguments must be an object." {
			t.Fatalf("%q = %q", arguments, refusal)
		}
	}
	if _, refusal := readQuestionForm(json.RawMessage(`{}`)); strings.Count(refusal, "is required.") != 7 {
		t.Fatalf("empty form = %q", refusal)
	}
}

// The schema shown to the agent and the check must not drift apart: every
// field the schema requires is one the check misses, and the reverse.
func TestQuestionSchemaMatchesTheCheck(t *testing.T) {
	var tools []struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		InputSchema struct {
			Type       string   `json:"type"`
			Required   []string `json:"required"`
			Properties map[string]struct {
				MinItems int `json:"minItems"`
				MaxItems int `json:"maxItems"`
				Items    struct {
					Required []string `json:"required"`
				} `json:"items"`
			} `json:"properties"`
		} `json:"inputSchema"`
	}
	if err := json.Unmarshal([]byte(questionToolDefinitions), &tools); err != nil || len(tools) != 2 ||
		tools[0].Name != askUserTool || tools[1].Name != closeQuestionTool {
		t.Fatalf("definitions = %+v, %v", tools, err)
	}
	schema := tools[0].InputSchema
	if images := schema.Properties["images"]; images.MinItems != 1 || images.MaxItems != 10 || !slices.Equal(images.Items.Required, []string{"path", "caption"}) {
		t.Fatalf("image schema = %+v", images)
	}
	for field := range schema.Properties {
		_, refusal := readQuestionForm(encodeArguments(t, questionArguments(func(a map[string]any) { delete(a, field) })))
		if required := slices.Contains(schema.Required, field); (refusal == field+" is required.") != required {
			t.Errorf("%s: required=%t, refusal %q", field, required, refusal)
		}
	}
	for field := range questionArguments(nil) {
		if _, known := schema.Properties[field]; !known {
			t.Errorf("the schema does not show %s", field)
		}
	}
	for _, field := range schema.Properties["options"].Items.Required {
		_, refusal := readQuestionForm(encodeArguments(t, questionArguments(func(a map[string]any) { delete(a["options"].([]any)[0].(map[string]any), field) })))
		if refusal != "option 1."+field+" is required." {
			t.Errorf("option field %s: %q", field, refusal)
		}
	}
	for _, field := range tools[1].InputSchema.Required {
		arguments := map[string]any{"id": 17, "reason": "Answered in the chat."}
		delete(arguments, field)
		if _, _, refusal := readQuestionClose(encodeArguments(t, arguments)); refusal != field+" is required." {
			t.Errorf("close field %s: %q", field, refusal)
		}
	}
}

func TestQuestionImageArguments(t *testing.T) {
	entry := func(path, caption string) map[string]any { return map[string]any{"path": path, "caption": caption} }
	read := func(images any, details string) (questionInput, string) {
		args := questionArguments(nil)
		args["images"], args["details"] = images, details
		return readQuestionForm(encodeArguments(t, args))
	}
	var ten []any
	for range 10 {
		ten = append(ten, entry("repo/mock up.png", strings.Repeat("ø", 120)))
	}
	input, reason := read(ten, "")
	if reason != "" || len(input.sources) != 10 {
		t.Fatalf("ten images: %q", reason)
	}
	details := strings.Repeat("ø", (questionFormBytes-input.bytes())/2)
	if input, reason = read(ten, details); reason != "" || input.bytes() != questionFormBytes {
		t.Fatalf("at limit: %d, %q", input.bytes(), reason)
	}
	if _, reason = read(ten, details+"a"); !strings.Contains(reason, "12289 bytes") {
		t.Fatalf("over limit: %q", reason)
	}
	for _, tc := range []struct {
		images any
		want   string
	}{
		{nil, "images must be a list"}, {[]any{}, "images must be a list"}, {append(ten, ten[0]), "images must be a list"},
		{[]any{nil}, "image 1 must be an object"}, {[]any{map[string]any{}}, "image 1.path is required. image 1.caption is required."},
		{[]any{entry("/workspace/file", "Title")}, "image 1.path"}, {[]any{ten[0], entry("../file", "Title")}, "image 2.path"},
		{[]any{entry("file", "  ")}, "image 1.caption must not be empty"}, {[]any{entry("file", strings.Repeat("ø", 121))}, "image 1.caption has 121"},
		{[]any{map[string]any{"url": "input"}}, "image 1.url is not a known field"},
	} {
		if _, reason := read(tc.images, ""); !strings.Contains(reason, tc.want) {
			t.Errorf("refusal %q, want %q", reason, tc.want)
		}
	}
}
