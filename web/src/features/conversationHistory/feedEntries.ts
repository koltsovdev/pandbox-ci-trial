import type { FeedPost } from "./projectFeed";
import { questionNumber, textField } from "./rows";

function answersQuestion(question: FeedPost, answer: FeedPost) {
  if (!answer.cell || answer.cell.update || answer.hideBody || question.event.conversation_id !== answer.event.conversation_id ||
      questionNumber(question.event.data) !== answer.cell.number) return false;
  const last = question.updates.at(-1) ?? question.event;
  const message = textField(last.data, "message_id");
  return !message || message === textField(answer.event.data, "message_id");
}

export function feedEntries(rows: readonly FeedPost[], conversationID: string, calendarDay: (at: string) => string) {
  type Post = { key: string; row: FeedPost; position: number; paired?: boolean };
  const items: ({ key: string; date: string } | Post)[] = [];
  let question: Post | undefined;
  let day = "";
  for (const [index, row] of rows.entries()) {
    const label = calendarDay(row.event.at);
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
}
