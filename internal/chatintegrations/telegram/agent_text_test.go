package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

const ownerMarkdown = "**bold**, `code`\n\n1. **First item**\n2. **Second item**"

func TestTelegramAgentMarkdownKeepsFormattingAndLiteralText(t *testing.T) {
	source := ownerMarkdown + "\n\n## Heading\n\n" +
		"> *quote* with $PATH, $5 and <T>\n\n<T>\nStill a paragraph.\n\n" +
		"| One | Two |\n| --- | --- |\n| yes | `no` |\n\n" +
		"- \U0001f680 **next**\n\n" +
		"```go\nfmt.Println(\"<b>$5</b>\")\n```\n\n" +
		"<script>hidden text</script>\n\n" +
		"Types: List<string>, Vec<u8>, a<b>c and <div>.\n\n" +
		"[@person](tg://user?id=12), [safe](https://example.com/?a=1&b=2), " +
		"[unsafe](javascript:alert%281%29), ![image label](https://example.com/image.png)"
	parts := renderAgentText(source, textLimit, 0)
	if len(parts) != 1 {
		t.Fatalf("parts = %d", len(parts))
	}
	body := parts[0]
	for _, want := range []string{
		"<p><b>bold</b>, <code>code</code></p>",
		"<ol start=\"1\"><li><b>First item</b></li><li><b>Second item</b></li></ol>",
		"<h2>Heading</h2>", "<blockquote>", "<i>quote</i> with $PATH, $5 and &lt;T&gt;",
		"<p>&lt;T&gt;<br>Still a paragraph.</p>", "<table><tr><th>One</th><th>Two</th></tr>",
		"<tr><td>yes</td><td><code>no</code></td></tr></table>", "<ul><li>",
		"<pre><code class=\"language-go\">fmt.Println(&#34;&lt;b&gt;$5&lt;/b&gt;&#34;)",
		"<a href=\"https://example.com/?a=1&amp;b=2\">safe</a>", "image label",
		"List&lt;string&gt;, Vec&lt;u8&gt;, a&lt;b&gt;c and &lt;div&gt;.",
		"&lt;script&gt;hidden text&lt;/script&gt;",
	} {
		if !strings.Contains(body.rich, want) {
			t.Errorf("missing %q in %q", want, body.rich)
		}
	}
	for _, forbidden := range []string{"tg://user", "@person", "javascript:", "image.png", "<img", "<tg-math>"} {
		if strings.Contains(body.rich, forbidden) || strings.Contains(body.plain, forbidden) {
			t.Errorf("unexpected %q in renderer output", forbidden)
		}
	}
	if strings.Contains(body.rich, "<script>") || strings.Contains(body.rich, "a<b>c") {
		t.Fatal("raw source tags reached Telegram as formatting")
	}
	for _, literal := range []string{"$PATH", "$5", "<T>", "List<string>", "Vec<u8>", "a<b>c", "<div>", "<script>hidden text</script>", "1. First item\n2. Second item", "› quote", "One | Two\nyes | no"} {
		if !strings.Contains(body.plain, literal) {
			t.Errorf("ordinary text missing %q: %q", literal, body.plain)
		}
	}
	footer := activityFooterContent("Working\nTool <name>", agentTextBody{})
	content := composeAgentText(body, "🚀 Primary <Codex>", footer, time.Unix(1234, 0))
	if !strings.HasPrefix(content.rich, "<p><b>🚀 Primary &lt;Codex&gt;</b></p>") ||
		!strings.HasSuffix(content.rich, "<p>Working<br>Tool &lt;name&gt; · <tg-time unix=\"1234\" format=\"r\">started</tg-time></p>") {
		t.Errorf("bad author/footer in %q", content.rich)
	}
	for _, want := range []struct{ kind, text string }{{"bold", "🚀 Primary <Codex>"}, {"bold", "next"}, {"code", "code"}, {"text_link", "safe"}} {
		if !slices.ContainsFunc(content.entities, func(e agentTextEntity) bool {
			encoded := utf16.Encode([]rune(content.plain))
			return e.Type == want.kind && string(utf16.Decode(encoded[e.Offset:e.Offset+e.Length])) == want.text
		}) {
			t.Errorf("missing UTF-16 entity %+v", want)
		}
	}
}

func TestTelegramRichRenderingBounds(t *testing.T) {
	t.Run("UTF-8 code and reserved width", func(t *testing.T) {
		value := strings.Repeat("🚀界<& @literal", 3100)
		const reserve = 240
		parts := renderAgentText("```go\n"+value+"\n```", thinkingTextLimit, reserve)
		var text strings.Builder
		for _, part := range parts {
			if !part.fits(thinkingTextLimit-reserve) || !utf8.ValidString(part.plain) || !strings.HasPrefix(part.rich, "<pre><code") || !strings.HasSuffix(part.rich, "</code></pre>") {
				t.Fatal("chunk broke the code fence or its budget")
			}
			text.WriteString(part.plain)
		}
		if len(parts) < 2 || text.String() != value+"\n" {
			t.Fatal("splitting changed the source code")
		}
	})
	t.Run("block count", func(t *testing.T) {
		parts := renderAgentText(strings.Repeat("x\n\n", 630), textLimit, 0)
		if len(parts) != 2 || parts[0].blocks != richBlockLimit-richChromeBlocks || parts[0].blocks+parts[1].blocks != 630 {
			t.Fatalf("did not restrict the rich block count: %d parts", len(parts))
		}
		footer := activityFooterContent("Done", agentTextBody{})
		marked := composeAgentText(parts[0], "Primary", footer, time.Time{}).markPossibleDuplicate()
		if blocks := strings.Count(marked.rich, "<p>"); blocks != richBlockLimit {
			t.Errorf("marked rich message has %d blocks, want %d", blocks, richBlockLimit)
		}
	})
	t.Run("possible duplicate keeps text and entities within the provider limits", func(t *testing.T) {
		body := strings.Repeat("🚀", deliveryTextLimit/2) + strings.Repeat("x", deliveryTextLimit%2)
		parts := renderAgentText("**"+body+"**", deliveryTextLimit, 0)
		if len(parts) != 1 {
			t.Fatalf("body within the reserved limit split into %d parts", len(parts))
		}
		raw := composeAgentText(parts[0], "", agentTextBody{}, time.Time{})
		marked := raw.markPossibleDuplicate()
		if marked.plain != possibleDuplicatePrefix+body || textWidth(marked.plain) != textLimit ||
			!strings.HasPrefix(marked.rich, "<p>"+possibleDuplicateNotice+"</p>") || len(marked.rich) > richHTMLLimit ||
			len(marked.entities) != 1 || marked.entities[0].Offset != len(possibleDuplicatePrefix) ||
			marked.entities[0].Length != deliveryTextLimit || raw.entities[0].Offset != 0 {
			t.Fatal("duplicate marker changed the message or exceeded a provider limit")
		}
	})
	t.Run("deep blocks and wide tables remain readable", func(t *testing.T) {
		deep := strings.Repeat("> ", 30) + "**value**"
		table := strings.Repeat("| x ", 20) + "| last |\n" + strings.Repeat("| --- ", 21) + "|"
		parts := renderAgentText(deep+"\n\n"+table, textLimit, 0)
		if len(parts) != 1 || strings.Contains(parts[0].rich, "<blockquote>") ||
			strings.Contains(parts[0].rich, "<table>") || !strings.Contains(parts[0].plain, "value") ||
			!strings.Contains(parts[0].plain, "x | last") {
			t.Fatalf("deep/wide fallback = %+v", parts)
		}
	})
}

func TestTelegramRichOutputCreatesAndEditsWithCanonicalBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t, thinkingEvent(1, "**First**"), thinkingEvent(2, "`second`"), agentText(3, ownerMarkdown))
		sink := testOutputSink(f)
		var writes []agentTextRequest
		var methods []string
		f.worker.client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			method := path.Base(req.URL.Path)
			if method != "sendRichMessage" && method != "editMessageText" {
				return f.request(req)
			}
			var input agentTextRequest
			if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
				t.Fatal(err)
			}
			writes = append(writes, input)
			methods = append(methods, method)
			return botOK(message{ID: 73, Chat: chat{ID: input.ChatID}})
		})
		if err := testReader(f, sink).Run(t.Context(), delivery.Checkpoint{Generation: sink.generation, Seeded: true}); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(methods, []string{"sendRichMessage", "editMessageText", "sendRichMessage"}) || f.links.seq.Load() != 3 || len(f.posted) != 0 {
			t.Fatalf("writes %v, fallback posts %d, seq %d", methods, len(f.posted), f.links.seq.Load())
		}
		for _, input := range writes {
			if input.ChatID != testGroup || input.Rich == nil || !input.Rich.SkipEntityDetection ||
				input.Text != "" || input.Entities != nil || input.Preview != nil {
				t.Fatalf("invalid rich payload: %+v", input)
			}
		}
		if writes[1].MessageID != 73 ||
			writes[1].Rich.HTML != writes[0].Rich.HTML+"<p><code>second</code></p>" ||
			!strings.Contains(writes[2].Rich.HTML, "<li><b>Second item</b></li>") {
			t.Fatalf("create/edit did not preserve canonical content: %+v", writes)
		}
	})
}

func TestTelegramRichContentRefusalRequiresAnExactFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		body     map[string]any
		result   delivery.Outcome
		rejected bool
	}{
		{"nonempty rich body", 400, map[string]any{"ok": false, "error_code": 400, "description": "Bad Request: rich message must be non-empty"}, delivery.Refused, true},
		{"unrelated refusal", 400, map[string]any{"ok": false, "error_code": 400, "description": "Bad Request: chat not found"}, delivery.Refused, false},
		{"contradictory refusal", 400, map[string]any{"ok": false, "error_code": 400, "description": "Bad Request: can't parse rich message", "result": true}, delivery.Unconfirmed, false},
		{"mismatched status", 403, map[string]any{"ok": false, "error_code": 400, "description": "Bad Request: can't parse rich message"}, delivery.Unconfirmed, false},
		{"rate limit", 429, map[string]any{"ok": false, "error_code": 429, "description": "Too Many Requests"}, delivery.Refused, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Call the client directly so a true rate limit cannot trigger a paced retry here.
			c := newClient(botToken)
			c.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
				return botResponse(tc.status, tc.body)
			})
			_, err := c.sendAgentText(t.Context(), testGroup, 0, agentTextRender{rich: "<p>test</p>"}, agentTextRich)
			result := writeResult(err)
			if result.Outcome != tc.result || errors.Is(err, errRichContentRefused) != tc.rejected {
				t.Fatalf("result %+v, expected outcome %v with a content refusal of %t", result, tc.result, tc.rejected)
			}
		})
	}
}

func TestTelegramRichSendFallbackRequiresConfirmedMethodRefusal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		reply    func() (*http.Response, error)
		outcome  delivery.Outcome
		ordinary int
		relink   bool
	}{
		{"unsupported with ordinary rate limit", func() (*http.Response, error) {
			return botRefusal(404, 404, "Not Found: method not found")
		}, delivery.Delivered, 2, false},
		{"relink before ordinary write", func() (*http.Response, error) {
			return botRefusal(404, 404, "Not Found: method not found")
		}, delivery.Refused, 0, true},
		{"timeout", func() (*http.Response, error) { return nil, context.DeadlineExceeded }, delivery.Unconfirmed, 0, false},
		{"wrong ack target", func() (*http.Response, error) { return botOK(message{ID: 9, Chat: chat{ID: testOwner}}) }, delivery.Unconfirmed, 0, false},
		{"malformed ack", func() (*http.Response, error) { return botOK(true) }, delivery.Unconfirmed, 0, false},
		{"other 404", func() (*http.Response, error) { return botRefusal(404, 404, "Not Found") }, delivery.Refused, 0, false},
		{"malformed refusal", func() (*http.Response, error) {
			return botResponse(404, map[string]any{"ok": false, "error_code": 404, "description": "Not Found: method not found", "result": true})
		}, delivery.Unconfirmed, 0, false},
		{"parse error", func() (*http.Response, error) { return botRefusal(400, 400, "Bad Request: can't parse rich message") }, delivery.Refused, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupChatFixture(t)
				sink := testOutputSink(f)
				var rich, ordinary int
				f.worker.client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					switch path.Base(req.URL.Path) {
					case "sendRichMessage":
						rich++
						if tc.relink {
							replacement := "replacement"
							f.links.generation.Store(&replacement)
						}
						return tc.reply()
					case "sendMessage":
						ordinary++
						var input agentTextRequest
						if err := json.NewDecoder(req.Body).Decode(&input); err != nil || input.Rich != nil ||
							input.Preview == nil || !input.Preview.Disabled || !strings.Contains(input.Text, "1. First item") ||
							!slices.ContainsFunc(input.Entities, func(e agentTextEntity) bool { return e.Type == "code" }) {
							t.Fatalf("unsafe or unformatted fallback %+v: %v", input, err)
						}
						if ordinary == 1 {
							return botResponse(429, map[string]any{"ok": false, "error_code": 429, "parameters": map[string]int{"retry_after": 1}})
						}
						return botOK(message{ID: 73, Chat: chat{ID: input.ChatID}})
					default:
						return f.request(req)
					}
				})
				result := sink.SendEvent(t.Context(), f.source.current, agentText(1, ownerMarkdown))
				if result.Outcome != tc.outcome || rich != 1 || ordinary != tc.ordinary ||
					tc.relink && !errors.Is(result.Err, delivery.ErrLinkChanged) {
					t.Fatalf("result %+v, rich=%d, ordinary=%d", result, rich, ordinary)
				}
			})
		})
	}
}

func TestTelegramRichEditFallbackKeepsTheConfirmedRoot(t *testing.T) {
	for _, scenario := range []string{"unsupported", "timeout"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupChatFixture(t)
				sink := testOutputSink(f)
				var calls []string
				f.worker.client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					method := path.Base(req.URL.Path)
					if method != "editMessageText" && method != "sendRichMessage" {
						return f.request(req)
					}
					var input agentTextRequest
					if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
						t.Fatal(err)
					}
					calls = append(calls, method)
					if method == "editMessageText" {
						if input.MessageID != 41 || input.ChatID != testGroup {
							t.Fatalf("edited wrong target: %+v", input)
						}
						if input.Rich != nil {
							if scenario == "timeout" {
								return nil, context.DeadlineExceeded
							}
							return botRefusal(400, 400, "Bad Request: message text is empty")
						}
						if !strings.Contains(input.Text, "first\n\nsecond") {
							t.Fatalf("ordinary edit lost the existing body: %q", input.Text)
						}
					}
					return botOK(message{ID: 41, Chat: chat{ID: input.ChatID}})
				})
				if result := sink.SendEvent(t.Context(), f.source.current, thinkingEvent(1, "first")); result.Outcome != delivery.Delivered {
					t.Fatal(result)
				}
				second := sink.SendEvent(t.Context(), f.source.current, thinkingEvent(2, "second"))
				want := []string{"sendRichMessage", "editMessageText"}
				if scenario == "unsupported" {
					want = append(want, "editMessageText")
					if second.Outcome != delivery.Delivered || sink.activity().placement.Anchor(conversation.Primary).format != agentTextOrdinary || sink.activity().lastConfirmed != 2 {
						t.Fatalf("fallback edit was not confirmed: %+v", second)
					}
				} else if second.Outcome != delivery.Unconfirmed || sink.activity().lastConfirmed != 1 {
					t.Fatalf("ambiguous edit changed the confirmed content: %+v", second)
				}
				if !slices.Equal(calls, want) || len(f.posted) != 0 {
					t.Fatalf("new post or unexpected edit: %v, %v", calls, f.posted)
				}
			})
		})
	}
}

func botRefusal(status, code int, description string) (*http.Response, error) {
	return botResponse(status, map[string]any{"ok": false, "error_code": code, "description": description})
}

func TestTelegramOversizedAgentTextKeepsGuardAndLinkTargets(t *testing.T) {
	const limit = 100
	source := strings.Repeat("a", 99) + "@" + strings.Repeat("b", 60)
	var plain strings.Builder
	for _, part := range renderAgentText(source, limit, 0) {
		if part.width <= 0 || !part.fits(limit) || strings.HasSuffix(part.plain, "@") ||
			strings.HasPrefix(part.plain, "\u200b") {
			t.Fatalf("invalid split: width=%d text=%q", part.width, part.plain)
		}
		plain.WriteString(part.plain)
	}
	if plain.String() != cardPlainText.Replace(source) {
		t.Fatalf("split changed text: %q", plain.String())
	}
	target := "https://example.com/repo/v@1"
	link := "[PR](" + target + ")"
	for _, block := range []string{
		strings.Repeat("paragraph ", 28) + link,
		strings.Repeat("- "+strings.Repeat("item ", 6)+"\n", 14) + "- " + link,
		"| Change | Note |\n| --- | --- |\n" + strings.Repeat("| source | "+strings.Repeat("entry ", 14)+" |\n", 8) + "| last | " + link + " |",
	} {
		parts := renderAgentText(block, limit, 0)
		if len(parts) < 2 || !slices.ContainsFunc(parts, func(part agentTextBody) bool {
			return strings.Contains(part.plain, target) && strings.Contains(part.rich, target) && part.fits(limit)
		}) {
			t.Fatalf("oversized block did not keep its target: %+v", parts)
		}
		for _, part := range parts {
			if part.width <= 0 || !part.fits(limit) {
				t.Fatalf("illegal part: %+v", part)
			}
		}
	}
}

func TestTelegramAgentTextKeepsLineBreaksAndEscapesTrailingRawBlocks(t *testing.T) {
	source := "Files changed:\nfoo.go\nbar.go\n\n<Option>\nThe option text.\n\n<!-- note\n\nMore text after an open comment."
	parts := renderAgentText(source, textLimit, 0)
	if len(parts) != 1 {
		t.Fatalf("unexpected %d parts", len(parts))
	}
	part := parts[0]
	if part.plain != source ||
		!strings.Contains(part.rich, "<p>Files changed:<br>foo.go<br>bar.go</p>") ||
		!strings.Contains(part.rich, "&lt;Option&gt;<br>The option text.") ||
		!strings.Contains(part.rich, "&lt;!-- note<br><br>More text after an open comment.") {
		t.Fatalf("plain=%q rich=%q", part.plain, part.rich)
	}
}

func TestTelegramMarkdownLimitPreservesTheEntireBody(t *testing.T) {
	source := strings.Repeat("**[unfinished](https://e.com/", maxMarkdownBytes/12) + "final content"
	var rendered strings.Builder
	for _, part := range renderAgentText(source, textLimit, 0) {
		if !part.fits(textLimit) || strings.Contains(part.rich, "<b>") {
			t.Fatal("over-budget Markdown did not skip parsing")
		}
		rendered.WriteString(part.plain)
	}
	if rendered.String() != source {
		t.Fatal("parse budget changed the source text")
	}
}
