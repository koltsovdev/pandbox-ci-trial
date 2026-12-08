import { memo, useEffect, useRef, useState, type ReactNode, type RefObject } from "react";
import { AGENTS, isAgentKind } from "../../agents";
import { api, APIError } from "../../api";
import { Button } from "../../ui/Button";
import { DateTime } from "../../ui/DateTime";
import { Disclosure, DisclosureIndicator } from "../../ui/Disclosure";
import { ExpandableContent } from "../../ui/ExpandableContent";
import { Markdown } from "../../ui/Markdown";
import { Tooltip } from "../../ui/Tooltip";
import { binarySize, formatNumber } from "../../ui/formatNumber";
import { attachmentDisplayName, attachmentMessageBody } from "./attachmentNames";
import { DeliveryStatus, PendingSendNotice } from "./DeliveryStatus";
import { historyInputAuthor } from "./messageFilterCategories";
import { feedAgentLabel, humanize, numberField, objectField, textField, toolDetails, type HistoryRow } from "./rows";
import type { HistoryEvent } from "./types";
import type { FeedPost } from "./projectFeed";

function author(event: HistoryEvent, pair: boolean, agents: ReadonlyMap<string, string>) {
  if (event.type === "user.input") return historyInputAuthor;
  if (event.type.startsWith("sandbox.message")) return "Pandbox";
  const name = isAgentKind(event.agent) ? AGENTS[event.agent].label : undefined;
  return event.role === "primary" || event.role === "peer"
    ? feedAgentLabel(event.role, pair, name, agents)
    : name ?? "Pandbox";
}

export type Expansion = {
  expandedSections: ReadonlySet<string>; setOpen: (key: string, open: boolean) => void;
  expandedCard?: string; setExpandedCard: (key?: string) => void;
};

function CardContent({ id, expansion, children }: { id: string; expansion: Expansion; children: ReactNode }) {
  return <ExpandableContent expanded={expansion.expandedCard === id}
    onChange={open => expansion.setExpandedCard(open ? id : undefined)}>{children}</ExpandableContent>;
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

function Card({ title, status, tone, preview, children }: {
  title: ReactNode; status?: ReactNode; tone?: "warning" | "danger"; children?: ReactNode;
  preview?: { id: string; expansion: Expansion };
}) {
  const body = <div className="history-card-body">
    <div className="history-card-header"><strong>{title}</strong>{status && <span className="history-card-status">{status}</span>}</div>
    {children}
  </div>;
  return <div className={preview ? "history-card history-tool-card" : "history-card"} data-tone={tone}>
    {preview ? <CardContent {...preview}>{body}</CardContent> : body}
  </div>;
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

type FileLink = { name: string; storageName?: string; size?: number; seq?: number; awaitingUpload?: boolean };

function FileDownload({ file, sandbox, conversation, active }: { file: FileLink; sandbox: string; conversation: string; active: boolean }) {
  const [status, setStatus] = useState<"waiting" | "missing" | "failed">();
  const request = useRef<AbortController | undefined>(undefined);
  useEffect(() => () => request.current?.abort(), []);

  async function download() {
    const controller = new AbortController();
    request.current = controller;
    setStatus("waiting");
    try {
      const content = await (file.seq === undefined
        ? api.sessionFile(sandbox, file.storageName ?? file.name, controller.signal)
        : api.conversationFile(conversation, file.seq, controller.signal));
      if (controller.signal.aborted) return;
      const url = URL.createObjectURL(content);
      const link = document.createElement("a");
      link.href = url;
      link.download = file.name;
      link.click();
      URL.revokeObjectURL(url);
      setStatus(undefined);
    } catch (err) {
      if (controller.signal.aborted) return;
      setStatus(err instanceof APIError && (err.status === 404 || err.status === 400) ? "missing" : "failed");
    }
  }

  return <div className="history-file">
    {file.awaitingUpload ? <span dir="auto">{file.name}</span>
      : !active || status === "missing"
      ? <><span dir="auto">{file.name}</span><span className="history-muted">File unavailable</span></>
      : <Button appearance="editor" variant="link" className="history-file-link" onClick={() => void download()} disabled={status === "waiting"}
          aria-label={`Download ${file.name}`}>{status === "waiting" ? "Downloading…" : file.name}</Button>}
    {file.size !== undefined && <span className="history-muted">{binarySize(file.size)}</span>}
    {status === "failed" && <span role="alert">Download failed. Try again.</span>}
  </div>;
}

function filesFrom(data: HistoryEvent["data"], ref?: string) {
  if (!Array.isArray(data?.attachments)) return [];
  return data.attachments.flatMap(file => {
    if (!file || typeof file !== "object") return [];
    const storageName = textField(file, "file");
    if (!storageName) return [];
    const state = textField(file, "state");
    return [{ name: attachmentDisplayName(storageName, ref), storageName, size: numberField(file, "size"),
      awaitingUpload: state !== undefined && state !== "uploaded" }];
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
    ? attachmentMessageBody(text, files.map(file => file.storageName)) : text;
  const sender = textField(event.data, "from");
  const recipient = textField(event.data, "to");
  const from = routingLabel(sender, pair, agents, textField(event.data, "from_agent"));
  const to = routingLabel(recipient, pair, agents, textField(event.data, "to_agent"));
  const showRecipient = recipient && (event.type !== "user.input" || recipient !== "primary");
  return <>
    {from && to ? <div className="history-byline"><strong>{from} → {to}</strong></div>
      : showRecipient && to && <div className="history-muted">To {to}</div>}
    {body && <CardContent id={row.key} expansion={expansion}><Markdown text={body} /></CardContent>}
    {files.map((file, index) => <FileDownload key={`${file.name}:${index}`} file={file} sandbox={sandbox} conversation={event.conversation_id} active={active} />)}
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
    return <p className="history-message-body">{names.length > 1 ? "Pair is ready" : "Ready"}{names.length > 0 ? `: ${names.join(" and ")}.` : "."}</p>;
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
      return <Card title="File export">
        <div className="history-file-row">
          <p>Shared a file.</p>
          {name && <FileDownload file={{ name, size: numberField(data, "size"), seq: event.seq }} sandbox={sandbox} conversation={event.conversation_id} active={active} />}
        </div>
      </Card>;
    }
    case "message":
    case "user.input":
      return <MessageCard row={row} sandbox={sandbox} active={active} expansion={expansion} agents={agents} pair={pair} />;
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
  const input = event.type === "user.input";
  const name = author(event, props.pair, props.agents);
  const agent = event.agent === "codex" || event.agent === "claude" ? `/agent-icons/${event.agent}.png` : undefined;
  const icon = input ? props.ownerAvatar : agent;
  const outcome = row.outcome ?? (event.type === "agent.turn" ? event : undefined);
  const done = outcome?.data?.status === "completed" ? outcome : undefined;
  const showDoneLabel = done && row.hideBody && !row.thinking.length && !row.tools.length && !row.replies.length;
  const kind = row.anchored ? "anchor" : input ? "owner" : event.type.startsWith("sandbox.message") ? "messenger"
    : ["agent.text", "message", "agent.turn"].includes(event.type) ? "post" : "notice";
  return <article className="history-row-content" data-kind={kind} aria-label={row.anchored ? `${name} activity` : `${name} event`}>
    {icon ? <img className="history-avatar" src={icon} alt="" /> : <span className="history-avatar" aria-hidden="true">
      {name[0]}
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
