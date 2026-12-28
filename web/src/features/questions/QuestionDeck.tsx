import { useEffect, useLayoutEffect, useMemo, useRef, useState, type RefObject } from "react";
import { VisuallyHidden } from "@mantine/core";
import { useReducedMotion } from "@mantine/hooks";
import type { ClosedQuestion, Session } from "../../api";
import { Button } from "../../ui/Button";
import { useVoiceSnapshot } from "../voice/useVoice";
import { answerRoom, isYesNo } from "./answers";
import type { AnswerVoice } from "./AnswerField";
import { isFront } from "./CardFrame";
import { DeckCard, swipedChoice, type DeckCardProps } from "./DeckCard";
import { cardSelection } from "./cardSelection";
import { DisableSelectableButtons } from "./SelectableButton";
import { DeckFooter } from "./DeckFooter";
import { MergeCard } from "./MergeCard";
import { isMerge, type OpenCard } from "./mergeDecision";
import { isAnswer, keyOf, useQuestions } from "./questionsContext";
import { useDeckGestures, type Direction } from "./useDeckGestures";
import "./deck.css";

const leaveMs = 380;
/** Systems take two clicks for a double click up to half a second apart. */
const doubleClickMs = 600;
/** More cards than this are only counted. */
const shownBars = 12;
const scrollStep = 90;

const editable = "input, textarea, select, [contenteditable]";
// These use the arrow keys themselves.
const ownKeys = "[role=menu], [role=listbox], [role=dialog], [role=tablist], [role=radiogroup], [role=separator]";

export type DeckItem = { key: string; question: OpenCard; missed?: boolean; pending?: boolean };
type Leaving = { key: string; to: "left" | "right" | "up"; unfolded: boolean };

/** The open questions as a deck: one card at a time, answered or passed. */
export function QuestionDeck({ sessions, wanted, now, voice, onOpen, onAnswered }: {
  sessions: readonly Session[]; wanted?: number; now: number; voice?: AnswerVoice;
  onOpen: (session: Session) => void; onAnswered: () => void;
}) {
  const { list, missed, away, held, errors, drafts, answer, undo } = useQuestions();
  const reducedMotion = useReducedMotion();
  const root = useRef<HTMLDivElement>(null);
  const stage = useRef<HTMLDivElement>(null);
  const body = useRef<HTMLDivElement>(null);
  const [target, setTarget] = useState(wanted);
  const [selected, setSelected] = useState<string>();
  const [unfoldedKey, setUnfoldedKey] = useState<string>();
  const [leaving, setLeaving] = useState<Leaving>();
  const [widths, setWidths] = useState<ReadonlyMap<string, string>>(() => new Map());
  const [room, setRoom] = useState(0);
  const place = useRef(0);
  const decided = useRef(-Infinity);

  const [editing, setEditing] = useState<string>();
  const blockedUntil = useRef(0);
  const previousOrder = useRef<string[]>([]);
  const items = useMemo(() => {
    const deck: DeckItem[] = [
      ...missed.map(question => ({ key: `missed:${keyOf(question)}`, question, missed: true })),
      ...(list?.open ?? []).map(question => ({ key: keyOf(question), question })),
    ];
    for (const question of list?.pending ?? []) {
      const key = keyOf(question);
      if (!question.local && (editing === key || isAnswer(drafts.get(key)))) {
        // Keep the same keyed field mounted while another device decides.
        const at = previousOrder.current.indexOf(key);
        deck.splice(Math.max(0, at), 0, { key, question, pending: true });
      } else if (leaving?.key === key) deck.push({ key, question });
    }
    return deck;
  }, [list, missed, leaving, editing, drafts]);
  useLayoutEffect(() => { previousOrder.current = items.map(item => item.key); }, [items]);
  const cards = items.filter(item => item.pending || !away.has(item.key));
  // A card that left gives its place to the next one.
  const found = [cards.findIndex(item => target !== undefined && !item.missed && item.question.number === target),
    cards.findIndex(item => item.key === selected || item.key === `missed:${selected}`)].find(index => index >= 0);
  const index = found ?? Math.min(place.current, cards.length - 1);
  const current = cards[index];
  const currentKey = current?.key;
  const unfolded = currentKey !== undefined && unfoldedKey === currentKey;
  useLayoutEffect(() => {
    place.current = Math.max(0, index);
    setSelected(currentKey);
    if (target !== undefined && !current?.missed && current?.question.number === target) setTarget(undefined);
    // A card that comes back, after Undo or with a new commit, is folded.
    setUnfoldedKey(key => key === currentKey ? key : undefined);
  }, [index, currentKey, target, current?.missed, current?.question.number]);

  const phase = useVoiceSnapshot(voice?.controller)?.phase;
  const dictating = phase === "permission" || phase === "recording" || phase === "transcribing";
  const focusedField = () => {
    const active = document.activeElement;
    return active instanceof HTMLElement && root.current?.contains(active) && active.matches(editable) ? active : undefined;
  };
  const canPage = (direction: Direction) => !unfolded && !dictating && cards[index + direction] !== undefined;

  const select = (key?: string) => {
    setTarget(undefined);
    setSelected(key);
  };
  const page = (direction: Direction) => {
    if (canPage(direction)) select(cards[index + direction].key);
  };
  // The arrows and a swipe answer a yes/no question, the numbers any other
  // question. A merge request is decided only by its own buttons.
  const asked = current && !current.missed && !current.pending && !isMerge(current.question) ? current.question : undefined;
  const swipe = asked !== undefined && isYesNo(asked);
  const respond = (choice: number, text: string) => {
    const room = answerRoom(text);
    if (!current || current.missed || current.pending || Date.now() < blockedUntil.current || dictating || !choice && !text.trim() || room !== undefined && room < 0) return;
    decided.current = Date.now();
    if (!reducedMotion) setLeaving({ key: current.key, unfolded, to: !choice || !swipe ? "up" : choice === swipedChoice(1) ? "right" : "left" });
    select();
    answer(current.question, { choice, text });
  };
  const choose = (choice: number) => { if (current) respond(choice, drafts.get(current.key).text); };
  // A double click must not also answer the card that moves into the same spot.
  const press = (decide: () => void) => {
    if (Date.now() - decided.current >= doubleClickMs) decide();
  };
  const takeBack = async () => {
    const result = undo();
    const question = result instanceof Promise ? await result : result;
    if (!question) return;
    setLeaving(undefined);
    select(keyOf(question));
  };

  useEffect(() => {
    if (!leaving) return;
    const timer = window.setTimeout(() => setLeaving(undefined), leaveMs);
    return () => window.clearTimeout(timer);
  }, [leaving]);

  // The cards choose their width again when the space for them changes, or a
  // font that arrives late changes their text.
  useEffect(() => {
    const changed = () => setRoom(value => value + 1);
    const observer = typeof ResizeObserver === "undefined" ? undefined : new ResizeObserver(changed);
    if (stage.current) observer?.observe(stage.current);
    document.fonts?.addEventListener("loadingdone", changed);
    return () => {
      observer?.disconnect();
      document.fonts?.removeEventListener("loadingdone", changed);
    };
  }, []);

  // The page takes the focus of the link that opened it, so its keys work.
  useEffect(() => {
    if (!document.activeElement?.closest(`${editable}, ${ownKeys}`)) body.current?.focus({ preventScroll: true });
  }, []);

  // The next card takes the focus of the one that left, so a screen reader
  // reads on and the page keys scroll it.
  const previousKey = useRef(currentKey);
  useLayoutEffect(() => {
    if (previousKey.current === currentKey) return;
    // A list update replaced the selected card without a local answer or page turn.
    if (previousKey.current && previousKey.current === selected && !previousKey.current.startsWith("missed:")) {
      blockedUntil.current = Date.now() + doubleClickMs;
    }
    previousKey.current = currentKey;
    const active = document.activeElement;
    if (!active || active === document.body || stage.current?.contains(active)) body.current?.focus({ preventScroll: true });
  }, [currentKey, selected]);

  useDeckGestures(stage, {
    card: () => stage.current?.querySelector<HTMLElement>("[data-front]") ?? null,
    body: () => body.current,
    locked: () => dictating || focusedField() !== undefined,
    unfolded, canPage, page,
    swipe: swipe ? side => choose(swipedChoice(side)) : undefined,
  });

  const onKeyDown = (event: KeyboardEvent) => {
    if (event.defaultPrevented || event.isComposing || event.ctrlKey || event.metaKey || event.altKey || root.current?.closest("[inert]")) return;
    if (event.target instanceof Element && event.target.closest("[data-question-gallery]")) return;
    const field = focusedField();
    const arrow = event.key.startsWith("Arrow");
    if (arrow && event.shiftKey) return;
    if (!field && (arrow || event.key === "Escape")) {
      const selection = cardSelection(stage.current?.querySelector("[data-front]") ?? null);
      if (selection) {
        selection.removeAllRanges();
        event.preventDefault();
        return;
      }
    }
    if (event.key === "Escape") {
      if (event.repeat) return;
      if (field) field.blur();
      else if (held && !held.remote) takeBack();
      else return;
      event.preventDefault();
      return;
    }
    if (field || dictating || !current || event.target instanceof Element && event.target.closest(`${editable}, ${ownKeys}`)) return;
    const direction = event.key === "ArrowDown" ? 1 : event.key === "ArrowUp" ? -1 : 0;
    const side = event.key === "ArrowRight" ? 1 : event.key === "ArrowLeft" ? -1 : 0;
    // Outside the deck a key belongs to the button or link that has the focus.
    const elsewhere = event.target instanceof Element && !root.current?.contains(event.target) && event.target.closest("button, a, summary, [role=button]");
    const number = /^[1-9]$/.test(event.key) ? Number(event.key) : 0;
    if (direction) {
      if (unfolded) body.current?.scrollBy({ top: direction * scrollStep });
      else page(direction);
    } else if (event.repeat || !asked || elsewhere) return;
    else if (side && swipe) choose(swipedChoice(side));
    else if (number && !swipe && number <= asked.options.length) choose(number);
    else return;
    event.preventDefault();
  };
  const keyDown = useRef(onKeyDown);
  keyDown.current = onKeyDown;
  useEffect(() => {
    // Capture before the dialog consumes Escape and unmounts. On the last
    // image the focused Next button disappears, so the target can be body.
    let viewerOpen = false;
    const capture = () => {
      viewerOpen = Boolean(root.current?.querySelector("[data-gallery-open]"));
    };
    const listen = (event: KeyboardEvent) => { if (!viewerOpen) keyDown.current(event); };
    window.addEventListener("keydown", capture, true);
    window.addEventListener("keydown", listen);
    return () => {
      window.removeEventListener("keydown", capture, true);
      window.removeEventListener("keydown", listen);
    };
  }, []);

  const several = cards.length > 1;
  return <div className="deck" ref={root}>
    <VisuallyHidden><h1>Questions</h1></VisuallyHidden>
    <div className="deck-top">
      {several && <div className="deck-progress">
        {cards.length <= shownBars && <div className="deck-bars" aria-hidden="true">
          {cards.map(item => <i key={item.key} data-current={item.key === currentKey || undefined} />)}
        </div>}
        <span className="deck-count" aria-live="polite">{index + 1} of {cards.length}</span>
      </div>}
      <Button variant="link" className="deck-answered" onClick={onAnswered}>Answered</Button>
    </div>
    <div className="deck-stage" ref={stage}
      onKeyDownCapture={event => {
        // Keyboard activation and form submission are independent of the previous click.
        if (event.key === "Enter" || event.key === " ") decided.current = -Infinity;
      }}
      onFocusCapture={event => { if (event.target.matches(editable)) setEditing(currentKey); }}
      onBlurCapture={event => { if (event.target.matches(editable)) setEditing(undefined); }}>
      {!current && <div className="deck-done">
        <strong>All decided</strong>
        <p>New questions appear here on their own.</p>
        <Button variant="secondary" onClick={onAnswered}>See the answered ones</Button>
      </div>}
      {items.map(item => {
        const gone = leaving?.key === item.key ? leaving.to : undefined;
        const position = cards.indexOf(item) - index;
        if (!gone && (!item.pending && away.has(item.key) || position < -1 || position > 2)) return null;
        const session = sessions.find(session => session.id === item.question.session_id);
        return <DeckSlot key={item.key} body={body} question={item.question} missed={item.missed} pending={item.pending}
          outcome={item.missed ? list?.closed.find(other => keyOf(other) === keyOf(item.question)) : undefined}
          position={{ place: gone ? 0 : position, leaving: gone, unfolded: gone ? Boolean(leaving?.unfolded) : unfoldedKey === item.key, now, onOpenChat: session && (() => onOpen(session)) }}
          // A wide card must not stick out behind a narrow one.
          width={widths.get(!gone && position > 0 && currentKey ? currentKey : item.key)} room={room}
          onWidth={width => setWidths(previous => previous.get(item.key) === width ? previous : new Map(previous).set(item.key, width))}
          onUnfold={open => setUnfoldedKey(open ? item.key : undefined)} disabled={dictating || Boolean(item.pending)} error={item.pending ? undefined : errors.get(item.key)?.message} voice={voice}
          onChoose={choice => press(() => choose(choice))} onSend={text => press(() => respond(0, text))}
          onRetry={() => press(() => { const draft = drafts.get(item.key); respond(draft.choice, draft.text); })} />;
      })}
      {several && <div className="deck-steps">
        <button type="button" aria-label="Previous question" disabled={!canPage(-1)} onClick={() => page(-1)}>↑</button>
        <button type="button" aria-label="Next question" disabled={!canPage(1)} onClick={() => page(1)}>↓</button>
      </div>}
    </div>
    <DeckFooter cards={cards} currentKey={currentKey} dictating={dictating} onUndo={takeBack} onShow={select}>
      {current?.pending && <p role="status">Answer pending on another device</p>}
      {current?.missed && list?.closed.some(item => keyOf(item) === keyOf(current.question) && item.state === "answered") &&
        <p role="status">Answered on another device</p>}
      {current && !current.missed && !current.pending && <p className="deck-keys" aria-hidden="true">
        {!asked ? null : swipe ? <><kbd>←</kbd> No <kbd>→</kbd> Yes</> : <><kbd>1</kbd>–<kbd>{asked.options.length}</kbd> choose</>}
        {several && <span><kbd>↑</kbd><kbd>↓</kbd> browse</span>}
      </p>}
    </DeckFooter>
  </div>;
}

/** Gives the front card the deck's reference to its scrolling part. */
function DeckSlot({ body, question, outcome, ...card }: Omit<DeckCardProps, "body"> & {
  body: RefObject<HTMLDivElement | null>; question: OpenCard; outcome?: ClosedQuestion;
}) {
  const own = useRef<HTMLDivElement>(null);
  const front = isFront(card.position);
  useLayoutEffect(() => { if (front) body.current = own.current; }, [front, body]);
  return isMerge(question) ? <fieldset disabled={card.pending} style={{ display: "contents" }}>
    <DisableSelectableButtons value={Boolean(card.pending)}>
      <MergeCard {...card} question={question} body={own} />
    </DisableSelectableButtons>
  </fieldset>
    : <DeckCard {...card} question={question} outcome={outcome} body={own} />;
}
