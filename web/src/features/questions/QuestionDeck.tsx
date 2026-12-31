import { useEffect, useLayoutEffect, useMemo, useRef, useState, type RefObject } from "react";
import { VisuallyHidden } from "@mantine/core";
import { useReducedMotion } from "@mantine/hooks";
import type { ClosedQuestion, QuestionAction, Session } from "../../api";
import { Button } from "../../ui/Button";
import { useVoiceSnapshot } from "../voice/useVoice";
import { answerRoom, isYesNo } from "./answers";
import type { AnswerVoice } from "./AnswerField";
import { offersBranch, type BranchBox } from "./branchBox";
import { isFront } from "./CardFrame";
import { DeckCard, swipedChoice, type DeckCardProps } from "./DeckCard";
import { cardSelection } from "./cardSelection";
import { DeckFooter } from "./DeckFooter";
import { DeckNotice, type DeletionOutcome } from "./DeckNotice";
import { MergeCard } from "./MergeCard";
import { actionAnswer, branchKey, decisionName, isMerge, isWaiting, mergeAndDeleteChoice, mergeChoice, mergeLabels, type OpenCard } from "./mergeDecision";
import { isAnswer, keyOf, matchesAnswer, useQuestions } from "./questionsContext";
import { useDeckGestures, type Direction } from "./useDeckGestures";
import "./deck.css";

const leaveMs = 380;
/** Systems take two clicks for a double click up to half a second apart. */
const doubleClickMs = 600;
/** More cards than this are only counted. */
const shownBars = 12;
const scrollStep = 90;

const answerInput = ".deck-field textarea";
// The box of a merge request takes no text, so the keys of the deck keep working on it.
const editable = "input:not([data-branch]), textarea, select, [contenteditable]";
// These use the arrow keys themselves.
const ownKeys = "[role=menu], [role=listbox], [role=dialog], [role=tablist], [role=radiogroup], [role=separator]";

// A single line has nowhere to move vertically. Wrapped lines behave like explicit newlines.
function canLeaveAnswer(field: HTMLTextAreaElement, direction: Direction) {
  const { value, selectionStart, selectionEnd } = field;
  if (selectionStart !== selectionEnd) return false;
  if (selectionStart === (direction < 0 ? 0 : value.length)) return true;
  if (value.includes("\n")) return false;
  const style = getComputedStyle(field);
  const oneLine = parseFloat(style.lineHeight) + parseFloat(style.paddingTop) + parseFloat(style.paddingBottom);
  return !Number.isFinite(oneLine) || field.scrollHeight <= oneLine + 1;
}

export type DeckItem = { key: string; question: OpenCard; missed?: boolean; pending?: QuestionAction };
type Leaving = { key: string; to: "left" | "right" | "up"; unfolded: boolean };

/** The open questions as a deck: one card at a time, answered or passed. */
export function QuestionDeck({ sessions, wanted, now, voice, deletion, onOpen, onAnswered }: {
  sessions: readonly Session[]; wanted?: number; now: number; voice?: AnswerVoice; deletion?: DeletionOutcome;
  onOpen: (session: Session) => void; onAnswered: () => void;
}) {
  const { list, missed, away, held, waiting, errors, drafts, answer, undo, deletesBranch, turnBranch } = useQuestions();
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
  const pointerClick = useRef(false);
  const lastClick = useRef(-Infinity);

  const [editing, setEditing] = useState<string>();
  // A browser blur (for example, when a card disappears) is not an intentional end to typing.
  const typing = useRef(false);
  const blockedUntil = useRef(0);
  const previousOrder = useRef<string[]>([]);
  const items = useMemo(() => {
    const deck: DeckItem[] = [
      ...missed.map(question => ({ key: `missed:${keyOf(question)}`, question, missed: true })),
      ...(list?.open ?? []).map(question => ({ key: keyOf(question), question })),
    ];
    for (const question of list?.pending ?? []) {
      const key = keyOf(question);
      const { action } = question;
      const draft = drafts.get(key);
      const writing = isAnswer(draft) && ((action.state !== "executing" && !isWaiting(action)) || !matchesAnswer(draft, actionAnswer(action)));
      if (action.state === "checking" || (!question.local && (editing === key || writing))) {
        // Keep the same keyed field mounted while another device decides.
        const at = previousOrder.current.indexOf(key);
        deck.splice(Math.max(0, at), 0, { key, question, pending: question.action });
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
    if (!canPage(direction)) return;
    typing.current = false;
    select(cards[index + direction].key);
  };
  const open = current && !current.missed && !current.pending ? current.question : undefined;
  const asked = open && !isMerge(open) ? open : undefined;
  const merge = open && isMerge(open) && open.merge.can_decide ? open.merge : undefined;
  const swipe = asked !== undefined && isYesNo(asked);
  // What the user sees is what happens: once its card is in front, the box
  // moves only by hand, whatever another device or a new list says.
  const [shownBox, setShownBox] = useState<BranchBox & { key: string }>();
  const boxCard = current && !current.missed && isMerge(current.question) ? current.question : undefined;
  if (shownBox?.key !== (boxCard && currentKey)) {
    setShownBox(boxCard && currentKey ? { key: currentKey, offered: offersBranch(boxCard), on: deletesBranch(boxCard) } : undefined);
  } else if (boxCard && shownBox?.offered && !shownBox.gone && !offersBranch(boxCard)) {
    // The box does not come back to this card: only a person turns it on.
    setShownBox({ ...shownBox, on: false, gone: true });
  }
  const box = merge && shownBox?.offered && !shownBox.gone ? shownBox : undefined;
  const choices = merge ? mergeChoice : !swipe && asked ? asked.options.length : 0;
  // A run of numbered answers must not decide a newly exposed or revised merge request.
  const mergeKeysFrom = useRef(0);
  useLayoutEffect(() => {
    mergeKeysFrom.current = Date.now() + doubleClickMs;
  }, [currentKey, merge?.sha, merge?.target_branch]);
  // Merge says whether the branch goes too, and new words have to stand for a
  // moment first: 3 and 2 pressed at once must not delete a branch.
  const deletes = Boolean(shownBox?.offered && shownBox.on);
  const mergeFrom = useRef(0);
  const words = useRef<{ key?: string; deletes: boolean }>(undefined);
  useLayoutEffect(() => {
    if (words.current?.key !== currentKey) mergeFrom.current = 0;
    else if (words.current?.deletes !== deletes) mergeFrom.current = Date.now() + doubleClickMs;
    words.current = { key: currentKey, deletes };
  }, [currentKey, deletes]);
  const respond = (choice: number, text: string, retry?: () => void) => {
    const room = answerRoom(text, list?.answerMaxChars);
    if (!current || current.missed || current.pending || Date.now() < blockedUntil.current || dictating || !choice && !text.trim() || room !== undefined && room < 0) return false;
    typing.current = false;
    if (!reducedMotion) setLeaving({ key: current.key, unfolded, to: !choice || !swipe ? "up" : choice === swipedChoice(1) ? "right" : "left" });
    select();
    if (retry) retry();
    else answer(current.question, { choice, text });
    return true;
  };
  const choose = (choice: number) => Boolean(current && !(merge && choice === mergeChoice && Date.now() < mergeFrom.current) &&
    respond(merge && choice === mergeChoice && box?.on ? mergeAndDeleteChoice : choice, drafts.get(current.key).text));
  // The key leaves the focus where it was, so a screen reader hears the new words
  // on Merge. A box turned by itself says its own state.
  const [said, setSaid] = useState<{ key?: string; words?: string }>();
  if (said && (!box || said.key !== currentKey)) setSaid(undefined);
  const turn = (on: boolean, byKey = false) => {
    if (!box || !open || !isMerge(open) || dictating || Date.now() < blockedUntil.current) return;
    setShownBox({ ...box, on });
    turnBranch(open, on);
    setSaid(byKey ? { key: currentKey, words: decisionName(on ? mergeAndDeleteChoice : mergeChoice) } : undefined);
  };
  // A double click must not also answer the card that moves into the same spot.
  const press = (decide: () => boolean) => {
    if (pointerClick.current && Date.now() - lastClick.current < doubleClickMs) return;
    if (decide() && pointerClick.current) lastClick.current = Date.now();
  };
  const showRestored = (question?: OpenCard) => {
    if (!question || focusedField()) return;
    setLeaving(undefined);
    select(keyOf(question));
  };
  const takeBack = async (cancel = undo) => showRestored(await cancel());

  // The list may confirm our Undo before the HTTP response arrives.
  const previousWaiting = useRef(waiting);
  useLayoutEffect(() => {
    const previous = previousWaiting.current;
    previousWaiting.current = waiting;
    for (const item of previous) {
      if (!item.undoing) continue;
      const restored = list?.open.find(question => keyOf(question) === item.key);
      const action = restored?.last_action;
      if (action?.state === "cancelled" && action.action_id === item.actionId) showRestored(restored);
    }
  }, [list, waiting]);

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

  // After paging, repeats of the same press go to the new card instead of the field.
  const fieldArrow = useRef("");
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
    if (dictating || !current) return;
    const direction = event.key === "ArrowDown" ? 1 : event.key === "ArrowUp" ? -1 : 0;
    if (!event.repeat) fieldArrow.current = "";
    if (direction && fieldArrow.current === event.key) return;
    if (field) {
      if (direction && !event.repeat && canPage(direction) && field instanceof HTMLTextAreaElement &&
        field.closest(".deck-field") && canLeaveAnswer(field, direction)) {
        fieldArrow.current = event.key;
        event.preventDefault();
        page(direction);
      }
      return;
    }
    if (event.target instanceof Element && event.target.closest(`${editable}, ${ownKeys}`)) return;
    const side = event.key === "ArrowRight" ? 1 : event.key === "ArrowLeft" ? -1 : 0;
    // Outside the deck a key belongs to the button or link that has the focus.
    const elsewhere = event.target instanceof Element && !root.current?.contains(event.target) && event.target.closest("button, a, summary, [role=button]");
    const number = /^[1-9]$/.test(event.key) ? Number(event.key) : 0;
    if (direction) {
      if (unfolded) body.current?.scrollBy({ top: direction * scrollStep });
      else page(direction);
    } else if (event.repeat || elsewhere || typing.current) return;
    else if (side && swipe) choose(swipedChoice(side));
    else if (number && (number <= choices || box && number === branchKey) && (!merge || !event.shiftKey && Date.now() >= mergeKeysFrom.current)) {
      if (merge && number === branchKey) turn(!box?.on, true);
      else choose(number);
    }
    else return;
    event.preventDefault();
  };
  const keyDown = useRef(onKeyDown);
  keyDown.current = onKeyDown;
  useEffect(() => {
    // Capture before the dialog consumes Escape and unmounts. On the last
    // image the focused Next button disappears, so the target can be body.
    let viewerOpen = false;
    const pointerDown = (event: PointerEvent) => {
      if (!(event.target instanceof Element && event.target.matches(answerInput))) typing.current = false;
    };
    const capture = (event: KeyboardEvent) => {
      if (event.key === "Escape" || event.key === "Tab") typing.current = false;
      else if (event.target instanceof Element && event.target.matches(answerInput)) typing.current = true;
      viewerOpen = Boolean(root.current?.querySelector("[data-gallery-open]"));
    };
    const listen = (event: KeyboardEvent) => { if (!viewerOpen) keyDown.current(event); };
    window.addEventListener("pointerdown", pointerDown, true);
    window.addEventListener("keydown", capture, true);
    window.addEventListener("keydown", listen);
    return () => {
      window.removeEventListener("pointerdown", pointerDown, true);
      window.removeEventListener("keydown", capture, true);
      window.removeEventListener("keydown", listen);
    };
  }, []);

  const several = cards.length > 1;
  return <div className="deck" ref={root}>
    <VisuallyHidden><h1>Questions</h1></VisuallyHidden>
    <VisuallyHidden data-merge-words aria-live="polite">{said?.words}</VisuallyHidden>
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
      onClickCapture={event => { pointerClick.current = event.detail > 0; }}
      onKeyDownCapture={() => { pointerClick.current = false; }}
      onFocusCapture={event => {
        if (event.target.matches(answerInput)) typing.current = true;
        if (event.target.matches(editable)) { setTarget(undefined); setEditing(currentKey); }
      }}
      onInputCapture={event => { if (event.target instanceof Element && event.target.matches(answerInput)) typing.current = true; }}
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
        const error = item.pending ? undefined : errors.get(item.key);
        const check = error?.check;
        const merge = isMerge(item.question) ? item.question.merge : undefined;
        const changed = check && merge && (check.sha !== merge.sha || check.target_branch !== merge.target_branch);
        const retry = () => {
          const value = check?.answer ?? drafts.get(item.key);
          return respond(value.choice, value.text, check?.retry);
        };
        return <DeckSlot key={item.key} body={body} question={item.question} missed={item.missed} pending={item.pending}
          outcome={item.missed ? list?.closed.find(other => keyOf(other) === keyOf(item.question)) : undefined}
          position={{ place: gone ? 0 : position, leaving: gone, unfolded: gone ? Boolean(leaving?.unfolded) : unfoldedKey === item.key, now, onOpenChat: session && (() => onOpen(session)) }}
          // A wide card must not stick out behind a narrow one.
          width={widths.get(!gone && position > 0 && currentKey ? currentKey : item.key)} room={room}
          onWidth={width => setWidths(previous => previous.get(item.key) === width ? previous : new Map(previous).set(item.key, width))}
          onUnfold={open => setUnfoldedKey(open ? item.key : undefined)} disabled={dictating || Boolean(item.pending)}
          error={changed ? `The ${mergeLabels(merge.host).request.toLowerCase()} changed. Review it and decide again.` : error?.message} voice={voice}
          box={isMerge(item.question) ? !gone && position === 0 && shownBox?.key === item.key ? shownBox
            : { offered: offersBranch(item.question), on: deletesBranch(item.question) } : undefined}
          onTurn={on => press(() => { turn(on); return false; })}
          onChoose={choice => press(() => choose(choice))} onSend={text => press(() => respond(0, text))}
          onRetry={!merge || (check && !changed) ? () => press(retry) : undefined} />;
      })}
      {several && <div className="deck-steps">
        <button type="button" aria-label="Previous question" disabled={!canPage(-1)} onClick={() => page(-1)}>↑</button>
        <button type="button" aria-label="Next question" disabled={!canPage(1)} onClick={() => page(1)}>↓</button>
      </div>}
    </div>
    <DeckFooter cards={cards} currentKey={currentKey} dictating={dictating} onUndo={takeBack} onShow={select}>
      <DeckNotice pending={current?.pending?.kind === "answer"} deletion={deletion} dictating={dictating} onOpen={onOpen}
        answered={current?.missed && list?.closed.some(item => keyOf(item) === keyOf(current.question) && item.state === "answered") ? currentKey : undefined}>
        {current && !current.missed && !current.pending && <p className="deck-keys" aria-hidden="true">
          {swipe ? <><kbd>←</kbd> No <kbd>→</kbd> Yes</> : choices > 0 && <><kbd>1</kbd>–<kbd>{choices}</kbd> choose</>}
          {box && <span><kbd>{branchKey}</kbd> delete branch</span>}
          {several && <span><kbd>↑</kbd><kbd>↓</kbd> browse</span>}
        </p>}
      </DeckNotice>
    </DeckFooter>
  </div>;
}

const noBox: BranchBox = { offered: false, on: false };

/** Gives the front card the deck's reference to its scrolling part. */
function DeckSlot({ body, question, outcome, box = noBox, onTurn, ...card }: Omit<DeckCardProps, "body"> & {
  body: RefObject<HTMLDivElement | null>; question: OpenCard; outcome?: ClosedQuestion; box?: BranchBox; onTurn: (on: boolean) => void;
}) {
  const own = useRef<HTMLDivElement>(null);
  const front = isFront(card.position);
  useLayoutEffect(() => { if (front) body.current = own.current; }, [front, body]);
  return isMerge(question) ? <MergeCard {...card} question={question} box={box} onTurn={onTurn} body={own} />
    : <DeckCard {...card} question={question} outcome={outcome} body={own} />;
}
