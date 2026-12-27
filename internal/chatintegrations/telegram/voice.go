package telegram

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"unicode"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/openai"
)

const (
	voiceMediaType  = "audio/ogg"
	voiceFileName   = "voice.ogg"
	transcriptTitle = "Transcript"
	// A Telegram message holds 4096 UTF-16 units; the rest is the title and
	// the shortening note.
	maxTranscriptNotice = 3500
	// voiceAllowance covers the wait for a shared transcription slot and the
	// OpenAI call.
	voiceAllowance = openai.AdmissionWait + openai.ResponseTimeout
	// After a refused delivery the hint depends on what a Transcript reply
	// holds: a whole transcript can be copied, a shortened one cannot. The reply
	// may not have arrived, or may have gone to the owner's private chat.
	transcriptNotDelivered          = "The transcript was not sent. If you received the Transcript reply, you can copy it and send it as text."
	shortenedTranscriptNotDelivered = "The transcript was not sent. Only the beginning fits in a Transcript reply. Resend the voice message or type the text."
	// pandboxSettings is where the owner fixes OpenAI. In a chat, "Settings"
	// alone reads as the messenger's own.
	pandboxSettings = "Pandbox Settings"
	resendVoice     = "Resend the voice message or type it."
)

var errVoiceUnavailable = errors.New("could not read the owner's OpenAI connection")

// VoiceTranscription transcribes with the owner's OpenAI connection under the
// admission shared with the web composer. The key stays inside it; the audio
// and the text are never stored or logged here.
type VoiceTranscription interface {
	Connected(ctx context.Context, ownerID string) (bool, error)
	Transcribe(ctx context.Context, ownerID string, audio openai.Audio) (openai.Transcript, error)
}

// voiceResult is a finished transcription: text for the agent with its
// Transcript reply and what that reply holds, or one notice that says why
// nothing was sent.
type voiceResult struct {
	text   string
	reply  formattedText
	shown  transcriptShown
	notice string
}

// transcriptShown is what a Transcript reply holds, so that a refused
// delivery can say how to get the text back.
type transcriptShown uint8

const (
	noTranscript transcriptShown = iota
	fullTranscript
	shortenedTranscript
)

// notDeliveredHint follows a delivery refusal after a transcript.
func (shown transcriptShown) notDeliveredHint() string {
	switch shown {
	case fullTranscript:
		return transcriptNotDelivered
	case shortenedTranscript:
		return shortenedTranscriptNotDelivered
	}
	return ""
}

// formattedText is a message body with its Telegram entities.
type formattedText struct {
	text     string
	entities []agentTextEntity
}

// transcribesVoice reports whether this post is one voice message to
// transcribe. Without an OpenAI connection the voice stays an attachment.
func (w *worker) transcribesVoice(ctx context.Context, input *roomInput, first message, rest []message) (bool, error) {
	voice := w.service.deps.Voice
	if voice == nil || first.Voice == nil || first.MediaGroup != "" || len(rest) != 0 {
		return false, nil
	}
	connected, err := voice.Connected(ctx, w.owner)
	if err != nil {
		if !input.voiceKeyLogged {
			input.voiceKeyLogged = true
			w.service.deps.Logger.LogAttrs(context.WithoutCancel(w.ctx), slog.LevelWarn, "Telegram voice could not read the OpenAI connection",
				slog.String("event", "telegram_voice_key_unavailable"), slog.Int64("bot_id", w.config.BotID), slog.String("err", err.Error()))
		}
		return false, errVoiceUnavailable
	}
	return connected, nil
}

// transcribeVoice checks the conversation, downloads the verified voice file
// and makes one OpenAI call. A finished call is never retried: OpenAI may
// already have billed it.
func (w *worker) transcribeVoice(ctx context.Context, file inputAttachment, input roomInput) (voiceResult, error) {
	if notice := voiceRefusal(file.err); notice != "" {
		return voiceResult{notice: notice}, nil
	}
	if file.err != nil {
		return voiceResult{}, file.err
	}
	if err := w.voicePreflight(ctx, input.link); err != nil {
		return voiceResult{}, err
	}
	data, err := w.downloadVoice(ctx, file.attachment, input)
	if notice := voiceRefusal(err); notice != "" {
		return voiceResult{notice: notice}, nil
	}
	if err != nil {
		return voiceResult{}, err
	}
	return w.recognizeVoice(ctx, data)
}

// voicePreflight refuses a stopped or deleted conversation before any
// download or OpenAI call: it would refuse the text anyway.
func (w *worker) voicePreflight(ctx context.Context, link Link) error {
	current, err := w.service.deps.Conversations.Get(ctx, w.owner, link.ConversationID)
	switch {
	case errors.Is(err, conversation.ErrNotFound) || err == nil && current.ID != link.ConversationID:
		return conversation.ErrNotFound
	case err != nil:
		return errInputRoomUnavailable
	case current.Status.Terminal():
		return conversation.ErrStopped
	}
	return nil
}

func (w *worker) downloadVoice(ctx context.Context, file attachment, input roomInput) ([]byte, error) {
	authorize := func(ctx context.Context) error { return w.authorize(ctx, input.link, input.generation) }
	data, err := w.client.downloadAttachment(ctx, file, authorize)
	if err != nil {
		return nil, err
	}
	return data, authorize(ctx)
}

func (w *worker) recognizeVoice(ctx context.Context, data []byte) (voiceResult, error) {
	audio := openai.Audio{Data: data, ContentType: voiceMediaType, FileName: voiceFileName}
	observation := openai.StartObservation(audio)
	transcript, err := w.service.deps.Voice.Transcribe(ctx, w.owner, audio)
	w.logTranscription(observation.Finish(transcript, err))
	switch {
	case err != nil && w.ctx.Err() != nil:
		return voiceResult{}, w.ctx.Err()
	case err != nil:
		return voiceResult{notice: transcriptionNotice(err)}, nil
	case !openai.HasSpeech(transcript.Text):
		return voiceResult{notice: voiceNotice("No speech was recognized")}, nil
	}
	text := strings.TrimSpace(transcript.Text)
	reply, shown := transcriptNotice(text)
	return voiceResult{text: text, reply: reply, shown: shown}, nil
}

// voiceInputText adds the transcript after the caption. A failed
// transcription sends nothing, not even the caption.
func voiceInputText(caption string, result voiceResult) string {
	if result.text == "" {
		return ""
	}
	if strings.TrimSpace(caption) == "" {
		return result.text
	}
	return caption + "\n\n" + result.text
}

// replyWithTranscript shows the text Pandbox sends to the agent, or why it
// sends nothing.
func (w *worker) replyWithTranscript(ctx context.Context, r *room, source message, input roomInput, result voiceResult) {
	if result.notice != "" {
		w.replyToInput(ctx, r, source, input, result.notice)
		return
	}
	w.replyToInputWithEntities(ctx, r, source, input, result.reply)
}

// voicePreparationNotice explains a voice message that ran out of retries
// before OpenAI was called.
func voicePreparationNotice(err error) string {
	switch {
	case errors.Is(err, errVoiceUnavailable):
		return voiceNotice("Pandbox could not read your OpenAI connection")
	case errors.Is(err, errInputRoomUnavailable):
		return voiceNotice("Pandbox could not read the conversation")
	}
	return voiceNotice("Pandbox could not get it from Telegram in time")
}

func voiceRefusal(err error) string {
	switch {
	case errors.Is(err, errAttachmentSize):
		return voiceNotice("It is larger than 10 MiB")
	case errors.Is(err, errAttachmentSource):
		return voiceNotice("Pandbox could not verify the Telegram file")
	}
	return ""
}

func transcriptionNotice(err error) string {
	switch {
	case errors.Is(err, openai.ErrBusy):
		return voiceNotice("Another transcription is running")
	case errors.Is(err, openai.ErrNotConnected):
		return voiceNotice("OpenAI is not connected. Connect it in " + pandboxSettings)
	case errors.Is(err, openai.ErrKeyUnavailable):
		return voiceNotice("Pandbox could not read your OpenAI connection")
	}
	switch outcome, fact := openai.FailureFact(err); outcome {
	case openai.OutcomeKeyRejected:
		return voiceNotice(fact + ". Reconnect OpenAI in " + pandboxSettings)
	case openai.OutcomeRateLimited:
		return voiceNoticeWithRemedy(fact, "Wait a little, then resend the voice message or type it.")
	default:
		return voiceNotice(fact)
	}
}

// voiceNotice says that nothing was sent, why when it is known, and how to
// send it again.
func voiceNotice(reason string) string { return voiceNoticeWithRemedy(reason, resendVoice) }

func voiceNoticeWithRemedy(reason, remedy string) string {
	notice := "Pandbox could not transcribe this voice message. "
	if reason != "" {
		notice += reason + ". "
	}
	return notice + "Your message was not sent to the agent. " + remedy
}

// transcriptNotice is a bold title and the transcript as a code block, so a
// tap copies it, and whether it holds the whole transcript. A long transcript
// is shortened here only.
func transcriptNotice(text string) (formattedText, transcriptShown) {
	body, note, shown := text, "", fullTranscript
	if parts := splitText(text, maxTranscriptNotice); len(parts) > 1 {
		body = strings.TrimRightFunc(parts[0], unicode.IsSpace) + "…"
		note = "\n\nShortened here. Pandbox sends the full transcript to the agent."
		shown = shortenedTranscript
	}
	head := transcriptTitle + "\n"
	return formattedText{text: head + body + note, entities: []agentTextEntity{
		{Type: "bold", Length: textWidth(transcriptTitle)},
		{Type: "pre", Offset: textWidth(head), Length: textWidth(body)},
	}}, shown
}

// logTranscription records metadata only: never the key, audio or text.
func (w *worker) logTranscription(observation openai.Observation) {
	attrs := append([]slog.Attr{slog.String("event", "telegram_voice_transcription"), slog.Int64("bot_id", w.config.BotID)},
		observation.Attrs()...)
	w.service.deps.Logger.LogAttrs(context.WithoutCancel(w.ctx), observation.Level(), "Telegram voice transcription", attrs...)
}
