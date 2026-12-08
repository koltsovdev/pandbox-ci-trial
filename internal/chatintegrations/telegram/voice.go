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
	// transcriptNotDelivered follows a delivery refusal after a transcript.
	transcriptNotDelivered = "The transcript above was not sent. Copy it from the Transcript reply to send it as text."
)

var errVoiceUnavailable = errors.New("could not read the owner's OpenAI connection")

// VoiceTranscription transcribes with the owner's OpenAI connection under the
// admission shared with the web composer. The key stays inside it; the audio
// and the text are never stored or logged here.
type VoiceTranscription interface {
	Connected(ctx context.Context, ownerID string) (bool, error)
	Transcribe(ctx context.Context, ownerID string, audio openai.Audio) (openai.Transcript, error)
}

// voiceResult is a finished transcription: text for the agent, or one notice
// that says why nothing was sent.
type voiceResult struct {
	text   string
	notice string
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
	return voiceResult{text: strings.TrimSpace(transcript.Text)}, nil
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
	w.replyToInputWithEntities(ctx, r, source, input, transcriptNotice(result.text))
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
		return voiceNotice("OpenAI is not connected. Connect it in Settings")
	case errors.Is(err, openai.ErrKeyUnavailable):
		return voiceNotice("Pandbox could not read your OpenAI connection")
	}
	return voiceNotice(openai.FailureMessage(err))
}

func voiceNotice(reason string) string {
	return "Pandbox could not transcribe this voice message. " + reason +
		". Your message was not sent to the agent. Resend the voice message or type it."
}

// transcriptNotice is a bold title and the transcript as a code block, so a
// tap copies it. A long transcript is shortened here only.
func transcriptNotice(text string) formattedText {
	body := text
	note := ""
	if parts := splitText(text, maxTranscriptNotice); len(parts) > 1 {
		body = strings.TrimRightFunc(parts[0], unicode.IsSpace) + "…"
		note = "\n\nShortened here. Pandbox sends the full transcript to the agent."
	}
	head := transcriptTitle + "\n"
	return formattedText{text: head + body + note, entities: []agentTextEntity{
		{Type: "bold", Length: textWidth(transcriptTitle)},
		{Type: "pre", Offset: textWidth(head), Length: textWidth(body)},
	}}
}

// logTranscription records metadata only: never the key, audio or text.
func (w *worker) logTranscription(observation openai.Observation) {
	attrs := append([]slog.Attr{slog.String("event", "telegram_voice_transcription"), slog.Int64("bot_id", w.config.BotID)},
		observation.Attrs()...)
	w.service.deps.Logger.LogAttrs(context.WithoutCancel(w.ctx), observation.Level(), "Telegram voice transcription", attrs...)
}
