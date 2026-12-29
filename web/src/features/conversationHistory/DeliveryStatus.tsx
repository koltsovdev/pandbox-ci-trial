import { IconAlertCircle, IconCheck, IconChecks, IconClock } from "@tabler/icons-react";
import { Button } from "../../ui/Button";
import { DateTime } from "../../ui/DateTime";
import { Tooltip } from "../../ui/Tooltip";
import { useSendAvailability } from "./outbox";
import type { LocalSend } from "./projectFeed";
import { humanize, isMessageEvent, textField, type HistoryRow } from "./rows";
import type { HistoryEvent } from "./types";

const deliveryLabels: Record<string, string> = {
  accepted: "Sent and accepted",
  "message.delivered": "Delivered",
  "message.dropped": "Not delivered",
  "message.sending": "Sending",
  "message.unknown": "Delivery unknown",
  "message.requeued": "Queued again",
  "message.edited": "Edited",
};

function deliveryState({ type, data }: HistoryEvent): string | undefined {
  if (type === "message" || (type === "user.input" && textField(data, "message_id"))) return "accepted";
  if (type === "sandbox.message") {
    if (data?.admission === "unconfirmed") return "message.unknown";
    if (data?.admission === "admitted" || data?.direction === "received") return "accepted";
  }
  return Object.hasOwn(deliveryLabels, type) ? type : undefined;
}

const localLabels = {
  queued: "Waiting to send", sending: "Sending", admitted: deliveryLabels.accepted,
  unconfirmed: "Not confirmed", refused: "Not sent",
} as const;

function uploadingFiles({ phase, attachments }: LocalSend["send"]) {
  return phase === "sending" && Boolean(attachments?.some(attachment => attachment.state !== "uploaded"));
}

// The ticks of a send the history does not show yet: none while it goes
// out, one once the server took it (the stored row then continues with
// two on delivery), an alert when its admission is unknown or refused.
function LocalDeliveryStatus({ local }: { local: LocalSend }) {
  const { phase } = local.send;
  const failed = phase === "unconfirmed" || phase === "refused";
  const Icon = failed ? IconAlertCircle : phase === "admitted" ? IconCheck : IconClock;
  const label = uploadingFiles(local.send) ? "Uploading files" : localLabels[phase];
  return <Tooltip position="bottom-end" label={label}>
    <Button appearance="icon" variant="secondary" className="history-delivery-status" aria-label={label}
      data-tone={failed ? "danger" : undefined} data-ticks={phase === "admitted" ? 1 : 0} data-pending="">
      <Icon size={16} aria-hidden="true" />
    </Button>
  </Tooltip>;
}

// PendingSendNotice says what went wrong with a send and offers what helps:
// Retry repeats the same request; Edit takes a refused text back into the
// field.
export function PendingSendNotice({ local }: { local: LocalSend }) {
  const { canSend } = useSendAvailability(local.send.attachments);
  const { phase, problem } = local.send;
  if (uploadingFiles(local.send)) return <p className="history-muted" role="status">Uploading files…</p>;
  if (phase !== "unconfirmed" && phase !== "refused") return null;
  return <p className="history-send-problem" role="alert">
    <span>{problem}</span>
    <Button appearance="compact" variant="link" disabled={!canSend} onClick={local.retry}>Retry</Button>
    {phase === "refused" && !local.send.uncertain && <Button appearance="compact" variant="link" onClick={local.restore}>Edit</Button>}
  </p>;
}

export function DeliveryStatus({ row }: { row: HistoryRow & { local?: LocalSend } }) {
  if (row.local) return <LocalDeliveryStatus local={row.local} />;
  if (!isMessageEvent(row.event.type)) return null;
  const steps = [row.event, ...row.updates].flatMap(event => {
    const state = deliveryState(event);
    return state ? [{ event, state }] : [];
  });
  const latest = steps.filter(step => step.state !== "message.edited").at(-1)?.state ?? steps[0]?.state;
  if (!latest) return null;

  const delivered = latest === "message.delivered";
  const failed = latest === "message.dropped" || latest === "message.unknown";
  const Icon = failed ? IconAlertCircle : delivered ? IconChecks : IconCheck;
  return <Tooltip position="bottom-end" label={<ul className="history-delivery-steps">
    {steps.map(({ event, state }) => {
      const reason = textField(event.data, "reason");
      return <li key={event.seq}>
        {deliveryLabels[state]}{reason && `: ${humanize(reason)}`} · <DateTime value={event.at} style="time" showZone={false} seconds={false} />
      </li>;
    })}
  </ul>}>
    <Button appearance="icon" variant="secondary" className="history-delivery-status"
      aria-label={deliveryLabels[latest]} data-tone={failed ? "danger" : undefined} data-ticks={failed ? 0 : delivered ? 2 : 1}>
      <Icon size={16} aria-hidden="true" />
    </Button>
  </Tooltip>;
}
