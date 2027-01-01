import type { ConversationSnapshot, ConversationSummary, HistoryCursor, HistoryPage } from "./features/conversationHistory/types";
import type { MessageFilterCategory } from "./features/conversationHistory/messageFilterCategories";
import type { SessionGroup } from "./features/sessionGroups";
import type { StorageView } from "./features/statistics/types";
import type { AgentKind, LaunchKind } from "./agents";
import {
  sentHTTPRequest,
  receivedHTTPBody,
  utf8ByteLength,
} from "./trafficStats";
import { authRequest } from "./features/auth/authRequest";
import { APIError, retryAfterMilliseconds } from "./httpError";
import {
  settleTransition,
  type AuthTransitionTicket,
  type AuthTransitionOptions,
} from "./features/auth/authTransition";
export { APIError, retryAfterMilliseconds } from "./httpError";
export { advanceAuthContext } from "./features/auth/authContext";
export {
  beginAuthTransition,
  cancelAuthTransition,
} from "./features/auth/authTransition";
export type {
  AuthTransitionTicket,
  AuthTransitionOptions,
  AuthTransitionSettlement,
} from "./features/auth/authTransition";
import { diagnoseConnection } from "./connectionDiagnostics";
export interface ExecutionOutputPolicy {
  revision: number;
  execution_output_storage_limit_bytes: number;
  effective_limit_bytes: number;
  retained_bytes: number;
  usage_known: boolean;
  usage_observed_at?: string;
  status: "applied" | "applying" | "blocked";
  reason?: string;
}
/** The stored conversation history: its limit and last estimated use. */
export interface ConversationHistoryPart {
  name: string;
  used_bytes: number;
  records?: number;
  oldest_record_at?: string;
}
export interface ConversationHistorySettings {
  policy: {
    revision: number;
    conversation_history_limit_bytes: number;
    min_bytes: number;
    max_bytes: number;
  };
  usage: {
    state: "complete" | "estimating" | "failed" | "unknown";
    used_bytes?: number;
    over_limit: boolean;
    observed_from?: string;
    observed_at?: string;
    estimating: boolean;
    error?: string;
    collections: ConversationHistoryPart[];
    categories: ConversationHistoryPart[];
  };
}

export interface TimeZoneSettings {
  time_zone: string;
  revision: number;
}

export interface GitIdentity {
  name: string;
  email: string;
}

// Empty name and email mean nothing is saved and new sandboxes use default.
export interface GitIdentitySettings extends GitIdentity {
  revision: number;
  default: GitIdentity;
}

export interface SandboxPoolAmount {
  nano_cpus: number;
  memory_bytes: number;
}

/** The saved sandbox limits. Revision 0: none were ever saved. */
export interface SandboxLimitSettings {
  revision: number;
  cpu_percent?: number;
  memory_gb?: number;
}

/** Null until Docker Engine capacity is known and current. */
export interface SandboxEngineCapacity {
  cpus: number;
  memory_bytes: number;
  observed_at: string;
}

export interface SandboxLimits {
  settings: SandboxLimitSettings;
  capacity: SandboxEngineCapacity | null;
  pool?: SandboxPool;
}

export interface SandboxPool {
  state: "active" | "blocked" | "unavailable";
  outcome: "protected" | "unavailable" | "close_sandboxes" | "not_confirmed";
  reason?: string;
  container_id?: string;
  budget?: { host_physical_cpus?: number; capacity: SandboxPoolAmount; reserved: SandboxPoolAmount; budget: SandboxPoolAmount };
  applied?: SandboxPoolAmount;
  cpu_update_pending?: boolean;
  sandbox?: SandboxPoolAmount;
  usage?: SandboxPoolAmount;
  affected?: string[];
  containers?: { sandboxes: number; services: number; preparation: number; outside: number };
}

export type OwnerFeedSource = MessageFilterCategory["ownerSources"][number];

export interface SessionGroupSettings {
  revision: number;
  groups: SessionGroup[];
}

export interface OwnerView {
  hidden_feed_sources: OwnerFeedSource[];
  group_by_repository: boolean;
  session_sort?: "activity" | "name";
  session_show: "all" | "pairs" | "solo";
  session_group?: "repository" | "groups" | "none";
  session_order?: "activity" | "created" | "name";
  show_automatic?: boolean;
  collapsed_sections?: string[];
}

export interface OwnerViewSettings {
  revision: number;
  view?: OwnerView;
}

export type OwnerTheme = "dark" | "light";

export interface ReleaseUpdateSettings {
  supported: boolean;
  enabled: boolean;
  revision: number;
  installed_version?: string;
  available?: { version: string; notes_url: string; command: string };
}
export type SandboxNameStyle = "badge" | "text";
export interface ThemeSettings {
  theme: OwnerTheme;
  revision: number;
  sandbox_name_style?: SandboxNameStyle;
}
import { newIdentity } from "./identity";

export type MattermostChannelHeaderMode = "off" | "without_context" | "full";

export interface MattermostSettings {
  server_url: string;
  public_url: string;
  detected_public_url: string;
  bot_id: string;
  bot_username: string;
  bound_user_id: string;
  agent_identity_override: "supported" | "not_supported" | "not_checked_yet";
  channel_header_mode: MattermostChannelHeaderMode;
  presentation?: ChatPresentation;
  binding_code_expires_at?: string;
  token_last_used_at?: string;
}

export interface MattermostSettingsInput {
  server_url: string;
  public_url: string;
  bot_token?: string;
  channel_header_mode?: MattermostChannelHeaderMode;
}

export interface ChatBindingCode {
  code: string;
  expires_at: string;
}
export type MattermostBindingCode = ChatBindingCode;

export type TelegramStatusCardMode = "off" | "without_context" | "full";

export type ChatAuthorDisplay = "automatic" | "line" | "bot_only";

export type ChatMessageSource = Extract<MessageFilterCategory, { messengerOptional: true }>["id"];

export interface ChatPresentation {
  thinking_details: boolean;
  author_display: ChatAuthorDisplay;
  disabled_message_sources?: ChatMessageSource[];
}

export type MattermostPresentationPatch = Partial<Pick<ChatPresentation, "author_display" | "disabled_message_sources">>;

export interface TelegramSettings {
  bot_id: string;
  bot_username: string;
  bound_user_id: string;
  privacy_off: boolean;
  status_card_mode: TelegramStatusCardMode;
  status_card_pin_unavailable?: boolean;
  presentation?: ChatPresentation;
  polling: boolean;
  token_last_used_at?: string;
  poll_problem?: string;
  binding_code_expires_at?: string;
}

export interface MFAStatus {
  type: "totp";
  enabled_at?: string;
  recovery_codes_remaining: number;
  recovery_codes_generated_at?: string;
  last_used_at?: string;
}
export interface Owner {
  id: string;
  username: string;
  setup_state: string;
  mfa_enabled?: boolean;
  mfa?: MFAStatus;
}
export interface AuthState {
  credential_type: string;
  mfa_enabled: boolean;
  mfa_required: boolean;
  recent_until?: string;
  token_action_until?: string;
  recheck_at?: string;
  session_expires_at?: string;
}
// Manager names the diagnostics it collects; a missing flag is off.
export interface CurrentSessionReply {
  owner: Owner;
  auth: AuthState;
  diagnostics?: { feed_open_timing?: boolean };
}
export interface LoginResult {
  next_action: "authenticated" | "set_password" | "verify_two_factor";
  owner: Owner;
  expires_at: string;
}
export interface ServiceToken {
  id: string;
  name: string;
  scopes: string[];
  created_at: string;
  last_used_at?: string;
  revoked_at?: string;
}
export type RepositorySource = "gitlab" | "github";
// Repository IDs are opaque V1 strings; clients never parse them.
export interface Repository {
  id: string;
  source: RepositorySource;
  path_with_namespace: string;
  name: string;
  default_branch: string;
}
export interface ToolSelection {
  name: string;
  version: string;
  full_access: boolean;
}
export type EnvironmentSelector =
  | { kind: "latest" }
  | { kind: "exact"; version: string };
export interface EnvironmentDefinition {
  componentOrder?: string[];
  tools: { id: string; selector: EnvironmentSelector }[];
  services: {
    id: "mongo" | "postgres" | "redis";
    selector: EnvironmentSelector;
    mongo_mode?: "standalone" | "replica_set";
  }[];
  browser?: { id: "playwright-chromium"; selector: EnvironmentSelector };
}
export interface LocalImage {
  engine_id: string;
  image_id: string;
  platform: "linux/amd64" | "linux/arm64";
}
export interface EnvironmentResolution {
  workspace_build_key?: string;
  local_image?: LocalImage;
  browser?: { id: string; version: string };
  workspace_image: string;
  environment_fingerprint: string;
  valid_until?: string;
  tools: { id: string; version: string }[];
  services: {
    id: string;
    version: string;
    image: string;
    mongo_mode?: string;
  }[];
}
export interface Preparation {
  identity: string;
  profile_revision: number;
  desired_fingerprint?: string;
  state:
    | "queued"
    | "running"
    | "retry_wait"
    | "blocked"
    | "failed"
    | "ready"
    | "unknown";
  stage: string;
  stage_started_at?: string;
  last_progress_at?: string;
  artifact_generation: number;
  progress_revision: number;
  attempt: number;
  max_attempts: number;
  infrastructure_retries: number;
  next_attempt_at?: string;
  source?: string;
  solving?: boolean;
  retry_available_at?: string;
  reason_code?: string;
  reason?: string;
  // Display name of the component the reason is about, e.g. "PostgreSQL".
  component?: string;
  // How the profile selects that component's version.
  selector_kind?: "latest" | "exact";
  failed_at?: string;
  can_retry: boolean;
  observed_at: string;
  percentage: number | null;
}
export interface ComponentVersions {
  latest_version: string | null;
  versions: MiseVersion[];
  total_count?: number;
  saved_release_count: number;
  next_page: number | null;
  catalog_revision: number;
  complete: boolean;
  fresh: boolean;
  retry_after_ms: number;
  server_time: string;
  published_at: string | null;
  latest: { observed_at: string; valid_until: string } | null;
  history_progress?: { pages: number; scanned: boolean };
  refresh: {
    phase: "idle" | "queued" | "running" | "retry_wait" | "failed";
    generation: number;
    attempts: number;
    next_attempt_at?: string;
    scheduled_refresh_at?: string;
    failure?: { code: string; message: string; occurred_at?: string };
  };
}
export type CatalogRequest =
  | { action: "ensure" }
  | { action: "retry"; expected_generation: number };
export interface PreparationQueueItem {
  build_key?: string;
  profile_id?: string;
  component?: string;
  version?: string;
  kind: "tool" | "workspace_environment" | "check";
  stage?: string;
  state: "active" | "queued" | "retry" | "blocked";
  started_at?: string;
  retry_at?: string;
  position?: number;
}
export interface PreparationQueue {
  queue?: { items: PreparationQueueItem[]; omitted: number };
  fresh_for_ms?: number;
  configured_concurrency: number;
  effective_concurrency: number;
  configured_revision: number;
  effective_revision: number;
  active_count: number;
  available_count?: number | null;
  queued_count: number;
  worker_state: "ready" | "unavailable" | "blocked";
  reason?: string;
  observed_at: string;
  revision: number;
  // The live Worker's service image observations, one per digest. Service
  // downloads run outside the preparation slots and never change the counts.
  service_images?: ServiceImageStatus[];
}
// Display only: a profile is admitted without its service images.
export interface ServiceImageStatus {
  id: string;
  version: string;
  image: string;
  state: "available" | "pulling" | "waiting_for_download" | "waiting" | "blocked" | "unknown";
  reason_code?: string;
  reason?: string;
  next_attempt_at?: string;
  observed_at?: string;
  // The viewer's own last sandbox start of this image in this release.
  last_start?: ServiceStartMark;
}
export interface ServiceStartMark {
  outcome: "started" | "failed" | "not_checked";
  stage?: ServiceStartFailure["stage"];
  reason_code?: string;
  exit_code?: number;
  at?: string;
}
export interface EnvironmentProfilesSnapshot {
  profiles: EnvironmentProfile[];
  server_time: string;
}
export type APIConnectionState = "connected" | "disconnected" | "connected_with_error";
export interface APIConnection {
 id:string; name:string; base_url:string; documentation:string; token_configured:boolean; revision:number; created_at:string; updated_at:string;
 state?:APIConnectionState; problem?:string;
}
export interface APIConnectionInput {profile_changes?:{profile_id:string; selected:boolean}[]; profile_ids?:string[]; name:string; base_url:string; documentation:string; token?:string; expected_revision?:number}
export interface EnvironmentProfile {
 api_connection_ids?:string[];
 api_connections_revision?:number;
  compact?: boolean;
  admission?: {
    state: "admitted" | "waiting" | "rejected";
    release_id?: string;
    reason_code?: string;
    preparation_id?: string;
    next_attempt_at?: string;
    metadata_fresh: boolean;
  };
  preparation?: Preparation;
  id: string;
  name: string;
  revision: number;
  definition: EnvironmentDefinition;
  // A definition edit waiting for verification; `definition` stays live until
  // the candidate is promoted.
  candidate?: {
    definition: EnvironmentDefinition;
    state: "verifying" | "failed";
    reason?: string;
  };
  desired?: EnvironmentResolution;
  ready?: EnvironmentResolution;
  status: "preparing" | "ready" | "failed";
  failure?: string;
  service_images?: ServiceImageStatus[];
}
export interface MiseTool {
  short: string;
  backend: string;
  description?: string;
  unavailable_reason?: string;
}
export type ComponentKind = "tools" | "services" | "browser";
export interface Component {
  kind: ComponentKind;
  short: string;
  name: string;
  description: string;
  purpose: string;
  symbol: string;
  aliases?: string[];
  featured?: boolean;
  unavailable_reason?: string;
}
export interface MiseVersion {
  version: string;
}
export interface ToolVersion {
  version: string;
  prerelease?: boolean;
  artifact_status:
    | "ready"
    | "queued"
    | "building"
    | "failed"
    | "will_be_prepared"
    | "unavailable";
  unavailable_reason?: string;
}
export interface ToolCatalog {
  name: string;
  latest_version: string;
  latest_releases: ToolVersion[];
  previously_used: ToolVersion[];
  checked_at: string;
  cached: boolean;
}
export interface TerminalLaunch {
  title: string;
  launch_kind: LaunchKind;
  argv: string[];
  working_dir: string;
  environment: string[];
  columns?: number;
  rows?: number;
  recap_enabled?: boolean;
}
export interface InitialTerminal extends TerminalLaunch {
  operation_id: string;
}
export interface InitialTerminalProjection {
  operation_id: string;
  title?: string;
  launch_kind?: LaunchKind;
}
export interface Provisioning {
  operation_id: string;
  revision: number;
  stage: string;
  substage?: string;
  tool?: string;
  version?: string;
  request_accepted: boolean;
  state?:
    | "running"
    | "retry_wait"
    | "failed"
    | "ready"
    | "canceling"
    | "deleted";
  service_id?: string;
  reason_code?: string;
  message?: string;
  attempt?: number;
  max_attempts?: number;
  next_retry_at?: string;
  started_at?: string;
  stage_started_at?: string;
  last_progress_at?: string;
  deadline?: string;
  cleanup_pending?: boolean;
  cleanup_blocked_reason?: string;
  tools_ready: boolean;
  workspace_started: boolean;
  workspace_prepared: boolean;
  initial_terminal_operation_id?: string;
  initial_terminal_ready: boolean;
}
export interface RuntimeIncompatibility {
  reason_code: string;
  observed_runtime: {
    reason_code: string;
    protocol: string;
    contract: string;
    requirement: string;
  };
  detected_at: string;
  stopped_at?: string;
  stage: "stopping" | "stopped" | "blocked";
  phase: string;
  blocked_reason?: string;
  next_retry_at?: string;
  attempt: number;
  revision: number;
}
export interface ProjectPreparation {
  state:
    | "not_configured"
    | "pending"
    | "running"
    | "succeeded"
    | "not_applicable"
    | "failed"
    | "canceling"
    | "canceled";
  phase?: string;
  generation: number;
  execution_id?: string;
  fingerprint?: string;
  started_at?: string;
  deadline?: string;
  finished_at?: string;
  last_confirmed_at?: string;
  reason_code?: string;
  message?: string;
  context_confirmed: boolean;
  feature_available: boolean;
}
export type AgentOption = { id: string; label: string };
/** One agent in GET /v1/agents: launch verdict and the V1 model and effort catalog. */
export type AgentCatalogEntry = {
  can_launch: boolean;
  reason: string;
  label: string;
  models: (AgentOption & { supports_effort: boolean })[];
  efforts: AgentOption[];
};
export type AgentCatalog = Partial<Record<AgentKind, AgentCatalogEntry>>;
export type AgentSelection = { kind: AgentKind; model: string; effort: string };
/** The messenger between sandboxes: off, the sandboxes of the same repository, or all of the owner's. */
export type MessengerMode = "off" | "project" | "all";
export type RecentConversationConfiguration = {
  participants: { role: "primary" | "peer"; agent: AgentSelection }[]; succeeded_at?: string;
  messenger?: boolean; messenger_scope?: "project"; ask_questions?: boolean;
};
export type RecentAgentModel = AgentSelection & { succeeded_at?: string };

/** Activity evidence of one execution. A runtime older than pending_since leaves it absent: activity unknown. */
export type ExecutionObservation = {
  execution_id?: string;
  observation_state: string;
  last_progress_at?: string;
  diagnostic_id?: string;
  pending_boundary?: string;
  pending_since?: string;
  pending_operations?: { boundary: string; started_at: string }[];
};

// Why a service did not start in this sandbox, from its first start or its
// last retry. It stays while a retry is recovering.
export interface ServiceStartFailure {
  stage: "not_started" | "exited" | "not_ready";
  reason_code: string;
  exit_code?: number;
  message: string;
  observed_at: string;
}

export interface SessionService {
  id: string;
  version: string;
  image: string;
  connection: string;
  state: "preparing" | "ready_at_start" | "ready" | "recovering" | "degraded" | "deleting" | (string & {});
  start_failure?: ServiceStartFailure;
}

export interface Session {
  display_title: string;
  title?: string;
  session_mode?: "pair" | "solo";
  session_integration?: "api" | "mattermost" | "telegram" | "none" | "unknown";
  /** `background`: no turn runs, only work that outlived one; `working` may be false beside it.
   * `uncertain`: only an incomplete task list says that work may still run. */
  conversation_activity?: { working: boolean | null; background?: boolean; uncertain?: boolean } | null;
  last_activity_at?: string;
  /** Its agent can put questions to the user. */
  asks_questions?: boolean;
  /** A program controls the latest conversation, even if it has ended.
   * Before the first chat, this marks a headless sandbox created through the API. */
  service_controlled?: boolean;
  open_questions?: number[];
  /** Unread messages in the conversation its view opens, 1 to 100. 100 means more than 99. */
  unread?: number;
  /** The `seq` of the first of them. Only with `unread`; servers before it leave it out. */
  first_unread_seq?: number;
  execution_observation?: ExecutionObservation | null;
  recap?: { summary: string; updated_at: string };
  recap_enabled?: boolean;
  recap_setting_revision?: number;
  task_description?: string;
  launch_mode?: "interactive" | "headless";
  repository_path?: string;
  repository_web_url?: string;
  checkout_branch?: string;
  checkout_commit?: string;
  agent_selection?: AgentSelection;
  agent_selection_revision?: number;
  view_revision?: number;
  first_work_ready_at?: string;
  runtime_reachable?: boolean;
  active_executions?: number;
  updated_at?: string;
  ready_for_work?: boolean;
  project_preparation?: ProjectPreparation;
  incompatibility?: RuntimeIncompatibility;
  id: string;
  display_identity?: {
    name: string;
    color_key: string;
    palette_version: number;
    background: string;
    foreground: string;
  };
  repository_id?: string;
  capabilities: string[];
  tools?: ToolSelection[];
  profile_id?: string;
  profile_revision?: number;
  environment?: EnvironmentResolution;
  services?: SessionService[];
  status: string;
  failure?: string;
  cleanup_pending?: boolean;
  provisioning_phase?: string;
  provisioning?: Provisioning;
  deletion_requested_at?: string;
  deletion_phase?: string;
  deletion_error?: string;
  operation_id?: string;
  last_delete_outcome?: string;
  close_check?: CloseCheck;
  initial_terminal?: InitialTerminalProjection;
  created_at: string;
}

export interface QuestionImage {
  caption: string;
  type: "image/png" | "image/jpeg" | "image/gif" | "image/webp";
  width: number;
  height: number;
  size: number;
}
export interface QuestionOption {
  label: string;
  pros: string;
  cons: string;
  effort_hours: number;
}
export interface QuestionForm {
  context: string;
  problem: string;
  options: QuestionOption[];
  recommended: number;
  reason: string;
  details?: string;
}
/** The place of a card on the Questions page and what it is about. */
interface CardPlace {
  /** Counts the questions and the merge requests of a conversation together. */
  number: number;
  question: string;
  asked_at: string;
  blocks_task: boolean;
  conversation_id: string;
  session_id: string;
  sandbox?: Session["display_identity"];
  repository?: string;
}
export interface QuestionAction {
  action_id?: string;
  conversation_id: string;
  number: number;
  kind: "answer" | "merge_decision";
  action?: MergeAction;
  sha?: string;
  target_branch?: string;
  state: "pending" | "executing" | "checking" | "cancelled" | "executed" | "failed";
  undo_until?: string;
  waiting_since?: string;
  can_undo: boolean;
  choice?: number;
  choice_label?: string;
  text?: string;
  reason_code?: string;
  reason?: string;
}
export type QuestionActionResponse = { action: QuestionAction; server_time: string };
export type PendingQuestion = (Question | MergeQuestion) & {
  action: QuestionAction & { state: "pending" | "executing" | "checking"; action_id: string; undo_until: string };
};
/** An open question. */
export interface Question extends CardPlace, QuestionForm {
  images?: QuestionImage[];
  last_action?: QuestionAction;
  state: "open" | (string & {});
}
/** A closed question keeps its wording, images and outcome. */
export interface ClosedQuestion extends CardPlace, Partial<QuestionForm> {
  images?: QuestionImage[];
  last_action?: QuestionAction;
  state: "answered" | "withdrawn" | "room_closed" | (string & {});
  closed_at?: string;
  choice?: number;
  choice_label?: string;
  answer?: string;
  close_reason?: string;
  message_state?: "accepted" | "sending" | "delivered" | "unknown" | "failed" | "canceled" | (string & {});
}
/** A merge request that waits for the user: its checks have passed. */
export interface MergeQuestion extends CardPlace {
  last_action?: QuestionAction;
  merge: {
    host?: "github";
    merge_method?: "squash" | "rebase";
    iid: number;
    url: string;
    done: string;
    checked: string;
    attention: string;
    source_branch: string;
    target_branch: string;
    /** The commit the user decides about. */
    sha: string;
    files: number;
    additions: number;
    deletions: number;
    /** The connected token may merge and close it. */
    can_decide: boolean;
    /** The full path. With `host` it names the repository. An older V1 sends none of these three. */
    project?: string;
    can_delete_branch?: boolean;
    /** The user's latest choice in this repository. */
    delete_branch?: boolean;
    /** Absent when the project has no pipeline for it. */
    pipeline?: { id: number; url: string; status: string; seconds: number; finished_at?: string; optional_failed?: number };
  };
}
export type MergeAction = "merge" | "merge_delete_branch" | "close" | "return";
export interface Finding {
  severity: "blocker" | "critical" | "major" | "minor" | "info" | (string & {});
  description: string;
  path: string;
  line?: number;
  url?: string;
}
export interface PipelineJob {
  name: string;
  stage: string;
  status: string;
  url: string;
  optional: boolean;
  seconds: number;
  runs: number;
  /** The Code Quality report of a failed job; `more` counts findings beyond these. */
  code_quality?: { unreadable: boolean; findings: Finding[]; more: number };
}
export interface PipelineJobs {
  jobs: PipelineJob[];
  /** The host has more jobs than these. */
  more: boolean;
}
export interface QuestionList {
  answer_max_chars?: number;
  pending?: PendingQuestion[];
  server_time?: string;
  open: Question[];
  /** Absent in the answer of an older V1. */
  merges?: MergeQuestion[];
  closed: ClosedQuestion[];
}
/** How many sandboxes the owner has and may have. Used can exceed a lowered maximum. */
export interface SandboxCount {
  used: number;
  maximum: number;
  ceiling: number;
  revision: number;
}
export interface SandboxNames {
  set: string;
  revision: number;
  sets: { key: string; label: string; examples: string[] }[];
}
export interface RecapDefaults {
  recap_enabled: boolean;
  revision: number;
}
export interface AgentMetadata {
  kind: AgentKind;
  activity: "idle" | "working" | "needs_input" | "unknown" | "error";
  model?: string;
  effort?: string;
  repository?: string;
  binding_state?: "unbound" | "bound";
  observer_state?:
    | "initializing"
    | "available"
    | "degraded"
    | "unsupported"
    | "unverified";
  model_state?:
    | "pending"
    | "known"
    | "stale"
    | "unavailable"
    | "not_applicable";
  effort_state?:
    | "pending"
    | "known"
    | "stale"
    | "unavailable"
    | "not_applicable";
  repository_state?:
    | "pending"
    | "known"
    | "stale"
    | "unavailable"
    | "not_applicable";
  revision: number;
  pending_input_count: number;
  status_reason?: string;
  status_reason_code?: string;
  observed_at?: string;
}
export interface TerminalResource {
  observation_managed?: boolean;
  transport_stale?: boolean;
  recap_revision?: number;
  recap?: { summary: string; updated_at: string };
  recap_enabled?: boolean;
  recap_setting_revision?: number;
  id: string;
  session_id: string;
  operation_id?: string;
  generation: number;
  title: string;
  title_revision?: number;
  title_updated_at?: string;
  launch_kind?: LaunchKind;
  agent?: AgentMetadata;
  argv?: string[];
  working_dir?: string;
  environment?: string[];
  state: "starting" | "running" | "stopping" | "ended";
  cleanup_status?: "unconfirmed" | "confirmed";
  cleanup_reason?: string;
  force_close_requested?: boolean;
  controller_epoch: number;
  display_state: "live" | "restoring" | "paused";
  display_reason?: string;
  start_failure_stage?: string;
  end_reason?: string;
  exit_code?: number;
  close_operation_id?: string;
  stop_requested_at?: string;
  closed_at?: string;
  runtime_incarnation: string;
  purpose?: "workspace" | "codex_login";
  target_generation?: string;
}
export interface TerminalControlView {
  state: "free" | "acquiring" | "held" | "reconnecting";
  owner_relation: "self" | "other" | "none";
  control_revision: number;
  controller_epoch: number;
  reconnect_expires_in_ms?: number;
  pending?: { outcome: "pending" | "busy"; reason: string };
  grant: boolean;
}
export interface CloseCheck {
  clean: boolean;
  modified_files: string[];
  untracked_files: string[];
  ignored_files: string[];
  local_commits: string[];
  stashes: string[];
  ahead_by: number;
  has_upstream: boolean;
  active_terminal: boolean;
  active_executions: number;
  active_file_writes: number;
}
export interface SessionResources {
  session_id: string;
  container_id: string;
  cpu_percent: number;
  memory_bytes: number;
  status: string;
  uptime_seconds: number;
}
export interface ResourceSnapshot {
  captured_at: string;
  total_cpus: number;
  total_memory_bytes: number;
  running_containers_memory_bytes: number;
  running_containers_cpu_percent: number;
  running_sessions: number;
  sessions: SessionResources[];
}
export interface PIDSample {
  sandbox_id: string;
  container_id: string;
  runtime_incarnation: string;
  observed_at: string;
  pids_current: number;
  pids_max?: number;
  pids_unlimited: boolean;
  pids_events_max?: number;
}
export interface ClaudeContextSettings {
 auto_compact: boolean;
 threshold: number;
 percentage_base: "threshold" | "window";
}
export interface IntegrationStatus {
  voice_max_seconds?: number;
  login?: CodexLogin;
  gitlab: boolean;
  github?: boolean;
  /** The user's OpenAI API key for voice input; never sent to a sandbox. */
  openai?: boolean;
  codex_connection: CodexConnectionStatus;
  claude_connection?: {
    context_settings?: ClaudeContextSettings;
    can_launch: boolean;
    state: string;
    reason?: string;
    revision: number;
    checked_at?: string;
    auth_method?: string;
    published?: boolean;
    check_running?: boolean;
    check_stage?: string;
    diagnostic?: string;
    subscription_limits?: SubscriptionUsage;
  };
}
/** Usage of a connected subscription. No windows is an answer: the provider limits nothing now. */
export interface SubscriptionUsage {
  plan?: string;
  measured_at: string;
  windows: SubscriptionWindow[];
}
/** One usage limit; its scope and duration identify it. */
export interface SubscriptionWindow {
  /** The model the limit is for: its name from Codex, an opaque key from Claude Code. A general limit has none. */
  scope?: string;
  duration_minutes: number;
  used_percent: number;
  resets_at: string;
  measured_at: string;
}
export interface CodexConnectionStatus {
  subscription_limits?: SubscriptionUsage;
  can_launch: boolean;
  credentials_saved?: boolean;
  instance_id?: string;
  recovery_reason?: string;
  runtime_revision?: number;
  state:
    | "not_connected"
    | "checking"
    | "connected"
    | "unavailable"
    | "reconnect_required";
  reason?: string;
  generation?: string;
  revision?: number;
  credential_revision?: number;
  checked_at?: string;
  last_success_at?: string;
  fresh_until?: string;
  fresh_for_ms?: number;
  client_observed_at?: number;
  client_fresh_until?: number;
  client_source_healthy?: boolean;
  access_expires_at?: string;
}
export interface CodexLogin {
  id: string;
  status:
    | "starting"
    | "waiting"
    | "canceling"
    | "cleanup_pending"
    | "connected"
    | "failed"
    | "canceled";
  /** Legacy servers may return this; the UI deliberately never renders it. */
  output?: string;
  error?: string;
  stage?: "preparing_runtime" | "device_login" | "checking_connection";
  reason?: string;
  restart_required?: boolean;
  created_at: string;
  terminal_id?: string;
  terminal?: TerminalResource;
}

function diagnosticRequestCategory(path: string, method: string) {
  if (path === "/api/v1/integrations") return "integration_status";
  if (method === "GET") return undefined;
  if (path.startsWith("/v1/environment-profiles"))
    return path.endsWith("/retry") ? "profile_preparation" : "profile_save";
  if (path === "/v1/sessions") return "sandbox_creation";
  if (path.startsWith("/v1/sessions/") && path.endsWith("/terminals"))
    return "terminal_launch";
  return undefined;
}
// This describes the request observation, never the durable creation outcome.
function requestFailureDiagnostic(
  reason: unknown,
  signal?: AbortSignal | null,
) {
  const name =
    reason instanceof Error || reason instanceof DOMException
      ? reason.name
      : undefined;
  if (
    (signal?.aborted && signal.reason === "request_timeout") ||
    name === "TimeoutError" ||
    (signal?.aborted && signal.reason?.name === "TimeoutError")
  )
    return { outcome: "timeout", cancellation_reason: "request_timeout" };
  if (signal?.aborted || name === "AbortError") {
    const localReason =
      signal?.aborted &&
      ["workspace_accepted", "submission_disposed"].includes(signal.reason)
        ? (signal.reason as string)
        : signal?.aborted
          ? "request_aborted"
          : "abort_unconfirmed";
    return { outcome: "canceled", cancellation_reason: localReason };
  }
  return { outcome: "transport_error" };
}
export type IntegrationIconService = "github" | "gitlab" | "claude" | "codex" | "openai" | "mattermost";
type IntegrationIconSlot = IntegrationIconService | "owner";
export type IntegrationIcon<Slot extends IntegrationIconSlot = IntegrationIconService> = {
  service: Slot;
  custom: boolean;
  url: string;
  version: string;
};

async function request<T>(
  path: string,
  init?: RequestInit,
  operationID?: string,
  readBody?: "blob",
): Promise<T> {
  const category = diagnosticRequestCategory(path, init?.method ?? "GET");
  const resourceFields = {
    profile_id: path.match(/^\/v1\/environment-profiles\/([^/?]+)/)?.[1],
    sandbox_id: path.match(/^\/v1\/sessions\/([^/?]+)/)?.[1],
    operation_id: operationID,
  };
  const started = performance.now();
  const reportFailure = (reason: unknown, response?: Response) => {
    if (category)
      diagnoseConnection("action_result", {
        ...resourceFields,
        endpoint_category: category,
        ...requestFailureDiagnostic(reason, init?.signal),
        elapsed_ms: performance.now() - started,
        http_status: response?.status,
        http_request_id: response?.headers?.get?.("X-Request-ID") ?? undefined,
      });
  };
  if (category)
    diagnoseConnection("action_request", {
      ...resourceFields,
      endpoint_category: category,
      outcome: "sent",
    });
  const auth = authRequest(path, init?.method);
  sentHTTPRequest(path);
  const response = await fetch(path, {
    credentials: "same-origin",
    ...init,
    // FormData gets its multipart boundary from the browser.
    headers:
      init?.body && !(init.body instanceof FormData)
        ? { "Content-Type": "application/json", ...init.headers }
        : init?.headers,
  }).catch((reason) => {
    auth.fence();
    reportFailure(reason);
    throw reason;
  });
  if (response.status === 204) {
    auth.fence();
    if (category)
      diagnoseConnection("action_result", {
        ...resourceFields,
        endpoint_category: category,
        outcome: "completed",
        http_status: 204,
        elapsed_ms: performance.now() - started,
        http_request_id: response.headers?.get?.("X-Request-ID") ?? undefined,
      });
    return undefined as T;
  }
  if (readBody === "blob" && response.ok) {
    const file = await response.blob().catch(reason => {
      auth.fence();
      reportFailure(reason, response);
      throw reason;
    });
    auth.fence();
    receivedHTTPBody(file.size);
    auth.recovered(response.headers?.get("X-Request-ID") ?? undefined);
    return file as T;
  }
  const body = await responseJSON(response).catch((reason) => {
    auth.fence();
    if (
      requestFailureDiagnostic(reason, init?.signal).outcome !==
      "transport_error"
    ) {
      reportFailure(reason, response);
      throw reason;
    }
    return {};
  });
  if (category)
    diagnoseConnection("action_result", {
      ...resourceFields,
      endpoint_category: category,
      outcome:
        response.status === 202
          ? "accepted"
          : response.ok
            ? "completed"
            : "failed",
      elapsed_ms: performance.now() - started,
      http_status: response.status,
      profile_id: body?.profile?.id ?? resourceFields.profile_id,
      sandbox_id: body?.session?.id ?? resourceFields.sandbox_id,
      http_request_id: response.headers?.get?.("X-Request-ID") ?? undefined,
      error_code: body?.error?.code,
      reason_code: body?.error?.reason,
    });
  if (!response.ok) {
    const error = new APIError({
      status: response.status,
      code: body?.error?.code,
      body,
      message: body?.error?.message || `Request failed (${response.status})`,
      retryAfterMs: retryAfterMilliseconds(
        response.headers?.get?.("Retry-After") ?? null,
      ),
      requestID: response.headers?.get?.("X-Request-ID") ?? undefined,
    });
    auth.failure(error);
    throw error;
  }
  auth.fence();
  auth.recovered(response.headers?.get?.("X-Request-ID") ?? undefined);
  return body as T;
}

// Keep small answers alive if the tab closes. Fetch shares 64 KiB across
// outstanding keepalive bodies, including unrelated requests from the page.
const maxKeepaliveAnswerBytes = 32 * 1024;
const answerKeepaliveBudgetBytes = 60 * 1024;
let pendingAnswerBytes = 0;

async function postQuestionAction(path: string, value: object, key: string) {
  const body = JSON.stringify({ ...value, undo: true });
  const bytes = new TextEncoder().encode(body).length;
  const keepalive = bytes <= maxKeepaliveAnswerBytes && pendingAnswerBytes + bytes <= answerKeepaliveBudgetBytes;
  if (keepalive) pendingAnswerBytes += bytes;
  try {
    return await request<QuestionActionResponse>(path, {
      method: "POST", headers: { "Idempotency-Key": key }, body, keepalive,
    });
  } finally {
    if (keepalive) pendingAnswerBytes -= bytes;
  }
}

export const api = {
  sessionConversations: (id: string, signal?: AbortSignal) =>
    request<{ current: ConversationSummary | null; conversations: ConversationSummary[] }>(`/v1/sessions/${encodeURIComponent(id)}/conversations`, { signal, cache: "no-store" }),
  conversationSnapshot: (id: string, signal?: AbortSignal) =>
    request<{ conversation: ConversationSnapshot }>(`/v1/conversations/${encodeURIComponent(id)}`, { signal, cache: "no-store" }),
  markConversationRead: (id: string, through: number) =>
    request<void>(`/v1/conversations/${encodeURIComponent(id)}/read`, { method: "PUT", body: JSON.stringify({ through }) }),
  changeMessenger: (id: string, mode: MessengerMode, expected: MessengerMode) =>
    request<{ mode: MessengerMode; changed: boolean }>(`/v1/conversations/${encodeURIComponent(id)}/messenger`, {
      method: "PATCH", body: JSON.stringify({ mode, expected }),
    }),
  sendConversationMessage: (id: string, text: string, key: string, clientRef: string, signal?: AbortSignal,
    attachments?: readonly { file: string }[]) =>
    request<{ message: { id: string; state: string; client_ref?: string } }>(`/v1/conversations/${encodeURIComponent(id)}/messages`, {
      method: "POST", headers: { "Idempotency-Key": key }, body: JSON.stringify({ to: "primary", text, client_ref: clientRef, attachments }), signal,
    }),
  conversationEventsPage: (id: string, cursor?: HistoryCursor, signal?: AbortSignal) => {
    const query = cursor ? cursor.before === undefined ? `?after_seq=${cursor.after}` : `?before_seq=${cursor.before}` : "";
    return request<HistoryPage>(`/v1/conversations/${encodeURIComponent(id)}/history${query}`, { signal, cache: "no-store" });
  },
  conversationFile: (id: string, seq: number, signal?: AbortSignal) =>
    request<Blob>(`/v1/conversations/${encodeURIComponent(id)}/history/${seq}/file`, { signal }, undefined, "blob"),
  sessionFile: (id: string, name: string, signal?: AbortSignal) =>
    request<Blob>(`/v1/sessions/${encodeURIComponent(id)}/files/${encodeURIComponent(name)}`, { signal }, undefined, "blob"),
 apiConnections:(signal?:AbortSignal)=>request<{api_connections:APIConnection[]}>("/api/v1/api-connections",{signal}),
 saveAPIConnection:(id:string|undefined,input:APIConnectionInput)=>request<{api_connection:APIConnection}>("/api/v1/api-connections"+(id?"/"+id:""),{method:id?"PUT":"POST",body:JSON.stringify(input)}),
 disconnectAPIConnection:(connection:APIConnection)=>request<{api_connection:APIConnection}>("/api/v1/api-connections/"+connection.id+"/token",{method:"DELETE",body:JSON.stringify({expected_revision:connection.revision})}),
 deleteAPIConnection:(connection:APIConnection)=>request<void>("/api/v1/api-connections/"+connection.id,{method:"DELETE",body:JSON.stringify({expected_revision:connection.revision})}),
 assignAPIConnections:(id:string,expected_revision:number,api_connection_ids:string[])=>request<{profile:EnvironmentProfile}>("/api/v1/environment-profiles/"+id+"/api-connections",{method:"PUT",body:JSON.stringify({expected_revision,api_connection_ids})}),
  authStatus: () =>
    request<{ initialized: boolean; setup_state: string }>(
      "/api/v1/auth/status",
    ),
  me: (signal?: AbortSignal) =>
    request<CurrentSessionReply>("/api/v1/auth/me", { signal }),
  login: (username: string, password: string) =>
    request<LoginResult>("/api/v1/auth/login", {
      method: "POST",
      body: JSON.stringify({ username, password }),
    }),
  setPassword: (password: string, confirmation: string) =>
    request<LoginResult>("/api/v1/auth/password", {
      method: "POST",
      body: JSON.stringify({ password, confirmation }),
    }),
  completeTwoFactor: (code: string, recovery_code = "", signal?: AbortSignal) =>
    request<LoginResult>("/api/v1/auth/two-factor", {
      method: "POST",
      body: JSON.stringify({ code, recovery_code }),
      signal,
    }),
  recheck: (code: string, recovery_code = "", signal?: AbortSignal) =>
    request<LoginResult>("/api/v1/auth/recheck", {
      method: "POST",
      body: JSON.stringify({ code, recovery_code }),
      signal,
    }),
  verifyFresh: (
    password: string,
    code = "",
    recovery_code = "",
    signal?: AbortSignal,
  ) =>
    request<LoginResult>("/api/v1/auth/fresh", {
      method: "POST",
      body: JSON.stringify({ password, code, recovery_code }),
      signal,
    }),
  beginMFA: () =>
    request<{ otpauth_uri: string; manual_key: string; qr_png: string }>(
      "/api/v1/auth/mfa/setup",
      { method: "POST", body: "{}" },
    ),
  confirmMFA: (code: string) =>
    request<{ owner: Owner; recovery_codes: string[] }>(
      "/api/v1/auth/mfa/confirm",
      { method: "POST", body: JSON.stringify({ code }) },
    ),
  disableMFA: () => request<void>("/api/v1/auth/mfa", { method: "DELETE" }),
  regenerateRecoveryCodes: () =>
    request<{ owner: Owner; recovery_codes: string[] }>(
      "/api/v1/auth/mfa/recovery-codes",
      { method: "POST", body: "{}" },
    ),
  logout: () => request<void>("/api/v1/auth/logout", { method: "POST" }),
  integrations: (signal?: AbortSignal) =>
    request<{ integrations: IntegrationStatus }>("/api/v1/integrations", {
      signal,
    }),
  connectGitLab: (token: string) =>
    request<{ connected: boolean }>("/api/v1/integrations/gitlab", {
      method: "PUT",
      body: JSON.stringify({ token }),
    }),
  connectGitHub: (token: string) =>
    request<{ connected: boolean; token_type: "classic" | "fine_grained" }>(
      "/api/v1/integrations/github",
      { method: "PUT", body: JSON.stringify({ token }) },
    ),
  connectOpenAI: (key: string) =>
    request<{ connected: boolean; check: "verified" | "restricted" }>(
      "/api/v1/integrations/openai",
      { method: "PUT", body: JSON.stringify({ key }) },
    ),
  transcribe: (audio: Blob, fileName: string, signal?: AbortSignal, recordingMs?: number) => {
    const body = new FormData();
    body.append("audio", audio, fileName);
    const query = recordingMs ? `?recording_ms=${recordingMs}` : "";
    return request<{ text: string }>(`/api/v1/voice/transcriptions${query}`, {
      method: "POST",
      body,
      signal,
    });
  },
  setClaudeContext: (settings: ClaudeContextSettings) =>
    request<void>("/api/v1/integrations/claude/context", { method: "PUT", body: JSON.stringify(settings) }),
  checkClaudeConnection: () =>
    request<void>("/api/v1/integrations/claude/check", { method: "POST" }),
  connectClaude: (token: string) =>
    request<{ saved: boolean }>("/api/v1/integrations/claude", {
      method: "PUT",
      body: JSON.stringify({ token }),
    }),
  checkCodexConnection: (signal?: AbortSignal) =>
    request<void>("/api/v1/integrations/codex/check", {
      method: "POST",
      signal,
    }),
  disconnectIntegration: (
    kind: RepositorySource | "openai" | AgentKind,
    signal?: AbortSignal,
  ) =>
    request<void>(`/api/v1/integrations/${kind}`, { method: "DELETE", signal }),
  startCodexLogin: (signal?: AbortSignal) =>
    request<{ login: CodexLogin }>("/api/v1/integrations/codex/login", {
      method: "POST",
      signal,
    }),
  currentCodexLogin: (signal?: AbortSignal) =>
    request<{ login: CodexLogin } | undefined>(
      "/api/v1/integrations/codex/login/current",
      { signal },
    ),
  codexLogin: (id: string, signal?: AbortSignal) =>
    request<{ login: CodexLogin }>(
      `/api/v1/integrations/codex/login/${encodeURIComponent(id)}`,
      { signal },
    ),
  cancelCodexLogin: (id: string, signal?: AbortSignal) =>
    request<void>(
      `/api/v1/integrations/codex/login/${encodeURIComponent(id)}`,
      { method: "DELETE", signal },
    ),
  serviceTokens: () =>
    request<{ service_tokens: ServiceToken[] }>("/api/v1/service-tokens"),
  createServiceToken: (name: string, scopes: string[]) =>
    request<{ service_token: ServiceToken; token: string }>(
      "/api/v1/service-tokens",
      { method: "POST", body: JSON.stringify({ name, scopes }) },
    ),
  revokeServiceToken: (id: string) =>
    request<void>(`/api/v1/service-tokens/${encodeURIComponent(id)}`, {
      method: "DELETE",
    }),
  repositories: (search = "", page = 1, perPage = 20, signal?: AbortSignal) =>
    request<{
      repositories: Repository[];
      next_page: number | null;
      incomplete_sources?: RepositorySource[];
    }>(
      `/v1/repositories?search=${encodeURIComponent(search)}&page=${page}&per_page=${perPage}`,
      { signal },
    ),
  recentRepositories: (signal?: AbortSignal) =>
    request<{
      repositories: Repository[];
      incomplete_sources?: RepositorySource[];
    }>("/v1/repositories/recent?limit=5", {
      signal,
    }),
  repository: (id: string, signal?: AbortSignal, purpose?: "display") =>
    request<{ repository: Repository }>(
      `/v1/repositories/${encodeURIComponent(id)}`,
      { signal, headers: purpose && { "X-Pandbox-Repository-Purpose": purpose } },
    ),
  tools: (signal?: AbortSignal) =>
    request<{ tools: ToolCatalog[] }>("/v1/tools", { signal }),
  agents: (signal?: AbortSignal) =>
    request<{ agents: AgentCatalog }>("/v1/agents", { signal }),
  environmentProfile: (id: string, signal?: AbortSignal) =>
    request<{ profile: EnvironmentProfile }>(
      `/v1/environment-profiles/${encodeURIComponent(id)}`,
      { signal },
    ),
  preparationQueue: (signal?: AbortSignal) =>
    request<PreparationQueue>("/v1/preparation", { signal }),
  environmentProfiles: (signal?: AbortSignal) =>
    request<EnvironmentProfilesSnapshot>("/v1/environment-profiles", {
      signal,
    }),
  createEnvironmentProfile: (name: string, definition: EnvironmentDefinition) =>
    request<{ profile: EnvironmentProfile }>("/v1/environment-profiles", {
      method: "POST",
      body: JSON.stringify({ name, definition }),
    }),
  updateEnvironmentProfile: (
    profile: EnvironmentProfile,
    name: string,
    definition: EnvironmentDefinition,
  ) =>
    request<{ profile: EnvironmentProfile }>(
      `/v1/environment-profiles/${encodeURIComponent(profile.id)}`,
      {
        method: "PUT",
        body: JSON.stringify({
          expected_revision: profile.revision,
          name,
          definition,
        }),
      },
    ),
  retryEnvironmentProfile: (profile: EnvironmentProfile) =>
    request<{ profile: EnvironmentProfile }>(
      `/v1/environment-profiles/${encodeURIComponent(profile.id)}/retry`,
      {
        method: "POST",
        body: JSON.stringify({
          expected_revision: profile.revision,
          expected_preparation: profile.preparation?.identity,
        }),
      },
    ),
  discardEnvironmentCandidate: (profile: EnvironmentProfile) =>
    request<{ profile: EnvironmentProfile }>(
      `/v1/environment-profiles/${encodeURIComponent(profile.id)}/candidate`,
      {
        method: "DELETE",
        body: JSON.stringify({ expected_revision: profile.revision }),
      },
    ),
  archiveEnvironmentProfile: (
    profile: EnvironmentProfile,
    signal?: AbortSignal,
  ) =>
    request<void>(
      `/v1/environment-profiles/${encodeURIComponent(profile.id)}`,
      {
        method: "DELETE",
        signal,
        body: JSON.stringify({ expected_revision: profile.revision }),
      },
    ),
  components: (
    search: string,
    page = 1,
    signal?: AbortSignal,
    exclude: string[] = [],
  ) =>
    request<{
      components: Component[];
      total_count?: number;
      next_page: number | null;
    }>(
      `/v1/components/search?exclude=${encodeURIComponent(exclude.join(","))}&search=${encodeURIComponent(search)}&page=${page}&per_page=20`,
      { signal },
    ),
  componentVersions: (
    kind: ComponentKind,
    id: string,
    search: string,
    page = 1,
    signal?: AbortSignal,
    revision?: number,
  ) =>
    request<ComponentVersions>(
      `/v1/components/${kind}/${encodeURIComponent(id)}/versions?search=${encodeURIComponent(search)}&page=${page}&per_page=20${revision === undefined ? "" : `&catalog_revision=${revision}`}`,
      { signal },
    ),
  refreshComponentVersions: (
    kind: ComponentKind,
    id: string,
    command: CatalogRequest,
    signal?: AbortSignal,
  ) =>
    request<ComponentVersions>(
      `/v1/components/${kind}/${encodeURIComponent(id)}/versions/refresh`,
      { method: "POST", body: JSON.stringify(command), signal },
    ),
  miseTools: (search: string, page = 1, signal?: AbortSignal) =>
    request<{ tools: MiseTool[]; next_page: number | null }>(
      `/v1/tools/search?search=${encodeURIComponent(search)}&page=${page}&per_page=20`,
      { signal },
    ),
  sessions: () => request<{ sessions: Session[] }>("/v1/sessions"),
  session: (id: string, signal?: AbortSignal) =>
    request<{ session: Session }>(`/v1/sessions/${encodeURIComponent(id)}`, {
      signal,
    }),
  // A rename the server settled after a lost write acknowledgement may
  // have been replaced by a newer one: it answers with the stored session,
  // which is then the confirmed state the editor adopts.
  renameSession: (id: string, title: string) =>
    request<{ session: Session }>(`/v1/sessions/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: JSON.stringify({ title }),
    }).catch((reason: unknown) => {
      const current = reason instanceof APIError && reason.code === "session_rename_superseded" ? reason.body.session : undefined;
      if (current && typeof current === "object") return { session: current as Session };
      throw reason;
    }),
  updateSessionRecap: (id: string, expected_revision: number, recap_enabled: boolean) =>
    request<{ session: Session }>(`/v1/sessions/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: JSON.stringify({ expected_revision, recap_enabled }),
    }),
  pidHistory: (sandboxID: string, signal?: AbortSignal) =>
    request<{ samples: PIDSample[]; window_seconds: number }>(
      `/v1/sessions/${encodeURIComponent(sandboxID)}/metrics/pids?window=3h`,
      { signal },
    ),
  terminals: (
    sessionId: string,
    includeClosed = false,
    cursor = "",
    signal?: AbortSignal,
  ) =>
    request<{
      terminals: TerminalResource[];
      terminal_limit: number;
      next_cursor: string;
    }>(
      `/v1/sessions/${encodeURIComponent(sessionId)}/terminals?include_closed=${includeClosed}${cursor ? `&cursor=${encodeURIComponent(cursor)}` : ""}`,
      { signal },
    ),
  terminal: (id: string, signal?: AbortSignal) =>
    request<{ terminal: TerminalResource }>(
      `/v1/terminals/${encodeURIComponent(id)}`,
      { signal },
    ),
  prepareTerminalAttachment: (
    terminal: TerminalResource,
    clientSessionId: string,
    desiredAccess: "observe" | "acquire_or_resume" | "takeover",
    operationId: string,
    expectedControllerEpoch = terminal.controller_epoch,
    signal?: AbortSignal,
  ) =>
    request<{
      attachment: {
        id: string;
        terminal_id: string;
        generation: number;
        runtime_incarnation: string;
        client_session_id: string;
        desired_access: string;
        expected_controller_epoch: number;
        expires_in: number;
      };
    }>(`/v1/terminals/${encodeURIComponent(terminal.id)}/attachments`, {
      method: "POST",
      headers: { "Idempotency-Key": operationId },
      body: JSON.stringify({
        client_session_id: clientSessionId,
        generation: terminal.generation,
        runtime_incarnation: terminal.runtime_incarnation,
        desired_access: desiredAccess,
        expected_controller_epoch: expectedControllerEpoch,
      }),
      signal,
    }),
  openTerminal: (
    sessionId: string,
    idempotencyKey: string,
    launch: TerminalLaunch,
  ) =>
    request<{ terminal: TerminalResource }>(
      `/v1/sessions/${encodeURIComponent(sessionId)}/terminals`,
      {
        method: "POST",
        headers: { "Idempotency-Key": idempotencyKey },
        body: JSON.stringify(launch),
      },
    ),
  renameTerminal: (id: string, title: string) =>
    request<{ terminal: TerminalResource }>(
      `/v1/terminals/${encodeURIComponent(id)}`,
      { method: "PATCH", body: JSON.stringify({ title }) },
    ),
  updateTerminalRecap: (id: string, expected_revision: number, recap_enabled: boolean) =>
    request<{ terminal: TerminalResource }>(`/v1/terminals/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: JSON.stringify({ expected_revision, recap_enabled }),
    }),
  closeTerminal: (id: string, idempotencyKey = newIdentity(), force = false, signal?: AbortSignal) =>
    request<{ terminal: TerminalResource; close: TabCloseOperation }>(
      `/v1/terminals/${encodeURIComponent(id)}${force ? "?force=true" : ""}`,
      { method: "DELETE", headers: { "Idempotency-Key": idempotencyKey }, signal },
    ),
  answerTabClose: (operation: TabCloseOperation, answer: CloseAnswer) =>
    request<{ close: TabCloseOperation }>(
      `/v1/sessions/${encodeURIComponent(operation.session_id)}/close-answers`,
      { method: "POST", headers: { "Idempotency-Key": operation.operation_id }, body: JSON.stringify({ operation_id: operation.operation_id, answer }) },
    ),
  closePreferences: () => request<{delete_sandbox_on_last_tab:boolean}>("/api/v1/auth/close-preferences"),
  saveClosePreferences: (enabled:boolean) => request<{delete_sandbox_on_last_tab:boolean}>("/api/v1/auth/close-preferences", {method:"PUT", body:JSON.stringify({delete_sandbox_on_last_tab:enabled})}),
  terminateTerminal: (id: string, idempotencyKey = newIdentity()) =>
    request<{ terminal: TerminalResource }>(
      `/v1/terminals/${encodeURIComponent(id)}/terminate`,
      {
        method: "POST",
        headers: { "Idempotency-Key": idempotencyKey },
        body: "{}",
      },
    ),
  executionOutputPolicy: () =>
    request<{ policy: ExecutionOutputPolicy }>("/v1/settings/execution-output"),
  saveExecutionOutputPolicy: (
    expected_revision: number,
    execution_output_storage_limit_bytes: number,
  ) =>
    request<{ policy: ExecutionOutputPolicy }>(
      "/v1/settings/execution-output",
      {
        method: "PUT",
        body: JSON.stringify({
          expected_revision,
          execution_output_storage_limit_bytes,
        }),
      },
    ),
  conversationHistory: () =>
    request<ConversationHistorySettings>("/v1/settings/conversation-history"),
  saveConversationHistory: (
    expected_revision: number,
    conversation_history_limit_bytes: number,
  ) =>
    request<ConversationHistorySettings>(
      "/v1/settings/conversation-history",
      {
        method: "PUT",
        body: JSON.stringify({
          expected_revision,
          conversation_history_limit_bytes,
        }),
      },
    ),
  sessionGroups: (signal?: AbortSignal) =>
    request<SessionGroupSettings>("/v1/settings/session-groups", { signal, cache: "no-store" }),
  saveSessionGroups: (expected_revision: number, groups: SessionGroup[], signal?: AbortSignal) =>
    request<SessionGroupSettings>("/v1/settings/session-groups", {
      method: "PUT",
      body: JSON.stringify({ expected_revision, groups }),
      signal,
    }),
  ownerViewSettings: (signal?: AbortSignal) =>
    request<OwnerViewSettings>("/v1/settings/view", { signal, cache: "no-store" }),
  saveOwnerViewSettings: (expected_revision: number, view: OwnerView, signal?: AbortSignal) =>
    request<OwnerViewSettings>("/v1/settings/view", {
      method: "PUT",
      body: JSON.stringify({ expected_revision, view }),
      signal,
    }),
  themeSettings: (signal?: AbortSignal) =>
    request<ThemeSettings>("/v1/settings/theme", { signal, cache: "no-store" }),
  releaseUpdateSettings: (signal?: AbortSignal) =>
    request<ReleaseUpdateSettings>("/v1/settings/updates", { signal, cache: "no-store" }),
  saveReleaseUpdateSettings: (expected_revision: number, enabled: boolean, signal?: AbortSignal) =>
    request<ReleaseUpdateSettings>("/v1/settings/updates", {
      method: "PUT",
      body: JSON.stringify({ expected_revision, enabled }),
      signal,
    }),
  integrationIcons: (signal?: AbortSignal) =>
    request<IntegrationIcon[]>("/v1/settings/integration-icons", { signal, cache: "no-store" }),
  ownerAvatar: (signal?: AbortSignal) =>
    request<IntegrationIcon<"owner">>("/v1/settings/owner-avatar", { signal, cache: "no-store" }),
  uploadIntegrationIcon: <Slot extends IntegrationIconSlot>(service: Slot, file: File) =>
    request<IntegrationIcon<Slot>>(`/v1/settings/integration-icons/${service}`, {
      method: "PUT",
      headers: { "Content-Type": "application/octet-stream" },
      body: file,
    }),
  resetIntegrationIcon: <Slot extends IntegrationIconSlot>(service: Slot) =>
    request<IntegrationIcon<Slot>>(`/v1/settings/integration-icons/${service}`, { method: "DELETE" }),
  saveThemeSettings: (expected_revision: number, settings: Omit<ThemeSettings, "revision">, signal?: AbortSignal) =>
    request<ThemeSettings>("/v1/settings/theme", {
      method: "PUT",
      body: JSON.stringify({ expected_revision, ...settings }),
      signal,
    }),
  timeZoneSettings: (signal?: AbortSignal) =>
    request<TimeZoneSettings>("/v1/settings/time-zone", { signal, cache: "no-store" }),
  saveTimeZoneSettings: (expected_revision: number, time_zone: string) =>
    request<TimeZoneSettings>("/v1/settings/time-zone", {
      method: "PUT",
      body: JSON.stringify({ expected_revision, time_zone }),
    }),
  gitIdentitySettings: (signal?: AbortSignal) =>
    request<GitIdentitySettings>("/v1/settings/git-identity", { signal, cache: "no-store" }),
  saveGitIdentitySettings: (expected_revision: number, name: string, email: string) =>
    request<GitIdentitySettings>("/v1/settings/git-identity", {
      method: "PUT",
      body: JSON.stringify({ expected_revision, name, email }),
    }),
  sandboxLimits: (signal?: AbortSignal) =>
    request<SandboxLimits>("/v1/settings/sandbox-limits", { signal, cache: "no-store" }),
  questions: async (signal?: AbortSignal) => {
    const list = await request<QuestionList>("/v1/questions", { signal, cache: "no-store" });
    if (!Array.isArray(list?.open) || !Array.isArray(list?.closed)) throw new Error("Incomplete question list");
    return list;
  },
  questionImage: (conversation: string, number: number, index: number, signal: AbortSignal, preview?: "card" | "thumb") =>
    request<Blob>(`/v1/conversations/${encodeURIComponent(conversation)}/questions/${number}/images/${index}${preview ? `?preview=${preview}` : ""}`, { signal, cache: "no-store" }, undefined, "blob"),
  answerQuestion: (conversation: string, number: number, answer: { choice: number; text: string }, key: string) =>
    postQuestionAction(`/v1/conversations/${encodeURIComponent(conversation)}/questions/${number}/answer`, answer, key),
  undoQuestion: (conversation: string, number: number, key: string) =>
    request<QuestionActionResponse>(`/v1/conversations/${encodeURIComponent(conversation)}/questions/${number}/undo`, {
      method: "POST", headers: { "Idempotency-Key": key }, keepalive: true,
    }),
  undoQuestionAction: (conversation: string, action: string) =>
    request<QuestionActionResponse>(`/v1/conversations/${encodeURIComponent(conversation)}/question-actions/${encodeURIComponent(action)}/undo`, {
      method: "POST", keepalive: true,
    }),
  decideMergeRequest: (conversation: string, number: number, decision: { action: MergeAction; sha: string; target_branch: string; text: string }, key: string) =>
    postQuestionAction(`/v1/conversations/${encodeURIComponent(conversation)}/merge-requests/${number}/decision`, decision, key),
  undoMergeDecision: (conversation: string, number: number, key: string) =>
    request<QuestionActionResponse>(`/v1/conversations/${encodeURIComponent(conversation)}/merge-requests/${number}/undo`, {
      method: "POST", headers: { "Idempotency-Key": key }, keepalive: true,
    }),
  mergeRequestPipeline: (conversation: string, number: number, signal?: AbortSignal) =>
    request<PipelineJobs>(`/v1/conversations/${encodeURIComponent(conversation)}/merge-requests/${number}/pipeline`, { signal, cache: "no-store" }),
  sandboxCount: (signal?: AbortSignal) =>
    request<SandboxCount>("/v1/settings/sandbox-count", { signal, cache: "no-store" }),
  saveSandboxMaximum: (expected_revision: number, maximum: number) =>
    request<SandboxCount>("/v1/settings/sandbox-count", {
      method: "PUT",
      body: JSON.stringify({ expected_revision, maximum }),
    }),
  sandboxNames: (signal?: AbortSignal) =>
    request<SandboxNames>("/v1/settings/sandbox-names", { signal, cache: "no-store" }),
  saveSandboxNames: (expected_revision: number, set: string) =>
    request<SandboxNames>("/v1/settings/sandbox-names", {
      method: "PUT",
      body: JSON.stringify({ expected_revision, set }),
    }),
  recapDefaults: (signal?: AbortSignal) =>
    request<RecapDefaults>("/v1/settings/session-recap", { signal, cache: "no-store" }),
  saveRecapDefaults: (expected_revision: number, recap_enabled: boolean) =>
    request<RecapDefaults>("/v1/settings/session-recap", {
      method: "PUT",
      body: JSON.stringify({ expected_revision, recap_enabled }),
    }),
  mattermostSettings: (signal?: AbortSignal) =>
    request<MattermostSettings>("/api/v1/integrations/mattermost", { signal }),
  saveMattermostSettings: (input: MattermostSettingsInput) =>
    request<MattermostSettings>("/api/v1/integrations/mattermost", {
      method: "PUT",
      body: JSON.stringify(input),
    }),
  saveMattermostPresentation: (patch: MattermostPresentationPatch) =>
    request<ChatPresentation>("/api/v1/integrations/mattermost/presentation", {
      method: "PATCH",
      body: JSON.stringify(patch),
    }),
  disconnectMattermost: () =>
    request<void>("/api/v1/integrations/mattermost", { method: "DELETE" }),
  issueMattermostBindingCode: () =>
    request<MattermostBindingCode>("/api/v1/integrations/mattermost/binding-code", {
      method: "POST",
    }),
  telegramSettings: (signal?: AbortSignal) =>
    request<TelegramSettings>("/api/v1/integrations/telegram", { signal }),
  saveTelegramSettings: (settings: { bot_token?: string; status_card_mode?: TelegramStatusCardMode }) =>
    request<TelegramSettings>("/api/v1/integrations/telegram", {
      method: "PUT",
      body: JSON.stringify(settings),
    }),
  saveTelegramPresentation: (patch: Partial<ChatPresentation>) =>
    request<ChatPresentation>("/api/v1/integrations/telegram/presentation", {
      method: "PATCH",
      body: JSON.stringify(patch),
    }),
  disconnectTelegram: () =>
    request<void>("/api/v1/integrations/telegram", { method: "DELETE" }),
  retryTelegramPolling: () =>
    request<TelegramSettings>("/api/v1/integrations/telegram/retry", { method: "POST" }),
  issueTelegramBindingCode: () =>
    request<ChatBindingCode>("/api/v1/integrations/telegram/binding-code", { method: "POST" }),
  measureStorage: () => request<StorageView>("/v1/settings/storage/refresh", { method: "POST" }),
  resourceHistory: () =>
    request<{ samples: ResourceSnapshot[] }>("/v1/resources/history"),
  recentConversationConfigurations: (signal?: AbortSignal) =>
    request<{ configurations: RecentConversationConfiguration[]; models?: RecentAgentModel[] }>("/v1/conversations/recent-configurations", { signal }),
  createConversation: (
    repository: string, profile: { id: string; revision: number }, primary: AgentSelection,
    agentFullAccess: boolean, key: string, signal?: AbortSignal, messenger: MessengerMode = "off", peer?: AgentSelection, askQuestions = false,
  ) =>
    request<{ conversation: ConversationSnapshot }>("/v1/conversations", {
      method: "POST", headers: { "Idempotency-Key": key, Prefer: "respond-async" },
      body: JSON.stringify({
        profile_id: profile.id, profile_revision: profile.revision, repository_id: repository,
        agent_full_access: agentFullAccess, participants: [{ role: "primary", agent: primary }, ...(peer ? [{ role: "peer", agent: peer }] : [])],
        ...(messenger === "all" ? { messenger: true } : messenger === "project" ? { messenger_scope: "project" } : {}),
        ...(askQuestions ? { ask_questions: true } : {}),
      }),
      signal,
    }),
  createSession: (
    repository_id: string | undefined,
    capabilities: string[],
    profile: { id: string; revision: number },
    initial_terminal: InitialTerminal | undefined,
    idempotencyKey: string = newIdentity(),
    signal?: AbortSignal,
    agentFullAccess = false,
    agentSelection?: AgentSelection,
  ) =>
    request<{ session: Session }>(
      "/v1/sessions",
      {
        method: "POST",
        headers: { "Idempotency-Key": idempotencyKey },
        body: JSON.stringify({
          ...(repository_id ? { repository_id } : {}),
          capabilities,
          profile_id: profile.id,
          profile_revision: profile.revision,
          agent_full_access: agentFullAccess,
          ...(agentSelection ? { agent_selection: agentSelection } : {}),
          ...(initial_terminal ? { initial_terminal } : {}),
        }),
        signal,
      },
      initial_terminal?.operation_id,
    ),
  closeCheck: (id: string) =>
    request<{ close_check: CloseCheck }>(
      `/v1/sessions/${encodeURIComponent(id)}/close-check`,
    ),
  retrySessionService: (id: string, serviceID: string) =>
    request<{ session: Session }>(
      `/v1/sessions/${encodeURIComponent(id)}/services/${encodeURIComponent(serviceID)}/retry`,
      { method: "POST" },
    ),
  cancelCreation: (id: string, signal?: AbortSignal) =>
    request<{ session?: Session } | undefined>(
      `/v1/sessions/${encodeURIComponent(id)}?cancel_creation=true`,
      { method: "DELETE", signal },
    ),
  deleteSession: (id: string, force = false, signal?: AbortSignal) =>
    request<{ session?: Session } | undefined>(
      `/v1/sessions/${encodeURIComponent(id)}?force=${force}`,
      { method: "DELETE", signal },
    ),
  uploadFile: (
    sessionId: string,
    storageName: string,
    file: Blob,
    signal?: AbortSignal,
  ) =>
    request<{ path: string }>(
      `/v1/sessions/${encodeURIComponent(sessionId)}/files/${encodeURIComponent(storageName)}`,
      {
        method: "PUT",
        headers: { "Content-Type": "application/octet-stream" },
        body: file,
        signal,
      },
    ),
};

export function settleAuthTransition(
  ticket: AuthTransitionTicket,
  options: AuthTransitionOptions = {},
) {
  return settleTransition(ticket, options, api.me);
}

async function responseJSON(response: Response) {
  if (typeof response.text !== "function") return response.json();
  const text = await response.text();
  receivedHTTPBody(utf8ByteLength(text));
  return JSON.parse(text);
}

export const CloseAnswer = { Delete: "delete", Keep: "keep", DeleteAndRemember: "delete_and_remember" } as const;
export type CloseAnswer = typeof CloseAnswer[keyof typeof CloseAnswer];
export const CloseState = { Closing: "closing", Closed: "closed", Question: "question", Kept: "kept", Deleting: "deleting", Deleted: "deleted", Failed: "failed" } as const;
export type CloseState = typeof CloseState[keyof typeof CloseState];
export interface TabCloseOperation {
 operation_id: string;
 session_id: string;
 state: CloseState;
 question?: string;
 answers?: CloseAnswer[];
 close_check?: CloseCheck;
 inspection_unavailable?: boolean;
}
