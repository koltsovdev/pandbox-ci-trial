package mattermost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/installation"
)

var (
	ErrInvalidSettings       = errors.New("invalid Mattermost settings")
	ErrInvalidSavedSettings  = errors.New("invalid saved Mattermost settings")
	ErrBotVerification       = errors.New("could not verify the Mattermost bot account or the post size limit")
	ErrNotConfigured         = errors.New("save the Mattermost configuration first")
	ErrAlreadyBound          = errors.New("a Mattermost owner is already bound to this bot")
	errDisconnectUnconfirmed = errors.New("could not confirm Mattermost disconnection")
)

type SettingsInput struct {
	ServerURL         string                         `json:"server_url"`
	PublicURL         string                         `json:"public_url"`
	BotToken          string                         `json:"bot_token"`
	ChannelHeaderMode *credentials.ChannelHeaderMode `json:"channel_header_mode,omitempty"`
}

type Settings struct {
	ServerURL             string                         `json:"server_url"`
	PublicURL             string                         `json:"public_url"`
	DetectedPublicURL     string                         `json:"detected_public_url"`
	BotID                 string                         `json:"bot_id"`
	BotUsername           string                         `json:"bot_username"`
	BoundUserID           string                         `json:"bound_user_id"`
	TokenLastUsedAt       *time.Time                     `json:"token_last_used_at,omitempty"`
	BindingCodeExpiresAt  *time.Time                     `json:"binding_code_expires_at,omitempty"`
	AgentIdentityOverride IdentitySupport                `json:"agent_identity_override"`
	Presentation          *installation.ChatPresentation `json:"presentation,omitempty"`
	ChannelHeaderMode     credentials.ChannelHeaderMode  `json:"channel_header_mode"`
}

func baseURL(value string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(value))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", false
	}
	u.Host = strings.ToLower(u.Host)
	return strings.TrimRight(u.String(), "/"), true
}

func instance(config credentials.MattermostConfig) chatintegrations.Instance {
	id := sha256.Sum256([]byte(config.ServerURL + "\x00" + config.BotID))
	return chatintegrations.Instance{Provider: credentials.MattermostKind, ID: hex.EncodeToString(id[:])}
}

func linkScope(serverURL string) string {
	digest := sha256.Sum256([]byte(serverURL))
	return hex.EncodeToString(digest[:])
}

func (s *Service) public(owner string, config credentials.MattermostConfig) Settings {
	settings := Settings{ServerURL: config.ServerURL, PublicURL: config.PublicURL, DetectedPublicURL: s.detectedURL,
		BotID: config.BotID, BotUsername: config.BotUsername, BoundUserID: config.BoundUserID,
		BindingCodeExpiresAt:  s.codes.PendingUntil(instance(config)),
		AgentIdentityOverride: s.identitySupport(config),
		ChannelHeaderMode:     config.ChannelHeaderMode.Effective()}
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.worker; w != nil && w.owner == owner && w.ctx.Err() == nil && sameBotConfiguration(config, w.config) {
		settings.Presentation = w.presentation.Load()
		if lastUsed := w.lastUsed.Load(); lastUsed != 0 {
			stamp := time.UnixMilli(lastUsed).UTC()
			settings.TokenLastUsedAt = &stamp
		}
	}
	return settings
}

func (s *Service) config(ctx context.Context, owner string) (credentials.MattermostConfig, error) {
	raw, record, err := s.deps.Credentials.GetRecord(ctx, owner, credentials.MattermostKind, credentials.MattermostName)
	if errors.Is(err, credentials.ErrNotFound) {
		return credentials.MattermostConfig{}, nil
	}
	if err != nil {
		if record.ID != "" {
			return credentials.MattermostConfig{}, ErrInvalidSavedSettings
		}
		return credentials.MattermostConfig{}, err
	}
	var config credentials.MattermostConfig
	if json.Unmarshal(raw, &config) != nil || config.BotID == "" || !config.ValidWizardMessenger() ||
		(config.ChannelHeaderMode != "" && !config.ChannelHeaderMode.Valid()) {
		return credentials.MattermostConfig{}, ErrInvalidSavedSettings
	}
	return config, nil
}

func (s *Service) save(ctx context.Context, owner string, config credentials.MattermostConfig) error {
	raw, err := json.Marshal(config)
	if err != nil {
		return err
	}
	_, err = s.deps.Credentials.Put(ctx, owner, credentials.MattermostKind, credentials.MattermostName, raw)
	return err
}

func (s *Service) Settings(ctx context.Context, owner string) (Settings, error) {
	// Read the binding and current code together. A successful redemption
	// publishes the binding before the browser sees the code as unavailable.
	s.configMu.Lock()
	defer s.configMu.Unlock()
	config, err := s.config(ctx, owner)
	if err != nil {
		return Settings{}, err
	}
	prefs, err := s.loadPresentation(ctx, owner)
	if err != nil {
		return Settings{}, err
	}
	s.applyChannelHeaderMode(owner, config)
	s.applyPresentation(owner, prefs)
	result := s.public(owner, config)
	result.Presentation = &prefs
	return result, nil
}

func (s *Service) Configure(ctx context.Context, owner string, input SettingsInput) (Settings, error) {
	if input.ChannelHeaderMode != nil && !input.ChannelHeaderMode.Valid() {
		return Settings{}, ErrInvalidSettings
	}
	server, valid := baseURL(input.ServerURL)
	if !valid {
		return Settings{}, ErrInvalidSettings
	}
	publicInput := strings.TrimSpace(input.PublicURL)
	if publicInput == "" {
		publicInput = s.detectedURL
	}
	public, valid := baseURL(publicInput)
	if !valid {
		return Settings{}, ErrInvalidSettings
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	old, err := s.config(ctx, owner)
	if err != nil {
		return Settings{}, err
	}
	token := strings.TrimSpace(input.BotToken)
	if token == "" && old.ServerURL == server {
		token = old.BotToken
	}
	if token == "" || len(token) > 512 || strings.ContainsAny(token, "\r\n \t") {
		return Settings{}, ErrInvalidSettings
	}
	client := newClient(server, token)
	bot, err := client.identity(ctx)
	if err != nil || !bot.IsBot || bot.ID == "" || bot.Username == "" {
		return Settings{}, ErrBotVerification
	}
	clientConfig, err := client.clientConfig(ctx)
	if err != nil {
		return Settings{}, ErrBotVerification
	}
	config := credentials.MattermostConfig{ServerURL: server, PublicURL: public, BotID: bot.ID, BotUsername: bot.Username, BotToken: token,
		WizardMessenger: old.WizardMessenger}
	if instance(old) == instance(config) {
		config.BoundUserID = old.BoundUserID
		config.ChannelHeaderMode = old.ChannelHeaderMode
	}
	if input.ChannelHeaderMode != nil {
		config.ChannelHeaderMode = *input.ChannelHeaderMode
	}
	reload := old.BoundUserID != config.BoundUserID || !sameBotConfiguration(old, config)
	if err := s.save(ctx, owner, config); err != nil {
		if reload {
			s.reloadWorker()
		} else {
			// A write can reach storage even after the caller lost its response.
			// Apply only the confirmed mode without replacing the live reader.
			s.applySavedChannelHeaderMode(ctx, owner)
		}
		return Settings{}, err
	}
	if reload {
		s.codes.Invalidate(credentials.MattermostKind)
		s.reloadWorker()
	} else {
		s.applyChannelHeaderMode(owner, config)
	}
	s.recordVerifiedIdentity(config, clientConfig.identity)
	return s.public(owner, config), nil
}

func (s *Service) applyChannelHeaderMode(owner string, config credentials.MattermostConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.worker; w != nil && w.owner == owner && w.bound.UserID == config.BoundUserID &&
		sameBotConfiguration(w.config, config) {
		w.channelHeader.update(w.ctx, w.config.ChannelHeaderMode, config.ChannelHeaderMode)
	}
}

func (s *Service) applySavedChannelHeaderMode(ctx context.Context, owner string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if saved, err := s.config(ctx, owner); err == nil {
		s.applyChannelHeaderMode(owner, saved)
	}
}

// SetChannelHeaderMode changes the mode alone: nothing else of the saved
// configuration, without asking Mattermost and without a new reader. mayWrite
// is asked right before the write, and its error is returned as it is.
func (s *Service) SetChannelHeaderMode(ctx context.Context, owner string, mode credentials.ChannelHeaderMode, mayWrite func(context.Context) error) (Settings, error) {
	if !mode.Valid() {
		return Settings{}, ErrInvalidSettings
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	config, err := s.config(ctx, owner)
	if err != nil {
		return Settings{}, err
	}
	if config.BotID == "" {
		return Settings{}, ErrNotConfigured
	}
	if err := mayWrite(ctx); err != nil {
		return Settings{}, err
	}
	config.ChannelHeaderMode = mode
	if err := s.save(ctx, owner, config); err != nil {
		s.applySavedChannelHeaderMode(ctx, owner)
		return Settings{}, err
	}
	s.applyChannelHeaderMode(owner, config)
	return s.public(owner, config), nil
}

func (s *Service) settingsChanged() {
	if s.deps.SettingsChanged != nil {
		s.deps.SettingsChanged()
	}
}

// Disconnect asks mayWrite right before it removes the configuration.
func (s *Service) Disconnect(ctx context.Context, owner string, mayWrite func(context.Context) error) error {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	_, record, err := s.deps.Credentials.GetRecord(ctx, owner, credentials.MattermostKind, credentials.MattermostName)
	if refusal := mayWrite(ctx); refusal != nil {
		return refusal
	}
	if errors.Is(err, credentials.ErrNotFound) {
		s.codes.Invalidate(credentials.MattermostKind)
		s.reloadWorker()
		return nil
	}
	// GetRecord can return the exact saved version even if it cannot decrypt it.
	if err != nil && record.ID == "" {
		return err
	}

	deleted, err := s.deps.Credentials.DeleteIfCurrent(ctx, owner, record)
	s.reloadWorker()
	if err != nil || !deleted {
		// The acknowledgement can be lost after deletion. Leave any
		// conflicting replacement record intact.
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_, _, readErr := s.deps.Credentials.GetRecord(readCtx, owner, credentials.MattermostKind, credentials.MattermostName)
		if !errors.Is(readErr, credentials.ErrNotFound) {
			return errDisconnectUnconfirmed
		}
	}
	s.codes.Invalidate(credentials.MattermostKind)
	return nil
}

func (s *Service) IssueCode(ctx context.Context, owner string) (chatintegrations.Code, error) {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	config, err := s.config(ctx, owner)
	if err != nil {
		return chatintegrations.Code{}, err
	}
	if config.BotID == "" {
		return chatintegrations.Code{}, ErrNotConfigured
	}
	if config.BoundUserID != "" {
		return chatintegrations.Code{}, ErrAlreadyBound
	}
	return s.codes.Issue(instance(config))
}

func (s *Service) reloadWorker() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.verifiedIdentity = verifiedIdentity{}
	if s.worker != nil {
		s.worker.cancel()
	}
	select {
	case s.changed <- struct{}{}:
	default:
	}
}
