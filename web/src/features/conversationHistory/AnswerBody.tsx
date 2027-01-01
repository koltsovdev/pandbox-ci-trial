import { IconArrowBackUp, IconArrowMerge, IconCheck, IconInbox, IconX } from "@tabler/icons-react";
import type { ReactNode } from "react";
import { Dialog } from "../../ui/Dialog";
import { Markdown } from "../../ui/Markdown";
import { useQuestions } from "../questions/questionsContext";
import type { AnswerCell } from "./answerCell";
import { CardContent, type Expansion } from "./HistoryCard";
import "./AnswerBody.css";

const icons = { back: IconArrowBackUp, merge: IconArrowMerge, check: IconCheck, cross: IconX };

function Mark({ mark, tone }: AnswerCell) {
  if (!mark) return null;
  const Icon = typeof mark === "number" ? undefined : icons[mark];
  return <span className="answer-mark" data-tone={tone}>
    {Icon ? <Icon size="1rem" stroke={2.3} aria-hidden="true" /> : mark}
  </span>;
}

function QuestionLink({ number, conversation, children, className }: {
  number: number; conversation: string; children: ReactNode; className: string;
}) {
  const { list, available, show } = useQuestions();
  if (!available || !list?.closed.some(card => card.number === number && card.conversation_id === conversation)) {
    return <div className={className}>{children}</div>;
  }
  return <button className={className} type="button" onClick={() => show(number)}>{children}</button>;
}

export function AnswerBody({ cell, conversation, paired, id, expansion }: {
  cell: AnswerCell; conversation: string; paired?: boolean; id: string; expansion: Expansion;
}) {
  const target = { number: cell.number, conversation };
  if (cell.update) return <QuestionLink {...target} className="answer-update">
    <Mark {...cell} /><span>{cell.label}</span>
  </QuestionLink>;
  return <div className="answer-cell">
    <QuestionLink {...target} className="answer-question">
      <IconInbox size=".95rem" aria-hidden="true" /><b>#{cell.number}</b>
      {!paired && cell.question && <span dir="auto">{cell.question}</span>}
    </QuestionLink>
    {cell.label && <div className="answer-decision"><Mark {...cell} /><span dir="auto">{cell.label}</span></div>}
    {cell.detail && <div className="answer-detail">{cell.detail}</div>}
    {cell.comment && <CardContent id={id} expansion={expansion}><Markdown text={cell.comment} /></CardContent>}
  </div>;
}

export type Original = { cell: AnswerCell; button: HTMLButtonElement };

export function OriginalDialog({ cell, onClose }: { cell: AnswerCell; onClose: () => void }) {
  return <Dialog title={cell.update ? "Update from Pandbox" : `Answer to #${cell.number}`}
    closeButtonProps={{ "aria-label": "Close" }} onCancel={onClose} cancelOnEscape returnFocus={false}>
    <div className="answer-original-text" dir="auto">{cell.original}</div>
  </Dialog>;
}
