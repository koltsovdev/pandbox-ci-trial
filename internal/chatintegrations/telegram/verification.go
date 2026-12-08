package telegram

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"strings"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/credentials"
)

const (
	getMeStage               = "get_me"
	getWebhookInfoStage      = "get_webhook_info"
	ConfigureCredentialsRead = "config_read"
	ConfigureCredentialsSave = "config_save"
	ConfigureRateLimited     = "rate_limited"
)

// ConfigureFailure carries safe diagnostic metadata and a local sentinel.
type ConfigureFailure struct {
	Stage          string
	Class          string
	UpstreamStatus int
	cause          error
	trace          *verificationSnapshot
}

func (e ConfigureFailure) Error() string {
	if e.cause != nil {
		return e.cause.Error()
	}
	return "could not complete Telegram settings operation"
}

func (e ConfigureFailure) Unwrap() error { return e.cause }

func (e ConfigureFailure) Unreachable() bool {
	switch e.Stage {
	case getMeStage, getWebhookInfoStage:
		switch e.Class {
		case "dns", "timeout", "tls", "connect", "transport", "response_read":
			return true
		}
	}
	return false
}

type requestFailure string

func (requestFailure) Error() string { return errUnconfirmed.Error() }

func transportFailure(err error) requestFailure {
	var dns *net.DNSError
	var network net.Error
	var certificate *tls.CertificateVerificationError
	var header tls.RecordHeaderError
	var alert tls.AlertError
	var operation *net.OpError
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.As(err, &dns):
		return "dns"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &network) && network.Timeout():
		return "timeout"
	case errors.As(err, &certificate), errors.As(err, &header), errors.As(err, &alert), errors.Is(err, http.ErrSchemeMismatch):
		return "tls"
	case errors.As(err, &operation):
		switch operation.Op {
		case "dial", "connect":
			return "connect"
		case "remote error", "local error":
			// TLS alerts from the standard TLS connection are net.OpErrors.
			return "tls"
		}
	}
	return "transport"
}

func (c client) verifyRequest(ctx context.Context, method, stage string, result any) (*verificationSnapshot, error) {
	ctx, trace := startVerificationTrace(ctx)
	status, err := c.postWithStatus(ctx, requestTimeout, method, "application/json", strings.NewReader("{}"), result, false)
	snapshot := trace.snapshot()
	if err == nil {
		return &snapshot, nil
	}
	return nil, classifyVerificationFailure(stage, status, err, &snapshot)
}

func classifyVerificationFailure(stage string, status int, err error, trace *verificationSnapshot) ConfigureFailure {
	failure := ConfigureFailure{Stage: stage, UpstreamStatus: status, cause: errUnconfirmed, trace: trace}
	var refusal apiRefusal
	var limited delivery.RateLimited
	var request requestFailure
	switch {
	case status == http.StatusTooManyRequests, errors.As(err, &limited):
		failure.Class = ConfigureRateLimited
	case errors.As(err, &refusal):
		failure.Class = "refused"
		failure.cause = ErrVerification
	case errors.As(err, &request):
		failure.Class = string(request)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		failure.Class = string(transportFailure(err))
	default:
		failure.Class = "malformed_response"
	}
	return failure
}

func (c client) bot(ctx context.Context) (user, error) {
	var bot user
	trace, err := c.verifyRequest(ctx, "getMe", getMeStage, &bot)
	if err == nil && (!bot.IsBot || bot.ID <= 0 || bot.Username == "") {
		err = ConfigureFailure{Stage: getMeStage, Class: "invalid_bot", UpstreamStatus: http.StatusOK, cause: ErrVerification, trace: trace}
	}
	return bot, err
}

func verifyBot(ctx context.Context, api client) (user, error) {
	bot, err := api.bot(ctx)
	if err != nil {
		return user{}, err
	}
	var info struct {
		URL *string `json:"url"`
	}
	trace, err := api.verifyRequest(ctx, "getWebhookInfo", getWebhookInfoStage, &info)
	if err != nil {
		return user{}, err
	}
	if info.URL == nil {
		return user{}, ConfigureFailure{Stage: getWebhookInfoStage, Class: "malformed_response", UpstreamStatus: http.StatusOK, cause: errUnconfirmed, trace: trace}
	}
	if *info.URL != "" {
		return user{}, ConfigureFailure{Stage: getWebhookInfoStage, Class: "webhook_configured", UpstreamStatus: http.StatusOK, cause: ErrWebhook, trace: trace}
	}
	return bot, nil
}

func configureCredentialFailure(stage string, record credentials.Record, err error) ConfigureFailure {
	class := "credential_store"
	switch {
	case errors.Is(err, context.Canceled):
		class = "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		class = "timeout"
	case errors.Is(err, credentials.ErrInvalidInput):
		class = "invalid_credentials"
	case record.ID != "":
		class = "unreadable_credentials"
	}
	return ConfigureFailure{Stage: stage, Class: class}
}
