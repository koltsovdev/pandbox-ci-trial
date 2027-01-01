package httpapi

// mobileAccess is what a mobile device credential may do on one registered
// route. The key of mobileRoutePolicy is the exact registered pattern,
// method included. A pattern missing from the policy is closed at run time;
// the inventory test fails while any registered pattern is unclassified.
type mobileAccess uint8

const (
	// mobileClosed answers a request with a mobile credential 403 before
	// any handler runs.
	mobileClosed mobileAccess = iota
	// mobileOpen admits an authenticated mobile principal.
	mobileOpen
	// mobileIgnoresCredentials serves the request without reading any
	// credential (the public mobile configuration).
	mobileIgnoresCredentials
	// mobileRejectsCredentials refuses any credential (the sign-in itself).
	mobileRejectsCredentials
)

const (
	mobileConfigPath        = "/api/v1/mobile/config"
	mobileLoginPath         = "/api/v1/mobile/auth/login"
	mobileLoginStartPath    = mobileLoginPath + "/start"
	mobileLoginCompletePath = mobileLoginPath + "/complete"
	mobileLogoutPath        = "/api/v1/mobile/auth/logout"
	mobileSessionPath       = "/api/v1/mobile/auth/session"
	mobileDevicesPath       = "/api/v1/auth/mobile-devices"
	mobileUnavailableReason = "https_origin_required"
)

// supportedMobileAPIVersions lists every mobile API version this server
// serves; each number fixes its paths and payloads.
var supportedMobileAPIVersions = []int{1}

var mobileRoutePolicy = func() map[string]mobileAccess {
	policy := map[string]mobileAccess{
		"GET " + mobileConfigPath:               mobileIgnoresCredentials,
		"POST " + mobileLoginPath:               mobileRejectsCredentials,
		"POST " + mobileLoginStartPath:          mobileRejectsCredentials,
		"POST " + mobileLoginCompletePath:       mobileRejectsCredentials,
		"POST " + mobileLogoutPath:              mobileOpen,
		"GET " + mobileSessionPath:              mobileOpen,
		"GET " + mobileDevicesPath:              mobileClosed,
		"DELETE " + mobileDevicesPath:           mobileClosed,
		"DELETE " + mobileDevicesPath + "/{id}": mobileClosed,
	}
	for _, pattern := range mobileClosedRoutes {
		policy[pattern] = mobileClosed
	}
	for _, pattern := range mobileOpenRoutes {
		policy[pattern] = mobileOpen
	}
	return policy
}()

// mobileOpenRoutes are the existing routes the mobile app uses, admitted
// for an authenticated device: reading sessions, conversations (their
// state, messages and signal stream; exported files), profiles and the
// catalog; deleting a session and uploading its files; creating a
// conversation (a new headless sandbox or the adoption of a free one),
// sending a message, canceling a participant's turn, stopping a
// conversation and marking it read; creating, editing, retrying and deleting a profile and
// choosing its API connections; creating, editing, disconnecting and deleting
// an API connection; refreshing a component's versions;
// sidebar settings; the settings of the Account page; the number of
// sandboxes and its maximum; the limits of the execution output and the
// history; reading the preparation queue, the sandbox limits and the resource
// graphs with their live stream; reading the disk breakdown and asking for a
// new measurement; questions; dictation; the state of the
// integrations, their icons and checking an agent's connection; saving the
// tokens of GitHub, GitLab and Claude Code, disconnecting an integration and
// changing an icon; reading the Mattermost and Telegram bots, changing how they
// write and disconnecting one; listing and revoking the tokens of the Pandbox API; and the
// workspace stream. What a device receives is built by internal/mobileview;
// the workspace stream sends a device only its own frames. Dictation answers a device as the
// browser: its answer holds the text alone.
var mobileOpenRoutes = []string{
	"GET /v1/settings/view",
	"PUT /v1/settings/view",
	"GET /v1/settings/session-groups",
	"PUT /v1/settings/session-groups",
	"GET /v1/settings/sandbox-count",
	"PUT /v1/settings/sandbox-count",
	"GET /v1/settings/execution-output",
	"PUT /v1/settings/execution-output",
	"GET /v1/settings/conversation-history",
	"PUT /v1/settings/conversation-history",
	"GET /v1/preparation",
	"GET /v1/settings/sandbox-limits",
	"GET /v1/settings/statistics",
	"GET /v1/settings/statistics/events",
	"GET /v1/settings/storage",
	"POST /v1/settings/storage/refresh",
	"GET /v1/settings/updates",
	"PUT /v1/settings/updates",
	"GET /v1/settings/time-zone",
	"PUT /v1/settings/time-zone",
	"GET /v1/settings/session-recap",
	"PUT /v1/settings/session-recap",
	"GET /v1/settings/sandbox-names",
	"PUT /v1/settings/sandbox-names",
	"GET /v1/settings/git-identity",
	"PUT /v1/settings/git-identity",
	"GET /v1/settings/theme",
	"PUT /v1/settings/theme",
	"GET /api/v1/auth/close-preferences",
	"PUT /api/v1/auth/close-preferences",
	"GET /v1/settings/integration-icons",
	"GET /v1/settings/integration-icons/{service}/image",
	"GET /v1/settings/owner-avatar",
	"PUT /v1/settings/integration-icons/{service}",
	"DELETE /v1/settings/integration-icons/{service}",
	"GET /v1/questions",
	"GET /v1/conversations/{id}/questions/{number}/images/{index}",
	"POST /v1/conversations/{id}/questions/{number}/answer",
	"POST /v1/conversations/{id}/questions/{number}/undo",
	"POST /v1/conversations/{id}/question-actions/{action_id}/undo",
	"POST /v1/conversations/{id}/merge-requests/{number}/decision",
	"POST /v1/conversations/{id}/merge-requests/{number}/undo",
	"GET /v1/conversations/{id}/merge-requests/{number}/pipeline",
	"GET /v1/sessions",
	"GET /v1/sessions/{id}",
	"GET /v1/sessions/{id}/resources/events",
	"PATCH /v1/sessions/{id}",
	"GET /v1/sessions/{id}/close-check",
	"GET /v1/sessions/{id}/files/{name}",
	"GET /v1/sessions/{id}/conversations",
	"DELETE /v1/sessions/{id}",
	"PUT /v1/sessions/{id}/files/{name}",
	"GET /v1/instance",
	"POST /v1/conversations",
	"GET /v1/conversations/{id}",
	"GET /v1/conversations/{id}/events",
	mobileFeedPage, mobileFeedChanges, mobileFeedTool,
	"GET /v1/conversations/{id}/messages/{message_id}",
	"POST /v1/conversations/{id}/messages",
	"POST /v1/conversations/{id}/participants/{role}/cancel",
	"POST /v1/conversations/{id}/stop",
	conversationReadRoute,
	"GET /v1/conversations/{id}/history/{seq}/file",
	"GET /v1/conversations/recent-configurations",
	"GET /v1/environment-profiles",
	"GET /v1/environment-profiles/{id}",
	"POST /v1/environment-profiles",
	"PUT /v1/environment-profiles/{id}",
	"DELETE /v1/environment-profiles/{id}",
	"POST /v1/environment-profiles/{id}/retry",
	"DELETE /v1/environment-profiles/{id}/candidate",
	"GET /api/v1/api-connections",
	"POST /api/v1/api-connections",
	"PUT /api/v1/api-connections/{id}",
	"DELETE /api/v1/api-connections/{id}",
	"DELETE /api/v1/api-connections/{id}/token",
	"PUT /api/v1/environment-profiles/{id}/api-connections",
	"GET /v1/agents",
	"GET /v1/repositories",
	"GET /v1/repositories/recent",
	"GET /v1/repositories/{id}",
	"GET /v1/components/search",
	"GET /v1/components/{kind}/{id}/versions",
	"POST /v1/components/{kind}/{id}/versions/refresh",
	"GET /v1/tools",
	"GET /v1/tools/search",
	"GET /v1/tools/{name}/versions",
	"GET /v1/workspace/stream",
	"POST /api/v1/voice/transcriptions",
	"GET /api/v1/integrations",
	"POST /api/v1/integrations/codex/check",
	"POST /api/v1/integrations/claude/check",
	"PUT /api/v1/integrations/claude/context",
	"PUT /api/v1/integrations/claude",
	"PUT /api/v1/integrations/gitlab",
	"PUT /api/v1/integrations/github",
	"DELETE /api/v1/integrations/{kind}",
	"GET /api/v1/integrations/mattermost",
	"PUT /api/v1/integrations/mattermost",
	"PATCH /api/v1/integrations/mattermost/presentation",
	"DELETE /api/v1/integrations/mattermost",
	"GET /api/v1/integrations/telegram",
	"PUT /api/v1/integrations/telegram",
	"PATCH /api/v1/integrations/telegram/presentation",
	"DELETE /api/v1/integrations/telegram",
	"POST /api/v1/integrations/telegram/retry",
	"GET /api/v1/service-tokens",
	"DELETE /api/v1/service-tokens/{id}",
}

// mobileClosedRoutes lists every other registered route. Each is closed to
// mobile credentials until an approved app scenario needs it.
var mobileClosedRoutes = []string{
	"POST /v1/sessions/resolve-creation",
	"GET /v1/conversations/{id}/history",
	"GET /health",
	"GET /ready",
	"GET /api/v1/auth/status",
	"POST /api/v1/auth/login",
	"POST /api/v1/auth/password",
	"POST /api/v1/auth/password/change",
	"POST /api/v1/auth/two-factor",
	"POST /api/v1/auth/recheck",
	"POST /api/v1/auth/fresh",
	"POST /api/v1/auth/logout",
	"GET /api/v1/auth/me",
	"POST /api/v1/auth/mfa/setup",
	"POST /api/v1/auth/mfa/confirm",
	"DELETE /api/v1/auth/mfa",
	"POST /api/v1/auth/mfa/recovery-codes",
	"POST /api/v1/service-tokens",
	"POST /api/v1/integrations/mattermost/binding-code",
	"POST /api/v1/integrations/mattermost/action",
	"POST /api/v1/integrations/telegram/binding-code",
	"POST /api/v1/diagnostics/codex-connection",
	"PUT /v1/settings/sandbox-limits",
	"POST /v1/settings/sandbox-limits/reapply",
	"PUT /v1/settings/storage",
	"GET /v1/settings/storage/images",
	"POST /v1/settings/storage/images/removals",
	"POST /api/v1/integrations/codex/login",
	"GET /api/v1/integrations/codex/login/current",
	"GET /api/v1/integrations/codex/login/{id}",
	"DELETE /api/v1/integrations/codex/login/{id}",
	// The OpenAI key and the Codex sign-in are connected only from the browser.
	"PUT /api/v1/integrations/openai",
	"GET /v1/resources/current",
	"GET /v1/resources/history",
	"GET /v1/diagnostics",
	"POST /v1/sessions",
	"PATCH /v1/sessions/{id}/agent-selection",
	"POST /v1/sessions/{id}/services/{service_id}/retry",
	"POST /v1/sessions/{id}/executions",
	"GET /v1/sessions/{id}/executions",
	"GET /v1/executions/{id}",
	"POST /v1/executions/{id}/cancel",
	"GET /v1/executions/{id}/stream",
	"POST /v1/conversations/controlled",
	"PUT /v1/conversations/{id}/controlled-turns/{key}",
	"GET /v1/conversations/{id}/controlled-turns/{key}",
	"POST /v1/conversations/{id}/controlled-turns/{key}/stop",
	"POST /v1/conversations/{id}/controlled-turns/{key}/release",
	"GET /v1/conversations/{id}/controlled-turns/{key}/result",
	"PATCH /v1/conversations/{id}/messages/{message_id}",
	"DELETE /v1/conversations/{id}/messages/{message_id}",
	"PATCH /v1/conversations/{id}/participants/{role}/selection",
	"PATCH /v1/conversations/{id}/messenger",
	"GET /v1/sessions/{id}/terminals",
	"POST /v1/sessions/{id}/terminals",
	"GET /v1/terminals/{id}",
	"PATCH /v1/terminals/{id}",
	"DELETE /v1/terminals/{id}",
	"POST /v1/sessions/{id}/close",
	"POST /v1/sessions/{id}/close-answers",
	"GET /v1/terminals/{id}/attach",
	"POST /v1/terminals/{id}/attachments",
	"POST /v1/terminals/{id}/terminate",
	"GET /v1/sessions/{id}/metrics/pids",
	"GET /api",
	"GET /api/",
	"GET /v1",
	"GET /v1/",
	"GET /",
}

func mobileRouteAccess(pattern string) mobileAccess {
	return mobileRoutePolicy[pattern]
}
