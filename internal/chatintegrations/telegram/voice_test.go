package telegram

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/openai"
)

type fakeVoice struct {
	mu        sync.Mutex
	connected bool
	keyErr    error
	text      string
	err       error
	owners    []string
	audio     []openai.Audio
}

func (v *fakeVoice) Connected(_ context.Context, ownerID string) (bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	switch {
	case ownerID != "owner":
		return false, errors.New("wrong owner")
	case v.keyErr != nil:
		return false, v.keyErr
	}
	return v.connected, nil
}

func (v *fakeVoice) Transcribe(_ context.Context, ownerID string, audio openai.Audio) (openai.Transcript, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.owners = append(v.owners, ownerID)
	v.audio = append(v.audio, audio)
	if v.err != nil {
		return openai.Transcript{}, v.err
	}
	return openai.Transcript{Text: v.text, RequestID: "req_1", Status: 200}, nil
}

func (v *fakeVoice) calls() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.audio)
}

func voiceFixture(t *testing.T, chatKind string) (*chatFixture, *fakeVoice, *[]string, *[]string, int64) {
	t.Helper()
	f, downloads, uploads := attachmentFixture(t)
	chatID := testGroup
	if chatKind == chatPrivate {
		chatID = testOwner
	}
	f.links.link.ChatID = chatID
	voice := &fakeVoice{connected: true, text: " Deploy the staging branch.\n"}
	f.worker.service.deps.Voice = voice
	return f, voice, downloads, uploads, chatID
}

func (f *chatFixture) postedTo(chatID int64) []sendMessage {
	f.postsMu.Lock()
	defer f.postsMu.Unlock()
	var posts []sendMessage
	for _, post := range f.posted {
		if post.ChatID == chatID {
			posts = append(posts, post)
		}
	}
	return posts
}

func TestTelegramVoiceIsTranscribedForTheAgent(t *testing.T) {
	if voiceAllowance != 60*time.Second+180*time.Second {
		t.Fatalf("unexpected transcription allowance: %v", voiceAllowance)
	}
	for _, chatKind := range []string{chatPrivate, chatSupergroup} {
		t.Run(chatKind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f, voice, downloads, uploads, chatID := voiceFixture(t, chatKind)
				var logs bytes.Buffer
				f.worker.service.deps.Logger = slog.New(slog.NewTextHandler(&logs, nil))
				f.worker.handle(mediaUpdate(t, "voice", chatKind, chatID, testOwner))
				synctest.Wait()
				if len(*downloads) != 1 || len(*uploads) != 0 || voice.calls() != 1 {
					t.Fatalf("voice was not read once without an upload: downloads=%v uploads=%v calls=%d", *downloads, *uploads, voice.calls())
				}
				if audio := voice.audio[0]; voice.owners[0] != "owner" || string(audio.Data) != "data" ||
					audio.ContentType != "audio/ogg" || audio.FileName != "voice.ogg" {
					t.Fatalf("wrong OpenAI request: owner=%q audio=%s %s %q", voice.owners[0], audio.ContentType, audio.FileName, audio.Data)
				}
				if len(f.source.inputs) != 1 || f.source.inputs[0].Text != "Review this file\n\nDeploy the staging branch." ||
					len(f.source.inputs[0].Attachments) != 0 || f.source.inputs[0].To != conversation.Primary {
					t.Fatalf("agent did not get the caption and transcript as text: %+v", f.source.inputs)
				}
				posts := f.postedTo(chatID)
				if len(posts) != 1 || posts[0].Text != "Transcript\nDeploy the staging branch." ||
					posts[0].Reply == nil || posts[0].Reply.MessageID != 100 {
					t.Fatalf("wrong transcript notice: %+v", posts)
				}
				want := []agentTextEntity{{Type: "bold", Length: 10}, {Type: "pre", Offset: 11, Length: 26}}
				if len(posts[0].Entities) != 2 || posts[0].Entities[0] != want[0] || posts[0].Entities[1] != want[1] {
					t.Fatalf("transcript title is not bold or the body is not a code block: %+v", posts[0].Entities)
				}
				if !strings.Contains(logs.String(), "event=telegram_voice_transcription") || !strings.Contains(logs.String(), "outcome=success") ||
					!strings.Contains(logs.String(), "transcript_chars=28") ||
					strings.Contains(logs.String(), "staging") || strings.Contains(logs.String(), "sk-owner") {
					t.Fatalf("transcription log is missing or exposes text or key: %s", logs.String())
				}
			})
		})
	}
}

func TestTelegramVoiceWithoutOpenAIStaysAnAttachment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, voice, _, uploads, chatID := voiceFixture(t, chatSupergroup)
		voice.connected = false
		f.worker.handle(mediaUpdate(t, "voice", chatSupergroup, chatID, testOwner))
		synctest.Wait()
		if voice.calls() != 0 || len(*uploads) != 1 || len(f.source.inputs) != 1 ||
			f.source.inputs[0].Text != "Review this file" || len(f.source.inputs[0].Attachments) != 1 {
			t.Fatalf("voice without OpenAI changed: calls=%d uploads=%v inputs=%+v", voice.calls(), *uploads, f.source.inputs)
		}
		if posts := f.postedTo(chatID); len(posts) != 0 {
			t.Fatalf("voice without OpenAI posted a notice: %+v", posts)
		}
	})
}

func TestTelegramOtherMediaIsNotTranscribed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, voice, _, uploads, chatID := voiceFixture(t, chatSupergroup)
		f.worker.handle(mediaUpdate(t, "audio", chatSupergroup, chatID, testOwner))
		synctest.Wait()
		if voice.calls() != 0 || len(*uploads) != 1 || len(f.source.inputs) != 1 {
			t.Fatalf("an audio file was transcribed: calls=%d inputs=%+v", voice.calls(), f.source.inputs)
		}
	})
}

func TestTelegramVoiceReplyKeepsTheVerifiedRole(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, voice, _, _, chatID := voiceFixture(t, chatSupergroup)
		testOutputSink(f).rememberAgentPost(91, conversation.Peer)
		event := mediaUpdate(t, "voice", chatSupergroup, chatID, testOwner)
		event.Message.Caption = ""
		event.Message.ReplyTo = &repliedMessage{ID: 91}
		f.worker.handle(event)
		synctest.Wait()
		if voice.calls() != 1 || len(f.source.inputs) != 1 || f.source.inputs[0].To != conversation.Peer ||
			f.source.inputs[0].Text != "Deploy the staging branch." {
			t.Fatalf("voice reply lost its role or text: %+v", f.source.inputs)
		}
	})
}

func TestTelegramVoiceFailureSendsNothingAndIsNotRetried(t *testing.T) {
	const failed, notSent = "Pandbox could not transcribe this voice message. ", "Your message was not sent to the agent. "
	const resend = notSent + "Resend the voice message or type it."
	for name, test := range map[string]struct {
		text   string
		err    error
		notice string
	}{
		"quota":        {err: &openai.Error{Outcome: openai.OutcomeQuotaExceeded, Status: 429}, notice: failed + "Your OpenAI quota or billing limit is exhausted. " + resend},
		"key":          {err: &openai.Error{Outcome: openai.OutcomeKeyRejected, Status: 401}, notice: failed + "OpenAI rejected your API key. Reconnect OpenAI in Pandbox Settings. " + resend},
		"rate limit":   {err: &openai.Error{Outcome: openai.OutcomeRateLimited, Status: 429}, notice: failed + "OpenAI rate limit reached. " + notSent + "Wait a little, then resend the voice message or type it."},
		"timeout":      {err: &openai.Error{Outcome: openai.OutcomeTimeout}, notice: failed + "OpenAI did not answer in time. " + resend},
		"server error": {err: &openai.Error{Outcome: openai.OutcomeUnavailable, Status: 500}, notice: failed + "OpenAI did not answer in time. " + resend},
		"rejected":     {err: &openai.Error{Outcome: openai.OutcomeFailed, Status: 400}, notice: failed + resend},
		"unknown":      {err: errors.New("broken"), notice: failed + resend},
		"no words":     {text: " \n\t", notice: failed + "No speech was recognized. " + resend},
		"busy":         {err: openai.ErrBusy, notice: failed + "Another transcription is running. " + resend},
		"disconnected": {err: openai.ErrNotConnected, notice: failed + "OpenAI is not connected. Connect it in Pandbox Settings. " + resend},
		"key read":     {err: openai.ErrKeyUnavailable, notice: failed + "Pandbox could not read your OpenAI connection. " + resend},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f, voice, _, uploads, chatID := voiceFixture(t, chatSupergroup)
				voice.text, voice.err = test.text, test.err
				f.worker.handle(mediaUpdate(t, "voice", chatSupergroup, chatID, testOwner))
				time.Sleep(10 * time.Minute)
				synctest.Wait()
				if voice.calls() != 1 || len(f.source.inputs) != 0 || len(*uploads) != 0 {
					t.Fatalf("failed transcription was retried or sent: calls=%d inputs=%+v", voice.calls(), f.source.inputs)
				}
				posts := f.postedTo(chatID)
				if len(posts) != 1 || posts[0].Text != test.notice || len(posts[0].Entities) != 0 {
					t.Fatalf("wrong failure notice: %+v", posts)
				}
			})
		})
	}
}

func TestTelegramVoiceRefusesARecordingOverTheLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, voice, downloads, _, chatID := voiceFixture(t, chatSupergroup)
		event := mediaUpdate(t, "voice", chatSupergroup, chatID, testOwner)
		size := int64(11 << 20)
		event.Message.Voice.Size = &size
		f.worker.handle(event)
		synctest.Wait()
		if voice.calls() != 0 || len(*downloads) != 0 || len(f.source.inputs) != 0 ||
			f.count("Pandbox could not transcribe this voice message. It is larger than 10 MiB.", chatID) != 1 {
			t.Fatalf("large voice was read or sent: downloads=%v posts=%+v", *downloads, f.postedTo(chatID))
		}
	})
}

func TestTelegramVoiceKeyOutageEndsWithAVoiceNoticeAndOneLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, voice, downloads, _, chatID := voiceFixture(t, chatSupergroup)
		var logs bytes.Buffer
		f.worker.service.deps.Logger = slog.New(slog.NewTextHandler(&logs, nil))
		voice.keyErr = errors.New("vault unavailable")
		f.worker.handle(mediaUpdate(t, "voice", chatSupergroup, chatID, testOwner))
		time.Sleep(30 * time.Minute)
		synctest.Wait()
		if voice.calls() != 0 || len(*downloads) != 0 || len(f.source.inputs) != 0 ||
			f.count("Pandbox could not transcribe this voice message. Pandbox could not read your OpenAI connection.", chatID) != 1 {
			t.Fatalf("key outage was sent or not explained: posts=%+v", f.postedTo(chatID))
		}
		if strings.Count(logs.String(), "event=telegram_voice_key_unavailable") != 1 || !strings.Contains(logs.String(), "vault unavailable") {
			t.Fatalf("key outage was not logged once per message: %s", logs.String())
		}
	})
}

type failingConversationReads struct{ *outputSource }

func (failingConversationReads) Get(context.Context, string, string) (conversation.Conversation, error) {
	return conversation.Conversation{}, errors.New("store unavailable")
}

func TestTelegramVoiceStoreOutageIsNotBlamedOnTelegram(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, voice, downloads, _, chatID := voiceFixture(t, chatSupergroup)
		f.worker.service.deps.Conversations = failingConversationReads{f.source}
		f.worker.handle(mediaUpdate(t, "voice", chatSupergroup, chatID, testOwner))
		time.Sleep(30 * time.Minute)
		synctest.Wait()
		if voice.calls() != 0 || len(*downloads) != 0 || len(f.source.inputs) != 0 ||
			f.count("Pandbox could not transcribe this voice message. Pandbox could not read the conversation.", chatID) != 1 {
			t.Fatalf("store outage was misreported: posts=%+v", f.postedTo(chatID))
		}
	})
}

type refusingInputs struct{ *outputSource }

func (s refusingInputs) SendMessage(_ context.Context, input conversation.SendRequest) (conversation.Message, error) {
	s.inputs = append(s.inputs, input)
	return conversation.Message{}, conversation.ErrStopped
}

// A whole transcript can be copied from its reply; a shortened one cannot,
// so its refusal does not send the owner to a truncated text.
func TestTelegramVoiceRefusedAfterTranscriptionSaysTheTranscriptWasNotSent(t *testing.T) {
	for name, test := range map[string]struct {
		text, shown, hint string
	}{
		"whole":     {"Deploy the staging branch.", "Deploy the staging branch.", transcriptNotDelivered},
		"shortened": {strings.Repeat("word ", 1000) + "TAIL", "Shortened here.", shortenedTranscriptNotDelivered},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f, voice, _, _, chatID := voiceFixture(t, chatSupergroup)
				voice.text = test.text
				f.worker.service.deps.Conversations = refusingInputs{f.source}
				f.worker.handle(mediaUpdate(t, "voice", chatSupergroup, chatID, testOwner))
				time.Sleep(time.Minute)
				synctest.Wait()
				posts := f.postedTo(chatID)
				if voice.calls() != 1 || len(posts) != 2 || !strings.HasPrefix(posts[0].Text, "Transcript\n") ||
					!strings.Contains(posts[0].Text, test.shown) || strings.Contains(posts[0].Text, "TAIL") ||
					!strings.HasSuffix(posts[1].Text, ": the conversation is stopped. "+test.hint) {
					t.Fatalf("refusal after a transcript was not explained: calls=%d posts=%+v", voice.calls(), posts)
				}
			})
		})
	}
}

func TestTelegramTranscriptFallbackShiftsItsFormatting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, _, _, _, chatID := voiceFixture(t, chatSupergroup)
		f.reply = func(message sendMessage) (*http.Response, error) {
			if message.ChatID == chatID && strings.HasPrefix(message.Text, "Transcript") {
				return botResponse(http.StatusBadRequest, map[string]any{"ok": false, "error_code": 400, "description": "Bad Request: message to be replied not found"})
			}
			return nil, nil
		}
		f.worker.handle(mediaUpdate(t, "voice", chatSupergroup, chatID, testOwner))
		time.Sleep(time.Minute)
		synctest.Wait()
		private := f.postedTo(testOwner)
		prefix := "Message in your Telegram group. "
		want := []agentTextEntity{
			{Type: "bold", Offset: textWidth(prefix), Length: textWidth("Transcript")},
			{Type: "pre", Offset: textWidth(prefix + "Transcript\n"), Length: textWidth("Deploy the staging branch.")},
		}
		if len(private) != 1 || private[0].Text != prefix+"Transcript\nDeploy the staging branch." || !slices.Equal(private[0].Entities, want) {
			t.Fatalf("private fallback lost the formatting: %+v", private)
		}
		if len(f.source.inputs) != 1 {
			t.Fatalf("the agent did not get the transcript: %+v", f.source.inputs)
		}
	})
}

func TestTranscriptNoticeCountsUTF16AndShortensLongText(t *testing.T) {
	notice, shown := transcriptNotice("Ship it 🚀 now")
	text, entities := notice.text, notice.entities
	if text != "Transcript\nShip it 🚀 now" || entities[1] != (agentTextEntity{Type: "pre", Offset: 11, Length: 14}) || shown != fullTranscript {
		t.Fatalf("wrong UTF-16 entities: %q %+v %v", text, entities, shown)
	}
	long := strings.Repeat("word ", 1000)
	notice, shown = transcriptNotice(long)
	text, entities = notice.text, notice.entities
	body := strings.TrimRight(splitText(long, maxTranscriptNotice)[0], " ") + "…"
	if text != "Transcript\n"+body+"\n\nShortened here. Pandbox sends the full transcript to the agent." ||
		entities[1] != (agentTextEntity{Type: "pre", Offset: 11, Length: textWidth(body)}) || textWidth(text) > 4096 ||
		shown != shortenedTranscript {
		t.Fatalf("long transcript was not shortened inside the code block: width=%d entities=%+v", textWidth(text), entities)
	}
}

func TestTelegramVoiceToAStoppedConversationIsNotTranscribed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, voice, downloads, _, chatID := voiceFixture(t, chatSupergroup)
		f.source.current.Status = conversation.StatusStopped
		f.worker.handle(mediaUpdate(t, "voice", chatSupergroup, chatID, testOwner))
		time.Sleep(time.Minute)
		synctest.Wait()
		if voice.calls() != 0 || len(*downloads) != 0 || len(f.source.inputs) != 0 ||
			f.count("the conversation is stopped.", chatID) != 1 || f.count("Transcript", chatID) != 0 {
			t.Fatalf("voice to a stopped conversation was read or not refused: downloads=%v posts=%+v", *downloads, f.postedTo(chatID))
		}
	})
}
