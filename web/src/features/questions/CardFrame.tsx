import type { CSSProperties, ReactNode, RefObject } from "react";
import { Age, Badge } from "./QuestionPlace";
import type { OpenCard } from "./mergeDecision";

/** Where the deck shows a card, and how. */
export type CardPosition = {
  /** 0 is the front card, 1 and 2 are the edges behind it, -1 has been passed. */
  place: number;
  leaving?: "left" | "right" | "up";
  unfolded: boolean;
  now: number;
  onOpenChat?: () => void;
};

export const isFront = ({ place, leaving }: CardPosition) => place === 0 && !leaving;

/** What the cards of the deck have in common: the frame and the line that says where the card came from. */
export function CardFrame({ card, shown, position, mark, tone, many, over, children }: {
  card: RefObject<HTMLElement | null>; shown: OpenCard; position: CardPosition;
  /** What the card asks for, at the end of its first line. */
  mark: string; tone?: "warning" | "success";
  many?: boolean; over?: ReactNode; children: ReactNode;
}) {
  const { place, leaving, unfolded, now, onOpenChat } = position;
  const front = isFront(position);
  const origin = <><Badge question={shown} /><span className="deck-place">{shown.repository}</span></>;
  return <article className="deck-card" ref={card} aria-label={shown.question} data-place={place} data-leaving={leaving} data-unfolded={unfolded || undefined}
    data-many={many || undefined} data-front={front || undefined} inert={!front} aria-hidden={!front || undefined}
    style={{ "--deck-room": shown.sandbox?.background } as CSSProperties}>
    {over}
    <div className="deck-card-header">
      {onOpenChat ? <button type="button" className="deck-origin" title="Open chat" onClick={onOpenChat}>{origin}</button>
        : <span className="deck-origin">{origin}</span>}
      <Age since={shown.asked_at} now={now} />
      <span className="deck-mark" data-tone={tone}>{mark}</span>
    </div>
    {children}
  </article>;
}
