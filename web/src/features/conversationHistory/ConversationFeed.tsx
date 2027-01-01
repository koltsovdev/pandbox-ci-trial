import { defaultRangeExtractor, observeElementRect, useVirtualizer, type Range } from "@tanstack/react-virtual";
import { useCallback, useEffect, useEffectEvent, useLayoutEffect, useMemo, useRef, useState, useSyncExternalStore, type CSSProperties } from "react";
import { AGENTS, isAgentKind } from "../../agents";
import { Button } from "../../ui/Button";
import { DateTime, useDateTime } from "../../ui/DateTime";
import { JumpToLatest } from "../../ui/JumpToLatest";
import { openedAgain } from "../unread/unread";
import { messageFrom, messagesIn, placeInset, stepTo, unreadBelow } from "../unread/unreadPlace";
import { useReadReceipt } from "../unread/useReadReceipt";
import { useOwnerAvatar } from "../account/OwnerAvatarProvider";
import { OriginalDialog, type Original } from "./AnswerBody";
import { lastSavedSeq, useFeedOpenShown } from "./feedOpenTiming";
import { historyReason, useHistorySettledObservation } from "./historySettled";
import { HistoryRowContent } from "./HistoryRow";
import type { ConversationOutbox } from "./outbox";
import { answersQuestion, filterFeed, projectFeed, withPendingRows, type FeedPost } from "./projectFeed";
import type { HistorySource } from "./messageFilterCategories";
import type { ConversationParticipant } from "./types";
import type { useConversationHistory } from "./useConversationHistory";

const maxEmptyOlderPages = 3;
const maxUnchangedOlderPages = 8;
const nearTopPixels = 180;
const nearBottomPixels = 100;

export function ConversationFeed({ sandbox, active, conversationID, emptyMessage, problem, state, participants, hidden, unread, firstUnread, outbox, composerOverlay }: {
  sandbox: string; active: boolean; conversationID?: string; emptyMessage?: string; problem?: boolean;
  state: ReturnType<typeof useConversationHistory>; participants?: ConversationParticipant[]; hidden: ReadonlySet<HistorySource>;
  /** This conversation has unread messages in the session list. */
  unread?: boolean;
  /** The `seq` of the first of them, from servers that name it. */
  firstUnread?: number;
  outbox?: ConversationOutbox;
  composerOverlay: HTMLDivElement | null;
}) {
  const ownerAvatar = useOwnerAvatar(Boolean(conversationID));
  return <section className="conversation-feed" aria-label="Conversation history">
    {problem && <div className="history-notice" role="alert">Conversations could not be loaded. Retrying…</div>}
    {conversationID
      ? <ConversationTimeline key={conversationID} conversationID={conversationID} state={state} sandbox={sandbox} active={active}
          participants={participants} hidden={hidden} ownerAvatar={ownerAvatar} unread={unread} firstUnread={firstUnread} outbox={outbox} composerOverlay={composerOverlay} />
      : emptyMessage
        ? <p className="history-muted">{emptyMessage}</p>
        : !problem && <p className="history-muted" role="status">Loading conversation…</p>}
  </section>;
}

const noOutbox = { subscribe: () => () => {}, getSnapshot: () => emptyOutbox };
const emptyOutbox = { draft: "", draftAttachments: [], sends: [], aliases: new Map<string, string>() };

function ConversationTimeline({ conversationID, state, sandbox, active, participants, ownerAvatar, hidden, unread, firstUnread, outbox, composerOverlay }: {
  conversationID: string; state: ReturnType<typeof useConversationHistory>; sandbox: string; active: boolean;
  participants?: ConversationParticipant[]; ownerAvatar?: string; hidden: ReadonlySet<HistorySource>; unread?: boolean; firstUnread?: number; outbox?: ConversationOutbox;
  composerOverlay: HTMLDivElement | null;
}) {
  const [expandedSections, setExpandedSections] = useState<Set<string>>(() => new Set());
  const [expandedCard, setExpandedCard] = useState<string>();
  const [original, setOriginal] = useState<Original>();
  const [focused, setFocused] = useState<string>();
  const [showJump, setShowJump] = useState(false);
  const [seenThrough, setSeenThrough] = useState(0);
  // The place the feed is going to: where the chat opens, an unread message, or the end. Until it is
  // there nothing follows the end and nothing counts as read. The owner's own scrolling ends it.
  const [seek, setSeek] = useState<{ from?: number; opening?: boolean } | undefined>({ opening: true });
  const [failedJump, setFailedJump] = useState<{ from?: number }>();
  // At a message close to the end the feed stays: it follows new rows only from the end itself.
  const [pinned, setPinned] = useState(false);
  const [read, setRead] = useState(0);
  const [olderBatch, setOlderBatch] = useState<{ height?: number; posts?: number; unchanged: number }>({ unchanged: 0 });
  const viewport = useRef<HTMLDivElement>(null);
  const initialScroll = useRef(false);
  const nearEnd = pinned ? 1 : nearBottomPixels;
  const follow = useRef(nearBottomPixels);
  useLayoutEffect(() => { follow.current = seek || state.newer ? -1 : nearEnd; });
  const [inset, setInset] = useState({ height: 0, follow: false });
  useLayoutEffect(() => {
    const measure = () => {
      const height = composerOverlay?.getBoundingClientRect().height ?? 0;
      const element = viewport.current;
      // Read the old end position before paddingEnd changes the scroll height.
      const atEnd = Boolean(element && element.scrollHeight - element.clientHeight - element.scrollTop <= follow.current);
      setInset(previous => previous.height === height ? previous : { height, follow: atEnd });
    };
    measure();
    if (!composerOverlay || typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(measure);
    observer.observe(composerOverlay, { box: "border-box" });
    return () => observer.disconnect();
  }, [composerOverlay]);
  const olderRequest = useRef<{ before: number; height: number; posts: number } | undefined>(undefined);
  const touchStart = useRef<number | undefined>(undefined);
  // Without a row key, follow the end as the new rows are measured.
  const olderAnchor = useRef<{ before: number; key?: string; offset?: number } | undefined>(undefined);

  const agents = new Map((participants ?? []).flatMap(({ role, agent }) =>
    isAgentKind(agent.kind) ? [[role, AGENTS[agent.kind].label] as const] : []));
  const pair = Boolean(participants?.some(participant => participant.role === "peer"));
  const behind = state.forwardError || state.streamClosed || state.reconnecting;
  const live = active && !state.newer && (behind ? "reconnecting" : true);
  const posts = useMemo(() => projectFeed(state.history?.events ?? [], state.history?.anchors, state.history?.edges,
    live, state.history?.receivedAt), [state.history, live]);
  const { sends, aliases } = useSyncExternalStore((outbox ?? noOutbox).subscribe, (outbox ?? noOutbox).getSnapshot);
  const events = state.history?.events;
  const rows = useMemo(() => withPendingRows(filterFeed(posts, hidden), events ?? [], conversationID,
    { sends, aliases, retry: key => outbox?.retry(key), restore: key => outbox?.restore(key) }, !hidden.has("input") && !state.newer),
  [posts, hidden, events, conversationID, sends, aliases, outbox, state.newer]);
  // The history took these sends over: the outbox forgets them before paint.
  useLayoutEffect(() => { if (events) outbox?.reconcile(events); }, [outbox, events]);
  const { formatDateTime } = useDateTime();
  const entries = useMemo(() => {
    type Post = { key: string; row: FeedPost; position: number; paired?: boolean };
    const items: ({ key: string; date: string } | Post)[] = [];
    let question: Post | undefined;
    let day = "";
    for (const [index, row] of rows.entries()) {
      const label = formatDateTime(row.event.at, { style: "calendar-day" });
      if (label !== day && label !== "—") {
        items.push({ key: `day:${row.key}`, date: row.event.at });
        question = undefined;
      }
      day = label;
      const item: Post = { key: row.key, row, position: index + 1 };
      items.push(item);
      // The temporary Thinking bubble disappears on its own.
      if (row.live && row.key === `${conversationID}:live:${row.live.role}`) continue;
      if (question && answersQuestion(question.row, row)) question.paired = item.paired = true;
      question = !row.hideBody && row.event.type === "user.question" ? item : undefined;
    }
    return items;
  }, [rows, formatDateTime, conversationID]);
  const itemKey = useCallback((index: number) => entries[index].key, [entries]);
  const rangeExtractor = useCallback((range: Range) => {
    const indexes = defaultRangeExtractor(range);
    if (!focused) return indexes;
    const index = entries.findIndex(entry => entry.key === focused);
    return index < 0 || indexes.includes(index) ? indexes : [...indexes, index].sort((a, b) => a - b);
  }, [focused, entries]);

  const virtual = useVirtualizer({
    count: entries.length,
    getScrollElement: () => viewport.current,
    getItemKey: itemKey,
    rangeExtractor,
    estimateSize: index => "date" in entries[index] ? 32 : 72,
    overscan: 6,
    paddingEnd: inset.height,
    scrollPaddingStart: placeInset,
    scrollPaddingEnd: inset.height,
    anchorTo: "end",
    followOnAppend: seek || state.newer ? false : "instant",
    scrollEndThreshold: seek || state.newer ? -1 : nearEnd,
    observeElementRect: (instance, update) => {
      let previousHeight: number | undefined;
      return observeElementRect(instance, rect => {
        // Measure the old viewport before the composer or a notice resizes it.
        const atEnd = previousHeight !== undefined && rect.height !== previousHeight &&
          instance.getTotalSize() - (instance.scrollOffset ?? 0) - previousHeight <= follow.current;
        previousHeight = rect.height;
        update(rect);
        if (atEnd) instance.scrollToEnd({ behavior: "instant" });
      });
    },
    onChange: instance => {
      setShowJump(initialScroll.current && !instance.isAtEnd(nearEnd));
      if (pinned && instance.isAtEnd(1)) setPinned(false);
    },
  });

  useLayoutEffect(() => {
    if (inset.follow && initialScroll.current) virtual.scrollToEnd({ behavior: "instant" });
  }, [inset, virtual]);

  function loaded(from?: number) {
    const first = events?.[0]?.seq ?? 0;
    const last = events?.at(-1)?.seq ?? 0;
    return from === undefined ? !state.newer
      : (from >= first || !state.history?.older) && (from <= last || !state.newer);
  }
  if (failedJump && loaded(failedJump.from)) setFailedJump(undefined);

  function goTo(from?: number) {
    setFailedJump(undefined);
    olderAnchor.current = undefined;
    if (loaded(from)) setSeek({ from });
    else void state.open(from).then(opened => {
      if (opened) setSeek({ from });
      else if (opened === false) setFailedJump({ from });
    });
  }

  // A new send shows its row: the feed follows it to the end.
  const sent = useRef(sends.length);
  const followSend = useEffectEvent(() => goTo());
  useLayoutEffect(() => {
    const grew = sends.length > sent.current;
    sent.current = sends.length;
    if (grew && initialScroll.current) followSend();
  }, [sends.length]);
  const openAgain = useEffectEvent(() => { if (firstUnread !== undefined) goTo(firstUnread); });
  useEffect(() => openedAgain.listen(sandbox, () => openAgain()), [sandbox]);

  // Runs on every render until the feed is at its place: pages arrive and rows get their real heights.
  const inside = useRef<number>(undefined);
  useLayoutEffect(() => {
    if (!seek) return;
    const from = seek.opening ? state.openedAt : seek.from;
    const hiddenTarget = from !== undefined && hidden.has("primary");
    if (!rows.length && !hiddenTarget) return;
    initialScroll.current = true;
    const { place, next } = stepTo({
      entries, from: hiddenTarget ? undefined : from,
      start: index => virtual.measurementsCache[index]?.start ?? 0,
      height: (viewport.current?.clientHeight ?? 0) - inset.height, total: virtual.getTotalSize() - inset.height,
      newer: Boolean(state.newer) && !state.forwardError, older: Boolean(state.history?.older) && !state.olderFailures,
      loading: Boolean(state.loadingNewer || state.loadingOlder),
    });
    if (place) virtual.scrollToIndex(place.index, { align: "start", behavior: "instant" });
    else if (next === "done") virtual.scrollToEnd({ behavior: "instant" });
    if (next === "newer") void state.loadNewer();
    if (next === "older") void state.loadOlder();
    if (next !== "done") return;
    const entry = place && entries[place.index];
    inside.current = entry && "row" in entry && entry.row.event.seq !== place?.seq ? place?.seq : undefined;
    // A prepend can arrive before the divider is measured or the first scroll event fires.
    if (entry && inside.current === undefined && state.history?.older) {
      olderAnchor.current = { before: state.history.before, key: entry.key };
    }
    setPinned(Boolean(place));
    setSeek(undefined);
  });
  // A message below the thoughts of its own row: the row is at its place, the message may be far below.
  useLayoutEffect(() => {
    if (inside.current === undefined) return;
    const message = viewport.current?.querySelector(`[data-message-seq="${inside.current}"]`);
    if (!message || !viewport.current) return;
    inside.current = undefined;
    const below = message.getBoundingClientRect().top - viewport.current.getBoundingClientRect().top;
    virtual.scrollToOffset(viewport.current.scrollTop + below - placeInset, { behavior: "instant" });
  });
  useLayoutEffect(() => {
    if (!seek) setShowJump(initialScroll.current && !virtual.isAtEnd(nearEnd));
  }, [seek, nearEnd, virtual]);
  const releaseOpeningAnchor = () => {
    if (olderAnchor.current?.offset === undefined) olderAnchor.current = undefined;
  };
  const stopSeeking = () => {
    releaseOpeningAnchor();
    if (seek && initialScroll.current) setSeek(undefined);
  };

  const latest = useMemo(() => rows.reduce((last, row) => Math.max(last, ...messagesIn(row)), 0), [rows]);
  const wasUnread = useRef(unread);
  useLayoutEffect(() => {
    // All of it was read here or on another device.
    const cleared = wasUnread.current && !unread;
    wasUnread.current = unread;
    if (cleared || !seek && !showJump && !state.newer) setRead(previous => Math.max(previous, latest));
  }, [latest, showJump, seek, state.newer, unread]);
  const readThrough = Math.max(read, (firstUnread ?? 0) - 1);
  const latestMessage = state.latestMessage ?? 0;
  useLayoutEffect(() => {
    if (!seek && !showJump && !state.newer) setSeenThrough(latestMessage);
  }, [latestMessage, seek, showJump, state.newer]);

  const nearTop = (virtual.scrollOffset ?? 0) <= nearTopPixels;
  const before = state.history?.before;
  const failures = state.olderFailures ?? 0;
  const hasOlder = Boolean(state.history?.older);
  const loadingOlder = Boolean(state.loadingOlder);
  const hiddenSourcesKey = [...hidden].sort().join(",");
  useLayoutEffect(() => {
    const anchor = olderAnchor.current;
    if (!anchor || before === undefined || before >= anchor.before) return;
    olderAnchor.current = undefined;
    if (anchor.key === undefined) {
      if (hasOlder) olderAnchor.current = { before };
      virtual.scrollToEnd({ behavior: "instant" });
      return;
    }
    const index = entries.findIndex(entry => entry.key === anchor.key);
    if (index < 0) return;
    if (anchor.offset === undefined) {
      if (hasOlder) olderAnchor.current = { before, key: anchor.key };
      virtual.scrollToIndex(index, { align: "start", behavior: "instant" });
      return;
    }
    const offset = virtual.getOffsetForIndex(index, "start")?.[0];
    if (offset !== undefined) virtual.scrollToOffset(offset + placeInset + anchor.offset, { behavior: "instant" });
  }, [before, entries, hasOlder, virtual]);
  const contentHeight = virtual.getTotalSize();
  const viewportHeight = virtual.scrollRect?.height ?? 0;
  const fillHeight = viewportHeight + nearTopPixels;
  const startingHeight = olderBatch.height ?? contentHeight;
  // Fill a short feed first. At the top of an already scrollable feed, fetch
  // up to one more screen of visible history per trip.
  const batchHeight = startingHeight < fillHeight ? fillHeight : startingHeight + viewportHeight;
  const exhausted = olderBatch.height !== undefined && contentHeight >= batchHeight;
  // Filtered events and folded tool continuations may add no visible height.
  const stalled = olderBatch.unchanged >= ((olderBatch.posts ?? rows.length) ? maxUnchangedOlderPages : maxEmptyOlderPages);

  function rememberOlderAnchor(cursor: number) {
    if (olderAnchor.current?.before === cursor && olderAnchor.current.offset === undefined) return;
    const element = viewport.current;
    const offset = element?.scrollTop ?? virtual.scrollOffset ?? 0;
    if (!pinned && !state.newer && element && element.scrollHeight - element.clientHeight - offset <= 1) {
      olderAnchor.current = { before: cursor };
      return;
    }
    const first = virtual.getVirtualItemForOffset(offset);
    // A same-day prepend can replace the opening divider. Anchor to its
    // first post in that case, keeping the same position in the viewport.
    const post = first?.index === 0 && entries[0] && "date" in entries[0]
      ? virtual.getVirtualItems().find(item => item.index === 1)
      : undefined;
    olderAnchor.current = post ? { before: cursor, key: entries[post.index].key, offset: offset - post.start } : undefined;
  }

  function requestOlder(cursor: number) {
    olderRequest.current = { before: cursor, height: contentHeight, posts: rows.length };
    rememberOlderAnchor(cursor);
    void state.loadOlder();
  }
  const requestOlderAtTop = useEffectEvent(() => {
    if (before !== undefined && (viewport.current?.scrollTop ?? 0) <= nearTopPixels) requestOlder(before);
  });

  // A new trip to the top or a filter change starts a fresh batch. A save
  // acknowledgement can recreate the set while keeping the same filters.
  useEffect(() => { setOlderBatch({ unchanged: 0 }); }, [hiddenSourcesKey, nearTop]);

  useEffect(() => {
    const atTop = nearTop && (viewport.current?.scrollTop ?? 0) <= nearTopPixels;
    const request = olderRequest.current;
    if (request && before !== undefined && before < request.before) {
      olderRequest.current = undefined;
      if (atTop) {
        const grew = rows.length > request.posts;
        setOlderBatch(batch => ({
          height: batch.height ?? request.height,
          posts: batch.posts ?? request.posts,
          unchanged: grew ? 0 : batch.unchanged + 1,
        }));
        return;
      }
    }
    if (atTop && viewportHeight > 0 && hasOlder && !loadingOlder && !failures && !exhausted && !stalled && !(seek && rows.length)) {
      requestOlderAtTop();
    }
  }, [nearTop, before, hasOlder, loadingOlder, failures, olderBatch, contentHeight, viewportHeight,
    rows.length, exhausted, stalled, hiddenSourcesKey, seek]);

  // Newer pages load one at a time, when the end of the loaded ones is near.
  const nearLoadedEnd = contentHeight - (virtual.scrollOffset ?? 0) - viewportHeight <= nearTopPixels;
  const { newer, loadingNewer, forwardError, loadNewer } = state;
  useEffect(() => {
    if (!newer || loadingNewer || forwardError) return;
    if (!rows.length || (!seek && viewportHeight > 0 && nearLoadedEnd)) void loadNewer();
  }, [newer, loadingNewer, forwardError, rows.length, seek, viewportHeight, nearLoadedEnd, loadNewer, contentHeight]);

  useEffect(() => {
    if (!failures || !nearTop || !hasOlder || loadingOlder) return;
    const retry = window.setTimeout(requestOlderAtTop, 1000 * 2 ** Math.min(failures - 1, 3));
    return () => window.clearTimeout(retry);
  }, [failures, nearTop, hasOlder, loadingOlder]);

  const olderPaused = nearTop && hasOlder && !loadingOlder && (exhausted || stalled);
  const olderFailed = nearTop && hasOlder && failures > 0;
  const showOlderAction = olderPaused || olderFailed;
  useHistorySettledObservation({
    conversationID, sandbox, pages: state.history?.pages, before, floor: state.history?.floor,
    older: hasOlder, loading: loadingOlder,
    button: olderPaused && !olderFailed, firstContinuation: Boolean(rows[0]?.continuation),
    reason: historyReason({ hasOlder, nearTop, failed: olderFailed, stalled, exhausted }),
    measured: viewportHeight > 0, fills: viewportHeight > 0 && contentHeight > viewportHeight,
  }, rows.length);
  const openedAt = state.openedAt === undefined ? undefined : messageFrom(entries, state.openedAt);
  const openedEntry = openedAt && entries[openedAt.index];
  const openedRow = openedEntry && "row" in openedEntry ? openedEntry.row.seq : undefined;
  useFeedOpenShown(conversationID, viewport, openedRow === undefined ? lastSavedSeq(rows) : seek ? undefined : openedRow, inset.height,
    Boolean(state.history), openedRow === undefined && (!hasOlder || olderPaused), openedRow !== undefined);

  // Pending sends can fill the screen below an answer nobody has seen: only
  // the last saved row ends the history. A broken read leaves its end unknown.
  const lastSaved = entries.reduce((last, entry, index) => "row" in entry && !entry.row.local ? index : last, -1);
  useReadReceipt({ conversationID, sandbox, viewport, unread: Boolean(unread) && !hidden.has("primary"),
    through: behind ? undefined : state.history?.through,
    lastIndex: lastSaved, inset: inset.height, firstUnread, paused: Boolean(seek),
    onRead: through => setRead(previous => Math.max(previous, through)) });

  const restoreFocusOnRetryRemoval = useCallback((button: HTMLButtonElement | null) => {
    if (!button) return;
    return () => {
      if (button.ownerDocument.activeElement === button && button.hasAttribute("data-older-retry")) {
        viewport.current?.focus({ preventScroll: true });
      }
    };
  }, []);
  function continueOlder(allowRetry = false) {
    if (loadingOlder || (!olderPaused && !(allowRetry && olderFailed)) ||
        before === undefined || (viewport.current?.scrollTop ?? 0) > nearTopPixels) return;
    setOlderBatch({ unchanged: 0 });
    requestOlder(before);
  }

  const setOpen = useCallback((key: string, open: boolean) => {
    setExpandedSections(current => {
      if (current.has(key) === open) return current;
      const next = new Set(current);
      if (open) next.add(key);
      else next.delete(key);
      return next;
    });
  }, []);
  const expansion = useMemo(() => ({ expandedSections, setOpen, expandedCard, setExpandedCard }), [expandedSections, setOpen, expandedCard]);

  if (!state.history) return state.initialError
    ? <div className="history-notice" role="alert">History could not be loaded. <Button appearance="compact" variant="link" onClick={state.retryInitial}>Retry</Button></div>
    : <p className="history-muted" role="status">Loading conversation…</p>;

  const offset = virtual.scrollOffset ?? 0;
  const below = firstUnread !== undefined && (showJump || state.newer)
    ? unreadBelow(entries, readThrough, virtual.measurementsCache, { top: offset, bottom: offset + viewportHeight - inset.height })
    : undefined;
  // Newer pages are not loaded, so the next unread message may be in them.
  const moreUnread = Boolean(state.newer && firstUnread !== undefined);
  const hasNewMessages = Boolean(below || moreUnread || latestMessage > seenThrough);
  const olderFailureMessage = "Earlier messages could not be loaded.";
  const empty = !rows.length && <p className="history-muted">{hidden.size
    ? "No messages in the loaded history match your filters."
    : "No messages are available yet."}</p>;
  return <div className="conversation-timeline" style={{ "--conversation-composer-height": `${inset.height}px` } as CSSProperties}>
    {state.reconnecting && <p className="history-notice" role="status">Live updates disconnected. Reconnecting…</p>}
    {(state.forwardError || state.streamClosed || failedJump) && <div className="history-notice" role="alert">
      {failedJump?.from !== undefined ? "This message could not be loaded."
        : state.forwardError || failedJump ? "New events could not be loaded." : "Live updates disconnected."} <Button appearance="compact" variant="link" onClick={() => failedJump ? goTo(failedJump.from) : void state.retryForward()}>Retry</Button>
    </div>}
    {state.history.floor > 0 && <p className="history-notice">Earlier events expired from history.</p>}
    {failures > 0 && <span className="history-older-announcement" role="alert">{olderFailureMessage}</span>}
    <div className="history-scroll-area">
      {showOlderAction && <div className="history-older-action">
        {olderFailed && <p className="history-muted">
          <span aria-hidden="true">{olderFailureMessage}</span>
          <span role="status">{loadingOlder ? " Retrying…" : ""}</span>
        </p>}
        {empty}
        <Button appearance="compact" variant="secondary" aria-disabled={loadingOlder || undefined}
          data-older-retry={olderFailed ? "" : undefined} ref={restoreFocusOnRetryRemoval} onClick={() => {
          if (!olderFailed) viewport.current?.focus({ preventScroll: true });
          continueOlder(true);
        }}>{olderFailed ? "Retry" : "Load earlier messages"}</Button>
      </div>}
      <div className="history-viewport" tabIndex={0} role="region" aria-label="Conversation events" ref={viewport}
        onPointerDown={stopSeeking}
        onWheel={event => { stopSeeking(); if (event.deltaY < 0) continueOlder(); }}
        onKeyDown={event => {
          stopSeeking();
          if (event.target === event.currentTarget && ["ArrowUp", "PageUp", "Home"].includes(event.key)) continueOlder();
        }}
        onTouchStart={event => { touchStart.current = event.touches[0]?.clientY; }}
        onTouchMove={event => {
          stopSeeking();
          if (touchStart.current !== undefined && (event.touches[0]?.clientY ?? 0) > touchStart.current + 16) continueOlder();
        }}>
        {!showOlderAction && empty}
        <ol className="history-virtual-list" style={{ height: virtual.getTotalSize() }}>
          {virtual.getVirtualItems().map(item => {
            const entry = entries[item.index];
            const position = { transform: `translateY(${item.start}px)` };
            if ("date" in entry) return <li key={item.key} role="presentation" data-history-day="" data-index={item.index}
              ref={virtual.measureElement} className="history-virtual-row" style={position}>
              <div className="history-date-divider"><DateTime value={entry.date} style="calendar-day" /></div>
            </li>;
            const { row } = entry;
            return <li key={item.key} data-index={item.index} data-seq={row.seq} ref={virtual.measureElement}
              aria-posinset={entry.position} aria-setsize={rows.length}
              className="history-virtual-row" style={position}
              onFocusCapture={() => {
                releaseOpeningAnchor();
                setFocused(row.key);
              }}
              onBlurCapture={event => {
                if (!event.currentTarget.contains(event.relatedTarget)) setFocused(undefined);
              }}>
              <HistoryRowContent row={row} paired={entry.paired} sandbox={sandbox} active={active} expansion={expansion} pair={pair}
                ownerAvatar={ownerAvatar} agents={agents} viewport={viewport} showOriginal={setOriginal} />
            </li>;
          })}
        </ol>
      </div>
      {original && <OriginalDialog cell={original.cell} onClose={() => {
        setOriginal(undefined);
        queueMicrotask(() => (original.button.isConnected ? original.button : viewport.current)?.focus({ preventScroll: true }));
      }} />}
      {nearTop && loadingOlder && !olderFailed && <p className="history-older-notice" role="status">Loading earlier messages…</p>}
      {(showJump || state.newer) && !seek && rows.length > 0 && <JumpToLatest hasNewMessages={hasNewMessages} onJump={() => {
        viewport.current?.focus({ preventScroll: true });
        const last = events?.at(-1)?.seq ?? 0;
        if (below) goTo(below.seq);
        else if (moreUnread && firstUnread !== undefined && firstUnread > last) goTo(firstUnread);
        else if (moreUnread) setSeek({ from: last + 1 });
        else goTo();
      }} />}
    </div>
  </div>;
}
