package httpapi

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/telegram"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/installation"
)

type telegramAPI struct {
	service *telegram.Service
	auth    authAPI
}

func (api telegramAPI) register(mux *http.ServeMux) {
	const base = "/api/v1/integrations/telegram"
	mux.HandleFunc("GET "+base, api.auth.requireBrowserPrincipal(api.get))
	mux.HandleFunc("PUT "+base, api.auth.ownerBrowserMutation(api.configure))
	mux.HandleFunc("PATCH "+base+"/presentation", api.auth.ownerBrowserMutation(api.setPresentation))
	mux.HandleFunc("DELETE "+base, api.auth.ownerBrowserMutation(api.disconnect))
	mux.HandleFunc("POST "+base+"/retry", api.auth.ownerBrowserMutation(api.retryPolling))
	mux.HandleFunc("POST "+base+"/binding-code", api.auth.ownerBrowserMutation(api.issueCode))
}

func (api telegramAPI) get(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	settings, err := api.service.Settings(r.Context(), principal.Owner.ID)
	writeTelegramResponse(w, settings, err)
}

func (api telegramAPI) configure(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	var input struct {
		BotToken       string                        `json:"bot_token"`
		StatusCardMode credentials.ChannelHeaderMode `json:"status_card_mode"`
	}
	if !decodeJSONLimit(w, r, &input, 2<<10) {
		return
	}
	started := time.Now()
	settings, err := api.service.ConfigureSettings(r.Context(), principal.Owner.ID, input.BotToken, input.StatusCardMode)
	var failure telegram.ConfigureFailure
	if errors.As(err, &failure) {
		logTelegramConfigureFailure(r, failure, time.Since(started))
	}
	writeTelegramResponse(w, settings, err)
}

func (api telegramAPI) setPresentation(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	var patch installation.ChatPresentationPatch
	if !decodeJSONLimit(w, r, &patch, 2<<10) {
		return
	}
	prefs, err := api.service.SetPresentation(r.Context(), principal.Owner.ID, patch)
	writeTelegramResponse(w, prefs, err)
}

func logTelegramConfigureFailure(r *http.Request, failure telegram.ConfigureFailure, duration time.Duration) {
	logger, ok := r.Context().Value(loggerContextKey{}).(*slog.Logger)
	if !ok {
		return
	}
	level := slog.LevelError
	if errors.Is(failure, telegram.ErrVerification) || errors.Is(failure, telegram.ErrWebhook) {
		level = slog.LevelWarn
	}
	attrs := []slog.Attr{
		slog.String("event", "telegram_configure_failed"),
		slog.String("stage", failure.Stage),
		slog.String("error_class", failure.Class),
		slog.Float64("duration_ms", milliseconds(duration)),
	}
	if failure.UpstreamStatus != 0 {
		attrs = append(attrs, slog.Int("upstream_status", failure.UpstreamStatus))
	}
	attrs = append(attrs, failure.TraceAttrs()...)
	logger.LogAttrs(r.Context(), level, "Telegram settings save failed", attrs...)
}

func (api telegramAPI) disconnect(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	writeTelegramResponse(w, nil, api.service.Disconnect(r.Context(), principal.Owner.ID))
}

func (api telegramAPI) retryPolling(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	settings, err := api.service.RetryPolling(r.Context(), principal.Owner.ID)
	writeTelegramResponse(w, settings, err)
}

func (api telegramAPI) issueCode(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	code, err := api.service.IssueCode(r.Context(), principal.Owner.ID)
	if logger, ok := r.Context().Value(loggerContextKey{}).(*slog.Logger); ok {
		logger.InfoContext(r.Context(), "Telegram owner binding code issue",
			"event", "telegram_binding_code_issue", "outcome", telegramIssueOutcome(err))
	}
	writeTelegramResponse(w, code, err)
}

func telegramIssueOutcome(err error) string {
	switch {
	case err == nil:
		return "issued"
	case errors.Is(err, telegram.ErrNotConfigured):
		return "not_configured"
	case errors.Is(err, chatintegrations.ErrBindingAttemptsExhausted):
		return "attempts_exhausted"
	case errors.Is(err, telegram.ErrAlreadyBound):
		return "already_bound"
	case errors.Is(err, telegram.ErrNotPolling):
		return "not_polling"
	default:
		return "failed"
	}
}

func writeTelegramResponse(w http.ResponseWriter, value any, err error) {
	w.Header().Set("Cache-Control", "no-store")
	var failure telegram.ConfigureFailure
	switch {
	case errors.Is(err, installation.ErrInvalidChatPresentation):
		writeAPIError(w, http.StatusBadRequest, "invalid_telegram_presentation", "Choose a valid Telegram presentation setting.")
	case errors.Is(err, chatintegrations.ErrBindingAttemptsExhausted):
		writeAPIError(w, http.StatusTooManyRequests, "binding_attempts_exhausted", "Too many incorrect codes. Wait a few minutes and try again.")
	case errors.Is(err, telegram.ErrInvalidSettings):
		writeAPIError(w, http.StatusBadRequest, "invalid_telegram_settings", "Enter a valid Telegram bot token or choose a valid status card mode.")
	case errors.Is(err, telegram.ErrVerification):
		writeAPIError(w, http.StatusBadRequest, "telegram_verification_failed", "Could not verify the Telegram bot.")
	case errors.Is(err, telegram.ErrNotPolling):
		writeAPIError(w, http.StatusConflict, "telegram_configuration_conflict", "Telegram is not yet receiving updates. Check the bot status and try again.")
	case errors.Is(err, telegram.ErrWebhook), errors.Is(err, telegram.ErrAlreadyBound), errors.Is(err, telegram.ErrNotConfigured):
		writeAPIError(w, http.StatusConflict, "telegram_configuration_conflict", err.Error()+".")
	case errors.As(err, &failure):
		writeAPIError(w, http.StatusServiceUnavailable, "telegram_unavailable", telegramUnavailableMessage(failure))
	case err != nil:
		writeAPIError(w, http.StatusServiceUnavailable, "telegram_unavailable", "Pandbox could not complete the Telegram request.")
	case value == nil:
		w.WriteHeader(http.StatusNoContent)
	default:
		writeJSON(w, http.StatusOK, value)
	}
}

func telegramUnavailableMessage(failure telegram.ConfigureFailure) string {
	switch {
	case failure.Unreachable():
		return "Pandbox could not reach Telegram. Try again shortly."
	case failure.Class == telegram.ConfigureRateLimited:
		return "Telegram is temporarily unavailable. Try again shortly."
	case failure.Stage == telegram.ConfigureCredentialsRead:
		return "Pandbox could not load the saved Telegram settings. Try again."
	case failure.Stage == telegram.ConfigureCredentialsSave:
		return "Pandbox could not save the Telegram settings. Try again."
	default:
		return "Pandbox could not verify the Telegram bot. Try again."
	}
}
