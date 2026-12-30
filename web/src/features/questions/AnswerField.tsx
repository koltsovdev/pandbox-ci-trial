import { useCallback, useLayoutEffect, useRef } from "react";
import { formatCount } from "../../ui/formatNumber";
import { ComposerField } from "../conversationHistory/ComposerField";
import type { VoiceController } from "../voice/voiceController";
import { voiceAvailability } from "../voice/voiceSupport";
import type { VoiceResult } from "../voice/voiceTypes";
import { answerRoom } from "./answers";
import type { OpenCard } from "./mergeDecision";
import { keyOf, questionRef, useDraft, useQuestions } from "./questionsContext";

export type AnswerVoice = { controller: VoiceController; openai: boolean };

/** The user's own answer, or a comment on the option pressed next. */
export function AnswerField({ question, label, placeholder = label, active, pending, voice, onSend }: {
  question: OpenCard; label: string; placeholder?: string; active: boolean; pending?: boolean; voice?: AnswerVoice; onSend: (text: string) => void;
}) {
  const { drafts, list } = useQuestions();
  const [draft, setDraft] = useDraft(questionRef(question));
  const key = keyOf(question);
  const shown = useRef(false);
  useLayoutEffect(() => {
    shown.current = active;
    return () => { shown.current = false; };
  }, [active]);
  const append = useCallback((transcript: string) => {
    if (!shown.current) return false;
    const current = drafts.get(key);
    drafts.set(key, { ...current, text: current.text ? `${current.text}\n${transcript}` : transcript });
    return true;
  }, [drafts, key]);

  const room = answerRoom(draft.text, list?.answerMaxChars);
  const tooLong = room !== undefined && room < 0;
  const terminalId = `question:${key}`;
  const canInsert = (result: VoiceResult) => active && result.conversation === true && result.terminalId === terminalId;
  return <div className="deck-field" data-own-gestures>
    <ComposerField label={label} placeholder={placeholder} value={draft.text}
      onChange={text => setDraft({ ...draft, text })}
      onSend={() => onSend(draft.text)} canSend={!pending && Boolean(draft.text.trim()) && !tooLong}
      status={room !== undefined && <small className="deck-room" data-tone={tooLong ? "danger" : undefined} role="status">
        {tooLong ? `Too long by about ${formatCount(-room, "character")}.` : `About ${formatCount(room, "character")} left.`}
      </small>}
      voice={active && voice?.openai ? {
        controller: voice.controller,
        availability: voiceAvailability(true),
        capture: () => {
          // A transcript belongs to this card and to the text it was dictated after.
          const revision = drafts.revision(key);
          return { terminalId, resource: key, conversation: true, holdFocus: () => () => {},
            paste: transcript => drafts.revision(key) === revision && append(transcript) };
        },
        canInsert,
        insert: result => transcript => canInsert(result) && append(transcript),
      } : undefined} />
  </div>;
}
