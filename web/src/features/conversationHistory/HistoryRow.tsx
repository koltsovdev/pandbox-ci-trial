import { memo, useEffect, useState, type ReactNode, type RefObject } from "react";
import { IconUser } from "@tabler/icons-react";
import { AGENTS, agentBadgeURL, isAgentKind } from "../../agents";
import { api, APIError } from "../../api";
import { Attachments } from "../../ui/Attachments";
import type { AttachmentFile, UploadState } from "../../ui/attachmentTypes";
import { Button } from "../../ui/Button";
import { DateTime } from "../../ui/DateTime";
import { Disclosure, DisclosureIndicator } from "../../ui/Disclosure";
import { Markdown } from "../../ui/Markdown";
import { Tooltip } from "../../ui/Tooltip";
import { formatNumber } from "../../ui/formatNumber";
import { attachmentDisplayName, attachmentMessageBody } from "./attachmentNames";
import { DeliveryStatus, PendingSendNotice } from "./DeliveryStatus";
import { historyInputAuthor } from "./messageFilterCategories";
import { feedAgentLabel, humanize, isRestart, numberField, objectField, questionNumber, textField, toolDetails, type HistoryRow } from "./rows";
import type { HistoryEvent } from "./types";
import { Card, CardContent, type Expansion } from "./HistoryCard";
import { QuestionRow } from "./QuestionRow";
import type { FeedPost } from "./projectFeed";

/** Pandbox itself wrote it, also when it names the agent it is about. */
function fromPandbox(event: HistoryEvent) {
  // What became of a merge request.
  if (event.type === "user.input") return questionNumber(event.data) !== undefined && event.data?.from_web === false;
  return event.type === "agent.messenger" || event.type === "agent.process" && !isRestart(event);
}

function author(event: HistoryEvent, pair: boolean, agents: ReadonlyMap<string, string>) {
  if (fromPandbox(event) || event.type.startsWith("sandbox.message")) return "Pandbox";
  if (event.type === "user.input") return questionNumber(event.data) === undefined ? historyInputAuthor : "Your answer from Questions";
  const name = isAgentKind(event.agent) ? AGENTS[event.agent].label : undefined;
  return event.role === "primary" || event.role === "peer"
    ? feedAgentLabel(event.role, pair, name, agents)
    : name ?? "Pandbox";
}

function Details({ id, title, children, expansion }: { id: string; title: string; children: ReactNode; expansion: Expansion }) {
  const open = expansion.expandedSections.has(id);
  return <Disclosure className="history-details" open={open}
    onToggle={event => expansion.setOpen(id, event.currentTarget.open)}
    summary={<summary><DisclosureIndicator>{title}</DisclosureIndicator></summary>}>
    {open && children}
  </Disclosure>;
}

function TextDetails({ id, title, value, expansion }: { id: string; title: string; value?: string; expansion: Expansion }) {
  if (!value) return null;
  return <Details id={id} title={title} expansion={expansion}><pre>{value}</pre></Details>;
}

/** Text Pandbox gave an agent: exactly as sent, without a scroll area of its own. */
function FullText({ id, title, caption, value, expansion }: { id: string; title: string; caption?: string; value?: string; expansion: Expansion }) {
  if (!value) return null;
  return <Details id={id} title={title} expansion={expansion}>
    {caption && <p className="history-muted">{caption}</p>}
    <pre className="history-full-text">{value}</pre>
  </Details>;
}

function ToolClock({ started }: { started: string }) {
  const [now, setNow] = useState(Date.now);
  useEffect(() => {
    const timer = window.setInterval(() => setNow(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, []);
  const seconds = Math.floor(Math.max(0, now - Date.parse(started)) / 1000);
  return Number.isFinite(seconds) ? <> · {Math.floor(seconds / 60)}:{String(seconds % 60).padStart(2, "0")}</> : null;
}

function formatDuration(ms: number) {
  const seconds = Math.floor(ms / 1000);
  if (seconds < 60) return `${ms / 1000}s`;
  return `${Math.floor(seconds / 60)}m ${seconds % 60}s`;
}

function toolTarget(name: string, details: string | undefined): { caption: string; value: string; code?: boolean } | undefined {
  if (!details) return;
  const tool = name.toLowerCase();
  const args = /^\s*\{/.test(details) ? parseToolArgs(details) : undefined;
  switch (tool) {
    case "shell":
    case "bash":
      return { caption: "Running", value: textField(args, "command") ?? details, code: true };
    case "read":
      return { caption: "Reading", value: textField(args, "file_path") ?? details };
    case "grep":
    case "glob":
    case "web_search":
      return { caption: "Searching", value: textField(args, "path") ?? textField(args, "pattern") ?? details };
    case "edit":
    case "write":
    case "file_change":
      return { caption: "Editing", value: textField(args, "file_path") ?? details };
  }
}

function parseToolArgs(value: string): HistoryEvent["data"] {
  try {
    const data = JSON.parse(value);
    if (data && typeof data === "object" && !Array.isArray(data)) return data;
  } catch {
    // Retained input may be truncated. Keep its recorded text visible.
  }
}

function ToolCard({ row, expansion }: { row: FeedPost; expansion: Expansion }) {
  const { data, input } = toolDetails(row);
  const name = textField(data, "name") ?? "Tool";
  const phase = textField(data, "phase");
  const exit = numberField(data, "exit_code");
  const duration = numberField(data, "duration_ms");
  const started = textField(data, "started_at") ?? row.event.at;
  const target = toolTarget(name, input);
  const title = target ? <>{target.caption}: {target.code ? <code>{target.value}</code> : target.value}</> : name;
  const failed = data?.is_error === true || (exit !== undefined && exit !== 0);
  const tone = failed ? "danger" : row.toolStatus ? "warning" : undefined;
  const state = row.toolStatus === "ended" ? "ended without an outcome"
    : failed ? "failed" : phase === "completed" ? "completed"
    : phase === "started" ? "in progress" : humanize(phase ?? "status unavailable");
  const output = textField(data, "output");
  return <Card title={title} tone={tone} preview={{ id: row.key, expansion }} status={row.toolStatus === "reconnecting" ? <>
    Connection to the agent lost{row.connectionLostAt && <> since <DateTime value={row.connectionLostAt} style="time" showZone={false} seconds={false} /></>}
  </> : <>
    {state}{exit === undefined ? "" : ` · exit ${exit}`}
    {phase === "completed" && (duration === undefined ? " · duration unknown" : ` · ${formatDuration(duration)}`)}
    {phase === "started" && !row.toolStatus && <ToolClock started={started} />}
  </>}>
    {input && input !== target?.value && <pre>{input}</pre>}
    {output && <pre>{output}</pre>}
  </Card>;
}

const turnStates: Record<string, string> = {
  completed: "Done", failed: "Failed", interrupted: "Interrupted", cancelled: "Cancelled",
  canceled: "Cancelled", lost: "Lost", unknown: "Outcome unknown",
};

function TurnCard({ event, expansion, footer = false }: { event: HistoryEvent; expansion: Expansion; footer?: boolean }) {
  const { data } = event;
  const state = textField(data, "status") ?? textField(data, "phase") ?? "unknown";
  const local = textField(data, "local_command");
  const reason = textField(data, "failure") ?? textField(data, "reason");
  const result = textField(data, "local_command_result");
  const duration = numberField(data, "duration_ms");
  if (state === "completed" && !local && !reason && data?.output_gap !== true) {
    if (!footer) return <p>Done</p>;
    if (data?.status === "completed" && !result && data.truncated_for_storage !== true) return null;
  }
  const title = `${turnStates[state] ?? `Turn ${humanize(state)}`}${local ? ` · /${local}` : ""}`;
  const elapsed = duration === undefined ? undefined : formatDuration(duration);
  const details = <>
    {reason && <p dir="auto">{humanize(reason)}</p>}
    {data?.output_gap === true && <p className="history-notice">Some output from this turn was lost.</p>}
  </>;
  const commandOutput = <>
    <TextDetails id={`${event.conversation_id}:${event.seq}/result`} title="Command result" value={result} expansion={expansion} />
    {data?.truncated_for_storage === true && <p className="history-muted">Result shortened in storage.</p>}
  </>;
  if (footer) return <>
    {state !== "completed" && details}
    {commandOutput}
    <p className="history-anchor-status">{title}{elapsed !== undefined && ` · ${elapsed}`}</p>
  </>;
  const tone = state === "failed" ? "danger" : state === "completed" ? undefined : "warning";
  return <Card tone={tone} title={title} status={elapsed}>{details}{commandOutput}</Card>;
}

const planStatuses: Record<string, string> = { pending: "Pending", in_progress: "In progress", completed: "Done" };

function PlanCard({ row }: { row: FeedPost }) {
  const value = row.event.data?.items;
  return <Card title="Plan" status={row.updatedAt && <>Updated <DateTime value={row.updatedAt} style="time" showZone={false} seconds={false} /></>}>
    {!Array.isArray(value) || !value.length
      ? <p className="history-muted">{Array.isArray(value) ? "Plan cleared" : "Plan unavailable"}</p>
      : <ol className="history-plan">
        {value.map((item: { text: string; status: string }, index) => <li key={index}>
          <span dir="auto">{item.text}</span><span data-state={item.status}> · {planStatuses[item.status]}</span>
        </li>)}
      </ol>}
  </Card>;
}

type FileLink = { name: string; storageName?: string; size?: number; seq?: number; upload?: UploadState };

const missingFile = (error: unknown) => error instanceof APIError && (error.status === 404 || error.status === 400);

function Files({ files, sandbox, conversation, active }: { files: readonly FileLink[]; sandbox: string; conversation: string; active: boolean }) {
  if (!files.length) return null;
  return <Attachments isMissing={missingFile} files={files.map((file, index): AttachmentFile => ({
    key: `${file.seq ?? file.storageName ?? file.name}:${index}`,
    name: file.name, size: file.size, upload: file.upload, unavailable: !active,
    fetch: signal => file.seq === undefined
      ? api.sessionFile(sandbox, file.storageName ?? file.name, signal)
      : api.conversationFile(conversation, file.seq, signal),
  }))} />;
}

// Only "uploading" is in progress; any other state but "uploaded" is not uploaded.
const uploadState = (state: string | undefined): UploadState | undefined =>
  state === undefined || state === "uploaded" ? undefined : state === "uploading" || state === "failed" ? state : "waiting";

function filesFrom(data: HistoryEvent["data"], ref?: string) {
  if (!Array.isArray(data?.attachments)) return [];
  return data.attachments.flatMap(file => {
    if (!file || typeof file !== "object") return [];
    const storageName = textField(file, "file");
    if (!storageName) return [];
    const state = textField(file, "state");
    return [{ name: attachmentDisplayName(storageName, ref), storageName, size: numberField(file, "size"),
      upload: uploadState(state) }];
  });
}

function routingLabel(role: string | undefined, pair: boolean, agents: ReadonlyMap<string, string>, kind?: string) {
  const name = isAgentKind(kind) ? AGENTS[kind].label : role ? agents.get(role) : undefined;
  return role === "primary" || role === "peer" ? feedAgentLabel(role, pair, name, agents) : name;
}

function MessageCard({ row, sandbox, active, expansion, agents, pair }: Pick<PostProps, "row" | "sandbox" | "active" | "expansion" | "agents" | "pair">) {
  const { event, updates } = row;
  const edit = updates.filter(update => update.type === "message.edited").at(-1);
  const data = edit?.data ?? event.data;
  const text = textField(data, "text");
  const files = filesFrom(data, textField(event.data, "client_ref"));
  const body = event.type === "user.input" && !row.local && Array.isArray(data?.attachments) &&
    files.length === data.attachments.length
    ? attachmentMessageBody(text, files.map(file => file.storageName))
    // The byline already tells where the message came from.
    : event.type === "user.input" && questionNumber(event.data) !== undefined
      ? text?.replace(/^(?:Answer from the Questions page|Update from Pandbox, not from the user):\n(#\d+) /, "**$1** ") : text;
  const sender = textField(event.data, "from");
  const recipient = textField(event.data, "to");
  const from = routingLabel(sender, pair, agents, textField(event.data, "from_agent"));
  const to = routingLabel(recipient, pair, agents, textField(event.data, "to_agent"));
  const showRecipient = recipient && (event.type !== "user.input" || recipient !== "primary");
  return <>
    {from && to ? <div className="history-byline"><strong>{from} → {to}</strong></div>
      : showRecipient && to && <div className="history-muted">To {to}</div>}
    {body && <CardContent id={row.key} expansion={expansion}><Markdown text={body} /></CardContent>}
    <Files files={files} sandbox={sandbox} conversation={event.conversation_id} active={active} />
  </>;
}

function SandboxMessage({ row, expansion }: { row: FeedPost; expansion: Expansion }) {
  const { data } = row.event;
  const from = textField(objectField(data, "from"), "sandbox");
  const to = textField(objectField(data, "to"), "sandbox");
  const text = textField(data, "text");
  return <CardContent id={row.key} expansion={expansion}>
    {from && to && <span>{from} → {to}: </span>}
    {text && <Markdown text={text} />}
  </CardContent>;
}

function Compact({ data }: { data: HistoryEvent["data"] }) {
  const before = numberField(data, "before_tokens");
  const after = numberField(data, "after_tokens");
  return <Card title="Context compacted">
    {before !== undefined && after !== undefined
      ? <p>Context reduced from {formatNumber(before)} to {formatNumber(after)} tokens.</p>
      : <p className="history-muted">Token counts unavailable.</p>}
  </Card>;
}

const eventTitles: Record<string, string> = {
  "conversation.status": "Conversation",
  "agent.status": "Agent",
  "agent.notice": "System notice",
  "agent.notice.delivered": "System notice delivered",
  "agent.process": "Agent restarted",
  "agent.stream": "Agent output stream",
  "agent.background": "Background task",
  "agent.subagent": "Subagent",
  "agent.context": "Context window",
  "pair.resumed": "Conversation resumed",
  "operation.state": "Cancel",
  "message.refused": "Message refused",
  "sandbox.message.refused": "Sandbox message refused",
};

function Observation({ row, expansion, agents, pair }: Pick<PostProps, "row" | "expansion" | "agents" | "pair">) {
  const { event } = row;
  const data = event.data;
  const state = textField(data, "state") ?? textField(data, "status") ?? textField(data, "phase");
  const reason = textField(data, "reason") ?? textField(data, "state_reason");
  const detail = textField(data, "message") ?? textField(data, "description") ?? textField(data, "text");
  const percentage = numberField(data, "percentage");
  const sandbox = textField(data, "sandbox");
  if (event.type === "conversation.status" && state === "active") {
    const names = [...agents.values()];
    return <>
      <p className="history-message-body">{names.length > 1 ? "Pair is ready" : "Ready"}{names.length > 0 ? `: ${names.join(" and ")}.` : "."}</p>
      {data?.instructions_follow === true && <p className="history-hint">
        {data.asks_questions === true && "Ask you questions is on. "}
        {pair ? "Each agent gets its" : "The agent gets its"} instructions with its first message, and they appear here.
      </p>}
      <FullText id={`${row.key}/environment`} title="Environment guide" value={textField(data, "environment_guide")} expansion={expansion}
        caption={`Prepared by Pandbox for the instruction files of ${pair ? "both agents" : "the agent"}.`} />
    </>;
  }
  if (event.type === "operation.state" && state === "noop" && reason === "target_ended") {
    return <p className="history-message-body">{author(event, pair, agents)}’s target turn has ended.</p>;
  }
  const tone = state === "failed" || reason === "agent_error" || reason === "start_failed" ? "danger"
    : state === "unknown" || state === "unavailable" || event.type.endsWith(".refused") ? "warning" : undefined;
  const from = routingLabel(textField(data, "from"), pair, agents);
  const to = routingLabel(textField(data, "to"), pair, agents);
  return <>
    <div className={tone ? "history-event-notice" : undefined} data-tone={tone}>
      <strong>{eventTitles[event.type] ?? humanize(event.type)}{state && ` · ${humanize(state)}`}</strong>
      {sandbox && ` · ${sandbox}`}{reason && ` · ${humanize(reason)}`}{percentage !== undefined && ` · ${formatNumber(percentage)}%`}
      {from && to && <p className="history-muted">{from} → {to}</p>}
      {detail && <p className="history-message-body" dir="auto">{detail}</p>}
    </div>
    <TextDetails id={`${row.key}/stderr`} title="End of stderr" value={textField(data, "stderr_tail")} expansion={expansion} />
  </>;
}

function instructionsTitle(event: HistoryEvent, pair: boolean) {
  const name = isAgentKind(event.agent) ? AGENTS[event.agent].label : "the agent";
  const role = event.role === "peer" ? " (Peer)" : pair ? " (Primary)" : "";
  return `Instructions for ${name}${role}`;
}

function ProcessStart(props: Pick<PostProps, "row" | "expansion" | "agents" | "pair">) {
  const { row, expansion, pair } = props;
  const restart = isRestart(row.event);
  return <>
    {restart && <Observation {...props} />}
    <FullText id={`${row.key}/instructions`} title={restart ? "New instructions" : instructionsTitle(row.event, pair)}
      value={row.instructions} expansion={expansion} />
  </>;
}

function ThinkingText({ event }: { event: HistoryEvent }) {
  return <>
    <Markdown text={textField(event.data, "text") ?? ""} />
    {event.data?.truncated_for_storage === true && <p className="history-muted">Thinking shortened in storage.</p>}
  </>;
}

function RowContent({ row, sandbox, active, expansion, agents, pair, fullText }: PostProps & { fullText?: boolean }) {
  const { event } = row;
  const { data } = event;
  switch (event.type) {
    case "agent.text": {
      const text = textField(data, "text");
      if (!text) return null;
      return fullText ? <Markdown text={text} /> : <CardContent id={row.key} expansion={expansion}><Markdown text={text} /></CardContent>;
    }
    case "sandbox.message":
      return <SandboxMessage row={row} expansion={expansion} />;
    case "agent.reasoning":
      return <ThinkingText event={event} />;
    case "agent.tool":
      return <ToolCard row={row} expansion={expansion} />;
    case "agent.turn":
      return <TurnCard event={event} expansion={expansion} />;
    case "agent.todo":
      return <PlanCard row={row} />;
    case "agent.compact":
      return <Compact data={data} />;
    case "agent.output_gap":
      return <p className="history-notice">Agent output was lost{data?.reason ? ` · ${humanize(String(data.reason))}` : ""}.</p>;
    case "agent.file.export": {
      const name = textField(data, "name");
      return <>
        <p className="history-message-body">Shared a file.</p>
        <Files files={name ? [{ name, size: numberField(data, "size"), seq: event.seq }] : []}
          sandbox={sandbox} conversation={event.conversation_id} active={active} />
      </>;
    }
    case "user.question":
      return <QuestionRow row={row} active={active} />;
    case "message":
    case "user.input":
      return <MessageCard row={row} sandbox={sandbox} active={active} expansion={expansion} agents={agents} pair={pair} />;
    case "agent.process":
      return <ProcessStart row={row} expansion={expansion} agents={agents} pair={pair} />;
    case "agent.messenger":
      return <>
        <p className="history-message-body">Messenger is {data?.state === "on" ? "on" : "off"} now.</p>
        <FullText id={`${row.key}/told`} title="What Codex was told" value={textField(data, "text")} expansion={expansion} />
      </>;
    default:
      return <Observation row={row} expansion={expansion} agents={agents} pair={pair} />;
  }
}

function Done({ event, viewport }: { event: HistoryEvent; viewport: RefObject<HTMLDivElement | null> }) {
  const [pinned, setPinned] = useState<boolean>();
  const [focused, setFocused] = useState(false);
  const data = event.data;
  const usage = objectField(data, "usage");
  const duration = numberField(data, "duration_ms");
  const metrics = [["input_tokens", "Input total"], ["output_tokens", "Output total"], ["cached_input_tokens", "Cached total"],
    ["cache_creation_input_tokens", "Cache creation"], ["reasoning_output_tokens", "Reasoning output"], ["cost_usd", "Cost (USD)"]];
  const details = [
    ["Model", textField(data, "model")],
    ["Effort", textField(data, "effort")],
    ["Service tier", textField(data, "service_tier")],
    ...metrics.flatMap(([key, label]) => {
      const value = numberField(usage, key);
      return value === undefined ? [] : [[label, formatNumber(value)]];
    }),
    ["Execution time", duration === undefined ? undefined : formatDuration(duration)],
  ].filter(([, value]) => value !== undefined);
  const boundary = viewport.current ?? undefined;
  return <div className="history-done-anchor"><Tooltip opened={pinned ?? (focused ? true : undefined)} position="bottom-end"
    middlewares={{ shift: { boundary, padding: 4 }, flip: { boundary, fallbackPlacements: ["top-end", "left-start", "left-end"], padding: 4 } }}
    label={<div className="history-done-details" style={boundary && { maxHeight: Math.max(0, boundary.clientHeight - 28) }}>
    <strong>Done</strong>
    {details.length > 0 && <dl>{details.map(([label, value]) =>
      <div key={label}><dt>{label}</dt><dd>{value}</dd></div>)}</dl>}
    {data?.output_gap === true && <p>Some output was lost.</p>}
  </div>}>
    <Button appearance="icon" variant="secondary" className="history-done" aria-label="Turn done"
      onClick={() => setPinned(value => value !== true)} onFocus={() => setFocused(true)}
      onBlur={() => { setFocused(false); setPinned(undefined); }}
      onMouseLeave={() => { if (pinned === false && !focused) setPinned(undefined); }} onKeyDown={event => {
        if (event.key === "Escape") { event.stopPropagation(); setPinned(false); }
      }}>✓</Button>
  </Tooltip></div>;
}

type PostProps = {
  row: FeedPost; sandbox: string; active: boolean; expansion: Expansion; pair: boolean;
  ownerAvatar?: string; agents: ReadonlyMap<string, string>;
  viewport: RefObject<HTMLDivElement | null>;
};

function AnchorStatus({ row, expansion }: { row: FeedPost; expansion: Expansion }) {
  if (row.outcome) return <TurnCard event={row.outcome} expansion={expansion} footer />;
  const tools = row.tools.map(tool => ({ tool, data: toolDetails(tool).data })).reverse();
  const active = tools.find(({ tool, data }) => !tool.toolStatus && data?.phase === "started");
  if (!active) return null;
  const { data, tool } = active;
  return <p className="history-anchor-status">Running {textField(data, "name") ?? "tool"}
    <ToolClock started={textField(data, "started_at") ?? tool.event.at} />
  </p>;
}

export const HistoryRowContent = memo(function HistoryRowContent(props: PostProps) {
  const { row, expansion } = props;
  const { event } = row;
  const input = event.type === "user.input" && event.data?.from_web !== false;
  const name = author(event, props.pair, props.agents);
  const agent = isAgentKind(event.agent) ? agentBadgeURL(event.agent) : undefined;
  const icon = input ? props.ownerAvatar : event.type === "user.input" || fromPandbox(event) ? undefined : agent;
  const outcome = row.outcome ?? (event.type === "agent.turn" ? event : undefined);
  const done = outcome?.data?.status === "completed" ? outcome : undefined;
  const showDoneLabel = done && row.hideBody && !row.thinking.length && !row.tools.length && !row.replies.length;
  const kind = row.anchored ? "anchor" : input ? "owner" : event.type.startsWith("sandbox.message") ? "messenger"
    : ["agent.text", "message", "agent.turn"].includes(event.type) ? "post" : "notice";
  return <article className="history-row-content" data-kind={kind} aria-label={row.anchored ? `${name} activity` : `${name} event`}>
    {icon ? <img className="history-avatar" src={icon} alt="" /> : <span className="history-avatar" aria-hidden="true">
      {input ? <IconUser size="65%" stroke={1.65} /> : name[0]}
    </span>}
    <div className="history-post-body">
      <header className="history-byline">
        <strong>{name}</strong>
        <span className="history-byline-time">
          {(!row.anchored || !row.continuation) && <DateTime value={event.at} style="time" showZone={false} seconds={false} />}
          {!row.hideBody && <DeliveryStatus row={row} />}
        </span>
      </header>
      <div data-messenger={kind === "messenger" ? "" : undefined} className={done ? "history-bubble history-bubble-done" : "history-bubble"}>
        {row.continuation && <p className="history-continuation">Continuation</p>}
        {!row.hideBody && event.type === "agent.reasoning" && <strong className="history-thinking-label">Thinking</strong>}
        {!row.hideBody && <RowContent {...props} fullText={row.anchored || row.continuation} />}
        {row.thinking.map(thought => <ThinkingText key={thought.key} event={thought.event} />)}
        {row.tools.length > 0 && <Details id={`${row.key}/tools`} title={`Tool calls · ${row.tools.length}`} expansion={expansion}>
          <ol className="history-thread">{row.tools.map(tool => <li key={tool.key}><ToolCard row={tool} expansion={expansion} /></li>)}</ol>
        </Details>}
        {row.replies.map(reply => <RowContent {...props} key={reply.key} row={reply} fullText />)}
        {showDoneLabel && <p>Done</p>}
        {done && <Done event={done} viewport={props.viewport} />}
        {row.anchored && <AnchorStatus row={row} expansion={expansion} />}
      </div>
      {row.local && <PendingSendNotice local={row.local} />}
    </div>
  </article>;
});
