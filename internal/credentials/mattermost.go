package credentials

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

const (
	MattermostKind = "mattermost"
	MattermostName = "integration"
)

type ChannelHeaderMode string

const (
	ChannelHeaderOff            ChannelHeaderMode = "off"
	ChannelHeaderWithoutContext ChannelHeaderMode = "without_context"
	ChannelHeaderFull           ChannelHeaderMode = "full"
)

func (mode ChannelHeaderMode) Valid() bool {
	switch mode {
	case ChannelHeaderOff, ChannelHeaderWithoutContext, ChannelHeaderFull:
		return true
	default:
		return false
	}
}

func (mode ChannelHeaderMode) Effective() ChannelHeaderMode {
	if !mode.Valid() {
		return ChannelHeaderOff
	}
	return mode
}

// MattermostConfig is the closed contents of the integration credential.
// Workspace credential selection is by the specific tool and capability,
// so Mattermost has no sandbox projection.
type MattermostConfig struct {
	ServerURL         string            `json:"server_url"`
	PublicURL         string            `json:"public_url"`
	BotID             string            `json:"bot_id"`
	BotUsername       string            `json:"bot_username"`
	BoundUserID       string            `json:"bound_user_id"`
	BotToken          string            `json:"bot_token"`
	ChannelHeaderMode ChannelHeaderMode `json:"channel_header_mode,omitempty"`
	WizardMessenger   string            `json:"wizard_messenger,omitempty"`
}

func (config MattermostConfig) ValidWizardMessenger() bool {
	switch config.WizardMessenger {
	case "", "off", "project", "all":
		return true
	default:
		return false
	}
}

func validMattermostConfig(raw []byte) bool {
	reader := json.NewDecoder(bytes.NewReader(raw))
	reader.DisallowUnknownFields()
	var config MattermostConfig
	return reader.Decode(&config) == nil && reader.Decode(new(any)) == io.EOF &&
		config.ServerURL != "" && config.PublicURL != "" && config.BotID != "" &&
		config.BotToken != "" && !strings.ContainsAny(config.BotToken, "\r\n \t") &&
		(config.ChannelHeaderMode == "" || config.ChannelHeaderMode.Valid()) && config.ValidWizardMessenger()
}
