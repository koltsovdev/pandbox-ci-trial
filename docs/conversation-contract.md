# Conversation API

The [OpenAPI specification](../api/openapi.yaml) defines the endpoints and
request schemas. The conversation API manages one or two participants in a
headless sandbox. The first is `primary` and the optional second is `peer`.
Participant roles are collaboration rules, not operating-system isolation.

Use an authenticated browser session or a service token with `sessions:read`
or `sessions:write`, as required by the endpoint. Handle errors by
`error.code`. The accompanying message is for people.

## Commands

- Create a conversation with `POST /v1/conversations`. Save the conversation
  ID together with the installation ID from `GET /v1/instance`.
- Submit input to a participant with `POST /v1/conversations/{id}/messages`.
  The result means the input was accepted. Wait for a delivery event or read the
  message outcome to learn whether it reached the agent. An `unknown` outcome
  may have reached the process. Retry the same key to read that outcome.
- The first agent of a new sandbox can put questions to the user when the
  create has `ask_questions: true`. This does not change later. With
  `session_id` the field is refused. `GET /v1/questions` lists the questions, and
  `POST /v1/conversations/{id}/questions/{number}/answer` answers one with
  `choice` (the number of an option), `text` (an own answer, or a comment on
  the choice), or both. The answer is admitted as a message to the agent: the
  202 carries that message. A question that has an outcome already is
  `409 question_closed`. Both endpoints accept the owner's browser session or mobile device token.
  A question has 3 to 5 options. A yes/no question has exactly two, labeled
  `yes` and `no` in this order, so its `choice` is 1 for yes and 2 for no.
- An agent can attach 1 to 10 images with the optional `images` field of
  `ask_user`. Each item needs a `path` relative to `/workspace` and a `caption`
  of up to 120 characters. Captions count toward the 12 KiB question limit.
  PNG, JPEG, GIF and WebP files can be up to 10 MiB each and 30 MiB together.
  If any image fails, the tool identifies it by number and creates no question.
  Copies already saved may remain as other questions can use the same files.
- Open and closed questions in `GET /v1/questions` keep the ordered `images`
  with a caption, media type (`type`), pixel width and height, and size in bytes.
  The owner's browser or mobile device can read each saved copy with
  `GET /v1/conversations/{id}/questions/{number}/images/{index}`, starting at
  index 0. Replacing the original file leaves the copy unchanged. A missing
  question, missing or changed copy, or deleted sandbox returns 404. A temporary
  failure returns 503. Image responses have `Cache-Control: no-store` and
  `X-Content-Type-Options: nosniff`.
- The same agent can call `request_merge` for a merge request on the connected
  GitLab or a pull request on github.com. Pandbox watches each site independently.
  Once checks finish, eligible cards appear in `merges` in `GET /v1/questions`.
  A new commit takes the card out of the list while its checks run. GitHub
  cards have `merge.host` set to `github`. GitLab cards omit it. GitHub uses a
  merge commit when allowed, then squash, then rebase in order of preference.
  The latter two appear in `merge.merge_method`.
  `merge.can_delete_branch` tells whether a merge may delete the source branch,
  and `merge.delete_branch` is the user's latest choice in the repository named
  by `merge.host` and `merge.project`. A pending merge changes it on the other
  cards at once. Undo or a refusal restores it, and a confirmed merge saves it.
  Closing, returning, or merging on the site does not change it.
- `POST /v1/conversations/{id}/merge-requests/{number}/decision` takes
  `action` (`merge`, `merge_delete_branch`, `close` or `return`), the displayed
  `sha` and an optional comment in `text` (required for a return). With
  `undo: true`, a merge also needs the displayed `target_branch`. The decision
  appears in `pending` with an initial five-second countdown. Follow `can_undo`
  even after `undo_until`. While the decision is pending, `waiting_since` marks
  the first temporary failure. Pending `merge`, `merge_delete_branch` and `close`
  decisions expire ten minutes after `undo_until`. This limit does not apply to `return`.
  An uncertain write enters `checking`. Pandbox reads the outcome without repeating
  the write. Without Undo, a successful immediate decision returns 204.
  GitLab requires the `api` scope for merge and close. GitHub requires write
  access. After a GitHub merge, branch deletion requires the same repository
  and the original head commit. Failure to delete leaves the merge intact.
  Both sites use the existing `gitlab_forbidden`, `gitlab_limited` and
  `gitlab_unavailable` error codes.
- `GET /v1/conversations/{id}/merge-requests/{number}/pipeline` reads GitLab
  pipeline jobs with Code Quality findings or GitHub checks and statuses in
  the same format. Both endpoints accept the owner's browser session or
  mobile device token. Every outcome reaches the agent as a message, including
  decisions made on the host. After a merge, Pandbox reports checks on the
  resulting commit.
- To send files with input, upload them to the conversation's sandbox first.
  Pass the uploaded names with `attachments`. The participant receives their
  sandbox paths. Editing a message keeps its existing attachments.
- A turn cancel targets the specified participant and the turn that was active
  when the operation was accepted. Wait for the operation's terminal state.
  Stopping the conversation waits for the participant processes to end.
- Create, send and cancel use the `Idempotency-Key` header. Repeat the same
  request and key after a lost response. Pandbox returns the same recorded
  resource and rejects a different request with the same key. Create keys
  are scoped to the owner. Message and cancel keys share a space within the
  conversation.
- A send can carry `client_ref`, a client's reference for one logical send:
  16 to 64 characters from `A-Z a-z 0-9 _ -`. Absent, `null` and `""` all mean
  none. Generate it and the `Idempotency-Key` as two independent random values
  (for example two UUIDs), and freeze both with the request: a retry repeats
  the same body. A reference equal to the key is `400 invalid_request`; a
  missing key is `400 idempotency_key_required` first. The reference is part of
  the request, so the same key with another reference, or none after one, is
  `409 idempotency_conflict`, and that error carries no message and no
  reference.
- The reference comes back unchanged as `client_ref` on the message (the 202,
  GET, PATCH, DELETE and the error envelopes that carry the message) and on its
  `user.input` event, in `/history` pages and on the event stream. It is
  immutable: an edit, a delivery, a cancel and the archived outcome keep it. A
  client matches it only against its own unconfirmed rows in one conversation,
  in either order of the 202 and the event. It is a correlation hint, not an
  identity: the server neither enforces nor promises uniqueness, never merges
  two messages by it, and `message_id` stays the row's key. Two messages with
  one reference are a client error. A replay of the request makes no second
  event, so no second Telegram or Mattermost quote; neither messenger ever
  shows the reference, and logs never carry it. Messages sent without one
  (older ones, messenger input, partner and sandbox messages) have no
  `client_ref`; clients must cope with its absence.

## Snapshot and cursor

`GET /v1/conversations/{id}` returns the current conversation and participant
state. The snapshot's `state_seq` is the last event reflected in that state.
Its `event_seq` is the last event published to the stream. A higher
`state_seq` means some events still await publication.

Keep a cursor per conversation for the last event or gap processed. Load and
render the snapshot, then resume the stream from that cursor. An event at or
below the snapshot's `state_seq` can fill in history but must not be applied
to the snapshot again. Apply later events to update live state.

Use the participant's `role` and `generation` to identify a process
generation. A later generation ends still-open tools and background tasks
of the previous one without implying a successful outcome. Treat IDs as
opaque. For history, deduplicate events by installation, conversation and
sequence. For tools and background tasks, include the role and generation in
the key. For turns, include the role.

Unknown values are usually omitted. Some context and compaction figures use
`null`. Use provider-reported source times and durations when available.
The event's `at` timestamp is when Pandbox recorded it.

## Events

`GET /v1/conversations/{id}/events` returns `text/event-stream`. Resume with
`Last-Event-ID` or the `after` query parameter. The default cursor is zero.

| SSE frame | Data |
|---|---|
| `conversation` | One event described below. The frame ID is the event's `seq`. |
| `gap` | Missing `from_seq` through `through_seq` in retained history, with reason `retention_expired`. Advance the history cursor through the range. |
| `caught_up` | The served `seq`, current `state_seq`, and each participant's role, generation and process or runtime stream identity when known. Sent once after the backlog. |
| `end` | The final `conversation` snapshot. Sent after the terminal conversation's tail. |
| `error` | An error `code` and `retryable` where provided. Reconnect with the last processed cursor if retryable. |

History is retained by size under the conversation-history setting. A retention
gap does not remove the state reflected in the snapshot. An `agent.output_gap`
reports missing process output instead. Its process cursors are separate from
the conversation sequence.

### Envelope

Every event has `conversation_id`, `seq`, `type`, `at` and `data`.
Participant events can add `role`, `agent`, `generation`, `execution_id`
and `turn_id`. Treat unknown fields and event types as forward-compatible.
The stream exposes a bounded view of text, tools and subagent output.

### Types

Fields may be absent when they do not apply or are unknown.

| Type | Event data |
|---|---|
| `conversation.status` | `status`, `reason`, and `idle_seconds` for an idle stop. With the reason `sandbox_ready` the owner's history adds `instructions_follow: true` when each agent gets instructions from Pandbox with its first message, and with it `asks_questions: true` when the agent can put questions to the user. `environment_guide` is the text the sandbox prepared for the instruction files of its agents, as it was when the conversation became ready; an older sandbox runtime does not report it. |
| `pair.resumed` | `reason` when a conversation stored by an older release is resumed. |
| `agent.status` | `state`, `reason`, `generation`; when relevant, `phase`, `code`, `execution_id`, `waiting`, `exit_code`, and `stderr_tail`. |
| `agent.turn` | `phase`, `kind`, `started_at`, `message_ids`. Completion can include `status`, `model`, `effort`, `service_tier`, `completed_at`, `duration_ms`, `usage`, `usage_incomplete`, `output_gap`, `failure`, and `reason`. |
| `agent.text` | `text` is a complete text item. |
| `agent.tool` | `tool_id`, `phase`, `name`, `input`, `output`, `is_error`, `exit_code`, `started_at`, `completed_at`, and `duration_ms`. |
| `agent.file.export` | `export_id`, `name` (safe basename) and `size` in bytes. The web conversation offers the file for download while the sandbox is running. If a connected chat can receive files, the file is also queued for it, and the web download works only while the same sandbox runtime still holds the same bytes. Otherwise Pandbox saves a copy in the sandbox, and later changes of the original file or a restart of the container do not affect the download. This event confirms admission, not delivery to the chat. |
| `agent.context` | `model`, `used`, `window`, `threshold`, `percentage_base`, `limit`, and `percentage`. |
| `agent.compact` | `occurrence_id`, `trigger`, `threshold`, `before_tokens`, and `after_tokens`. |
| `agent.background` | `task_id`, `phase`, and `description`. |
| `agent.stream` | `state` and `runtime_incarnation` for Pandbox's connection to a participant process. |
| `agent.output_gap` | `from_cursor`, `through_cursor`, and `reason` for process output Pandbox could not read. |
| `agent.notice`, `agent.notice.delivered` | `message_id`, `to`, and, on the initial notice, `reason` and `text`. |
| `agent.process` | `reason` for a confirmed participant process start. The owner's history (`GET /v1/conversations/{id}/history`) adds `instructions`, the exact instructions Pandbox prepared for this start. It is absent when there was none, and for a resumed Codex thread, which keeps the text of its first start. |
| `agent.messenger` | `state` (`on` or `off`): a resumed Codex thread accepted the notice that the messenger between sandboxes was switched. The owner's history adds `text`, the exact text of the notice. |
| `agent.subagent` | Identifiers and status of subagent work, including `kind`, `phase`, `tool_id`, `name`, `status`, `tool`, `parent_tool_use_id`, `agent_id`, `task_id`, `thread_id`, and `reason`. |
| `user.input` | `message_id`, `to`, `text`, `delivery`, optional `attachments` with `file` and `path`, `from_web: true` for an input admitted from a browser principal, `client_ref` when the send had one, and `question_id` when the input answers a question of the agent. With `question_id` and `from_web: false`, Pandbox itself writes about a merge request. The owner's history adds `card` with `decision` or `update`, what the message says about its card. A later `message.edited` of the message ends them. |
| `message`, `message.refused` | Participant-to-participant messages. Accepted messages include `message_id`, `from`, `to`, `from_agent`, `to_agent`, and `text`. A refusal includes `from`, `to`, `code`, and `reason`. |
| `message.sending`, `message.delivered` | `message_id`, `to`, and the `generation` being written or the confirmed `turn_id`, respectively. |
| `message.dropped`, `message.unknown`, `message.requeued` | `message_id`, `to`, and `reason`. Requeued input was not delivered and returns to accepted. |
| `message.edited` | `message_id`, `revision`, `text`, and any retained `attachments`. |
| `sandbox.message` | `message_id`, `direction`, `from`, `to`, `text`, and `admission` for sent messages. Endpoints identify the sandbox, session and conversation. |
| `sandbox.message.refused` | `sandbox`, `code`, `reason`, and, when the destination is known, `message_id` and `to`. |
| `user.question` | `question_id`, `phase` and `question`. Phase `asked` adds `context`, `problem`, `options` with `label`, `pros`, `cons` and `effort_hours`, `recommended` (the number of an option, from 1), `reason`, `blocks_task` and optional `details`. Phase `answered` adds `message_id` and `choice` with `choice_label`, `answer` (the user's own text or comment), or both. Phase `withdrawn` adds `close_reason`: the agent closed the question. Phase `room_closed`: the conversation ended first. Only `answered` is a decision of the user. An event with `merge_url` identifies a merge request or pull request. Phases include `checks` (waiting for checks) and `open` (the user is asked; adds `done`, `checked` and `attention`), then `merged`, `closed` or `returned` with an optional `answer`, or `failed` (checks failed), `draft`, `lost` (Pandbox lost access or reached the limit of consecutive failed reads), `withdrawn` or `room_closed`. |
| `operation.state` | `operation_id`, `kind`, `state`, `state_reason`, `target_turn_id`, and when known `message_id`, `answer`, and `target_end`. |

Codex output events can include `data.author_selection` with the model
and effort confirmed for the producing generation. Usage belongs to the turn
that reported it. Missing usage is distinct from zero usage.

See the [Claude](../testdata/contract-fixtures/claude/events.sse) and
[Codex](../testdata/contract-fixtures/codex/events.sse) event fixtures for
examples.

## Service-controlled turns

A service credential with `sessions:write` and `executions:write` can adopt a ready
headless sandbox for a solo Conversation. Create binds the Conversation to the
sandbox's logical launch. A repeated Create with the same key returns that
Conversation. Provider processes start only when a turn is admitted.

Each operation key binds one prompt, trusted instructions, a relative result
path and an absolute deadline. An authorized caller can read back the same key
after a lost response. A successor must name the current key after release.
The result endpoint can read only the bound file, up to 256 KiB, after the
recorded turn completes and its execution resources drain on the same sandbox
incarnation. The caller records the disposition before releasing the turn.
A stopped turn cannot be dispatched again.

The sandbox history endpoint returns the current feed in `current` and the
readable history membership in `conversations`. An open Conversation takes
precedence over a stopped canonical launch binding, including when an older
release reopened the sandbox during rollback. When that separate Conversation
stops, the canonical feed becomes current again. A single older record remains
current when there is no canonical binding. Multiple older closed records
without a binding have no default. Each history remains readable by its
original ID.

An owner can list the authorized IDs with `GET /v1/sessions/{id}/conversations`
and open `/workspace/sandboxes/{sandbox-id}?history={conversation-id}` in the
browser. That page is read-only, including when it opens the current
Conversation or a retained sandbox. The sandbox page opens its current feed
directly. Historical membership remains available through the owner API.
