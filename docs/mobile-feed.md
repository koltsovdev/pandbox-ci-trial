# Mobile conversation feed, schema 1

This is the read contract for a device signed in as the owner. The [OpenAPI document](../api/openapi.yaml)
defines the wire fields. The [JSON examples](../internal/mobileview/testdata/) use synthetic data.
Routes below are relative to `/v1/conversations/{id}`, where `id` is the conversation ID.

## Opening and following a conversation

Use the workspace session and `GET /v1/sessions/{id}/conversations` to choose a conversation.
If `current` is null, offer the available conversations. Refresh the list on a workspace
`conversation_list` signal for that session and on a new workspace snapshot.
Read the conversation itself separately for status and participants.

| GET | Purpose | Successful body |
| --- | --- | --- |
| `/feed` | Start at the newest retained entries | `FeedPage` with `changes`, even when empty |
| `/feed?before=…` | Continue toward older origins | `FeedPage` or `FeedReset` |
| `/feed?around_question=6` | Jump to the card numbered 6 in this conversation | `FeedPage` containing `q:6` |
| `/feed?around_seq=4218` | Jump to a place in the journal, such as the first unread message | `FeedPage` whose range has 4218 |
| `/feed?after=…` | Fill a gap toward newer origins after a jump | `FeedPage` or `FeedReset` |
| `/feed/changes?after=…&open=t:17,t:32` | Continue live changes and check visible open tools | `FeedChanges` or `FeedReset` |
| `/feed/tools/17?rev=22` | Read the stored display input and output on expansion | `FeedToolDetail` |
| `/feed/tools/17?rev=22&cursor=…` | Continue the same tool revision | `FeedToolDetail` |

Each request requires `mobileBearer`, including every continuation. Check access to the
conversation by owner before reading its journal. Browser sessions and service tokens cannot use
these routes. The raw browser `/history` remains closed to devices. Serve every device response
with `Cache-Control: no-store`. Keep cursors opaque, scoped to this conversation and read purpose.
A cursor confers no access. Use one page selector at most.

Open the conversation SSE `/events` and read the tail, or continue a held tail from its live cursor.
On a `conversation` signal, `caught_up` or foreground return, read state and changes. Combine signals
during a read into one follow-up. Resume SSE with its numeric `Last-Event-ID`. Keep that number
separate from the opaque feed cursors. On `gap` reconcile retention through changes. On `end`
finish reading the remaining changes and stop reconnecting. No timed history reads are needed.

## Conversation header

Read each participant's optional `context` from `GET /v1/conversations/{id}`.
`used` counts measured tokens and can be zero. An absent context means no current measurement.
The optional `limit` is the web header denominator. The server uses the reported limit first,
then the compaction threshold for a threshold-based measurement or the window otherwise.
An unknown or nonpositive denominator is omitted. Show both counts as received, even above
the limit, and cap only the meter at 100%. See [conversation.json](../internal/mobileview/testdata/conversation.json).

A new measurement or completed compaction signals `conversation` on the ordinary event stream.
The header keeps the latest measurement across compaction and process generations until
another measurement arrives. Codex can report the new count just before compaction completes.
The mobile response omits a Codex measurement when its recorded model and the displayed
model are both known and differ. Claude can report a resolved name for a requested alias,
so its latest measurement is shown as on the web.
Changing the requested model of an idle or unavailable participant can update only the stored
conversation. It does not change the workspace session's agent selection.
An already open screen on another device refreshes on the next
`conversation`, `caught_up` or foreground return. Do not poll.

The line below the header comes from the workspace session's optional `recap.summary`.
It describes the sandbox and is also available from `GET /v1/sessions/{id}`. The server omits it
when recap is disabled or a task description takes precedence. Hide it in archived history.

## Applying a response

1. Check `schema` before decoding. Stop on an unsupported version. Ignore new fields and codes.
   Show the plain `fallback_text` for an unfamiliar kind or unreadable payload. It must make sense
   on its own and contain no raw arguments, diagnostics or paths.
2. Raise the retained lower bound to the largest `floor` seen, even on a stale response. Drop all
   origins at or below it and trim both covered intervals. A valid cursor below the retained
   boundary or from an old schema returns HTTP 200 with `reset.reason_code` of `below_floor` or
   `schema_changed`. Clear both intervals and cursors, keep the floor and start at the tail once.
   A cursor exactly at the floor can still read changes after it.
3. Sort by `(origin_seq, id)` using UTF-8 byte order. Each item contains its whole current value.
   Use the largest `rev` per ID. `at` belongs to the origin, `updated_at` to the revision. Times
   are RFC 3339 UTC with up to nine fractional digits. Sequence values fit positive signed 64-bit
   integers, with zero allowed for an empty journal boundary.
4. A page covers the inclusive `range.from_seq…range.through_seq` of **origins**. An inverted
   range is empty. `through` bounds the journal facts used for the entire response. Each row
   includes revisions through that boundary, even beyond the page's origin range. In the range,
   remove a missing row only if its held revision is at most `through`. Reject a page older than
   the last applied live boundary and read it afresh. An empty page can still advance a cursor.
5. Changes add or replace rows and preserve unmentioned rows. Apply them in both loaded intervals,
   extending the live end. Leave an unseen origin below the tail and outside the jump interval
   for the page that eventually covers it. Keep the tail's `changes`, then the latest `next`, as
   the only live cursor. Follow `more: true` immediately, even with no items. A read can stop partway
   through the effects of one source event, so derive no cursor from `through` or the largest item ID.

Every encoded response fits 4 MiB including JSON escaping. Each item fits 3 MiB. Cut display text
on a UTF-8 boundary and mark it `truncated`. The same retained origin and revision have identical
durable fields on every route. Work and size limits must leave the cursor before any unserved
change. A read unable to make a first step returns a temporary error.
The reader aims for 50 items or 256 KiB, allowing one larger item. After 2.5 seconds it
stops adding work and finishes the proven range within a four-second request budget.
Pages, changes and expanded details share two concurrent reads per device and four per
server. Excess requests receive 503 `feed_unavailable` and `Retry-After: 2`.

Retention can remove a tool start or a plan's turn start while keeping the result or snapshot.
A fresh page can then show a standalone event that an existing client dropped with its old origin.
The clients converge when that range is read again. See the three `feed_floor_*` examples and
[the wire types](../internal/mobileview/feed.go).

## Questions and merge requests

One `kind=question` row per conversation and Questions number, with ID `q:<number>`.
A GitLab IID is separate. Use the first retained `user.question` event for `origin_seq`, `at` and
authorship. Use the latest through the read boundary for `rev`, `updated_at`, `state`, the question
or merge title and the recorded choice, answer or close reason. An update never moves a retained
card. If retention removed the origin, evict it before applying a surviving phase with the same ID
at its first retained position. Recheck the floor before returning the page.

`data.card_kind` is `question` or `merge_request`. `data.text` holds up to 512 UTF-8 bytes.
`choice` is one-based and may have `choice_label`. A free answer or a merge comment may have
`answer` without a choice. Use the conversation ID and `data.number` to open the current
Questions card if available. A retained historical row outlives the bounded list of closed cards.
Read the current card for images, available actions and pending decisions. The journal shows
recorded phases only.

| Recorded phase | Additional row when the origin is outside the loaded page |
| --- | --- |
| Question `asked`, `withdrawn`, `room_closed` | None |
| Question `answered` | Owner reply |
| MR `checks`, `open`, agent `withdrawn`, `room_closed` | None |
| MR `merged`, `closed` | Owner decision or automatic Pandbox report for an external change |
| MR `returned` | Owner reply |
| MR `failed`, `draft`, `lost` before merge | Pandbox report |

The additional row is the actual `user.input` message to the agent, with its own message ID,
delivery state and `data.question_number`. The `input` filter denotes the owner and `system`
denotes Pandbox. The phase and this message are saved together, but page boundaries and filters
can separate them. Reports after a merge leave the card merged. Never invent a second card or
a message for a phase that lacks one.

### What a reply or report says

`data.text` is what the agent reads. Never take it apart. A message with `question_number` can carry
`data.card` and exactly one of `data.decision` (the owner's reply) and `data.update` (the Pandbox report).
They are saved with the message and do not change when the card does.

* `card` names the question, or the merge request with its `host`, `reference` and `url`. `text` can be
  absent when Pandbox lost access before it read the title.
* `decision.comment` is the whole comment, or the whole answer when `type` is `own`.
* `source_branch` of a merge is what the owner asked for, not what became of the branch.
* With `failed_jobs_more` both counts mean "at least", so do not show an exact remainder. An absent
  count means zero only without this flag.
* `reason_code` of `decision_unknown` means access was lost after the owner's decision was sent.
  Say that its outcome is unknown.

Show the message by its text when the three fields are absent or `type` is unfamiliar. They are absent
on messages stored before the server wrote them and on a message whose text was edited.
`feed_answers.json` holds one message of every kind.

Defer only the Pandbox `ask_user`, `close_question` and `request_merge` tool rows until their
result is known. A successful card operation is represented by the card alone. A refused call
remains a visible tool with its result. Use the known tool names and structured outcome or the
success formats covered by `TestTheFeedKnowsTheCallsOfItsCards`. Keep an unrecognized result visible.
Ordinary tools appear as soon as they start.

### Reading the examples

* `feed_questions.json` followed by `feed_questions_changes.json` updates `q:6` and `q:7`
  in place. The answer and the automatic report are separate messages.
* A later opening with `feed_questions_tail.json` covers 4520–4540. The two messages are
  visible, and neither card originated there. Following `before` gives
  `feed_questions_before.json` with both cards already updated, at 4502 and 4510.
  The IDs and revisions match the first scenario.
* From that same tail, `around_question=6` gives `feed_questions_around.json`, covering
  4501–4509. Keep the tail and its live cursor. Show the missing interval 4510–4519 explicitly.
  The jump page's `after` returns `feed_questions_after.json`, which fills that interval.
  All three paths yield the same four rows.

### Joining a jump to live history

A jump is one bounded lookup and page read, with the target included before spending remaining
space on neighbors. It may contain the target alone.

`around_seq` takes any published sequence, for example `first_unread_seq` of a session card. The page
covers it even if no row begins there, as with the result of a tool: the row of that tool belongs to
its start, which may be on an older page. Up to five rows before the place are included, in at most a
quarter of the space the target leaves, and the rest of the page goes to the rows after it. A place at
or below `floor` is removed: the page then starts at the earliest retained sequence. One above the
published events is refused with 400 `invalid_request`. Send it only to a server whose `mobile_access`
has `feed_around_seq`. Older ones refuse the parameter.

If the first interval is already loaded, returning from its Questions card can just restore the
scroll position. Otherwise maintain one additional interval for the jump. A different distant jump
replaces that interval.

Compare **range boundaries**, including gaps between pages with no visible items. While the
jump interval's high end plus one is below the tail's low end, show a load control between them.
Use the jump's `after` to extend upward in sequence or the tail's `before` to extend downward.
Keep the outer cursors. Once adjacent or overlapping, merge by ID and revision, keep the oldest
edge's `before` and the live cursor, and stop gap reads even if the last page supplied `after`.
Only the tail supplies the initial live cursor. If the tail is absent, read it independently.
A full tail restart discards the jump interval. Never advance across a hole on the basis of
a single item, a live change or a page's `through`.

## Reading tools

A collapsed `tool` row shows `data.name` and a one-line `summary` up to 256 UTF-8 bytes.
Use the command, target or query when available, otherwise the name. The input and output previews
are limited to 4 KiB and 16 KiB. `input_truncated` and `output_truncated` indicate preview cuts only.
Render all of these fields as untrusted text.

Match starts and results by adjacent events of the same tool ID, role, generation and execution,
even across turns. An unmatched result is a standalone row. State is `open`, `completed`,
`failed` or `ended` without a confirmed result. A later completion can supersede `ended`.
An open tool has a transient `liveness` of `running`, `reconnecting` or `unknown`.
The server can report `unknown` without a `reason_code` when a check times out or is cancelled,
the server has used all checks allowed for this response, or the live state has not yet
reached the event sequence in the response's `through` field.
The same applies when a legacy start event lacks the tool ID, role, generation or execution ID,
or when the server cannot match the call to the participant's current stream.

If the start event has all four identifiers and the participant lost output after the call began, the result may be missing.
Both the row and later checks report `unknown` with `reason_code` set to `output_gap` even if
the live process still lists the tool. A gap in another participant's output has no effect.

Send up to 64 open item IDs in `open`, visible first. Apply a check of at least the held
`checked_through`, newest received on a tie. Clear confidence on disconnect. A durable
completion takes precedence. The feed describes gaps, reused IDs and cross-turn matches in
`incomplete.reason_code`.

Expand with the displayed `origin_seq` and `rev`. Read only the stored web display fields
`input` and `output`. As in web `toolDetails`, prefer the latest full input from either event
over any recovered short copy. Set `input_recovered` only when relying on that copy.
Exclude provider payloads, internal execution IDs, working directory metadata and diagnostics.
The owner can see the same commands and results as on the web, including secrets or paths
typed into commands or printed by them. Never log content. Keep expanded details in memory
only and discard them on collapse, sign-out or loss of access.

* Check device, owner, conversation, retained origin and revision on every part. Bind each
  continuation to the conversation, tool origin, revision and position. A cursor used with
  different parameters is invalid. A valid request for a revision that has since changed
  is stale.
* Send input first, then output. Each part contains at most 512 KiB of combined UTF-8 text
  before JSON escaping. Split only between code points. Append each field separately without
  inserting separators. Follow `next` until absent. A stored empty string is sent explicitly.
  A field absent from every part was unavailable.
* For recorded output, `output_shortened_in_storage` is true for a proven storage cut and false
  for output stored as received. If provenance is unknown, omit it. In that case show neither
  “complete” nor “truncated”. A trailing ellipsis proves nothing. This flag says nothing about
  truncation upstream of Pandbox.
* If open or changed, return 409 `tool_detail_stale` even on a continuation. Discard every
  accumulated part. Keep the preview, wait for a finished revision via feed updates, then start
  again without a cursor if still expanded. Discard a late response whose ID or revision no
  longer matches. Examples are in `feed_tool_detail*.json` and `feed_error_tool_detail_stale.json`.

## Other rows

* `user_message` and `agent_message` track edits and delivery separately from the item's revision.
  Remove only proven service-added labels and attachment blocks. If separation is uncertain,
  set `data.incomplete.reason_code=text_composed`, preserve reliably isolated text and all
  attachment names, and use an empty text with a readable `fallback_text` when nothing can be
  isolated. Never substitute the original composed string. This rule applies to the feed.
* `sandbox_message` carries the other sandbox, direction and delivery or admission state.
  `agent_text` and `thinking` carry display text. Attribute agent activity to `role` (primary
  or peer), `agent`, `generation` and `turn_id` when recorded. Apply every filter named in
  `visibility.all_of`.
* `plan` carries the latest snapshot per turn, up to 200 steps of 2 KiB each. An empty
  untruncated plan clears it. `turn_outcome` records the result and any output gap.
  When present, display `data.local_command_result` as plain text. The optional
  `data.truncated` is true if storage or the encoded item limit shortened that result.
  See `turn_outcome_local_command` in `feed_items.json`.
  `notice` uses a code and a plain fallback for remaining visible system events.
* `file_export` uses `/history/{origin_seq}/file`. Message attachments use
  `/v1/sessions/{id}/files/{name}` with the session ID and encoded filename. Both downloads
  are bounded at 10 MiB. An uploaded file can change or disappear. An export must match the
  recorded bytes. Decode image attachments only after a successful download.

## Errors and rollout

Pandbox errors use the standard `{error: {code, message}}` body. See the `feed_error_*` examples.
A proxy can return 429 without JSON. Handle 429 and 503 by status on all three routes, including
each tool continuation. Honor `Retry-After` in seconds or wait briefly if absent. Retry the same
request once without advancing its cursor. On another failure keep the pending read for the
next signal or a manual retry. After SSE `end`, finish reading changes through the final sequence
even if a retry is delayed. Keep a manual retry available without reopening the finished stream.

| HTTP | Code | Recovery |
| --- | --- | --- |
| 400 | `invalid_request` | Correct the selectors, sequence values or list of open IDs. |
| 400 | `invalid_cursor` | Discard the bad cursor. For pages or changes preserve displayed data and try the tail once. For a tool restart that revision once. |
| 401 / 403 | Device authentication or access failure | Follow the mobile session rules. |
| 404 | `not_found` | No readable retained target. Keep a tool preview or show that the card is unavailable. |
| 409 | `tool_detail_stale` | Discard partial content and wait for the updated tool. |
| 429 | Rate limited, possibly without a body | Retry once after the delay described above. |
| 503 | `feed_unavailable` | Retry once after the same delay. |

A missing, expired or inaccessible conversation, a missing question and a number belonging only
to another conversation all give the same generic 404. Resolve each number locally. An expired
card in the current Questions list can still have retained journal events.

Build indexes on the existing `conversation_events` collection in the background with
`KeepFeedIndexes`. Add a partial index on `(conversation_id, data.question_id, seq)` filtered by
`type = user.question` alongside the message, tool series, closing and turn indexes. This permits
bounded first and last phase lookups without scanning history. The live Questions list alone
loses older closed cards. No history rewrite or new collection is required.

The build consumes database resources but does not block server startup or general readiness.
Until all five indexes are ready, feed reads return 503 `feed_unavailable` with
`Retry-After: 30`. Avoid a full scan during the build. If even one origin or change cannot
be resolved within the read budget, return 503 with a retry delay. Cancel the worker on
shutdown and wait for it before closing storage.
