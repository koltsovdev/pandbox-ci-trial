package credentials

import (
	"bytes"
	"encoding/json"
	"io"
	"regexp"
)

const (
	TelegramKind = "telegram"
	TelegramName = "integration"
)

// TelegramConfig has no workspace credential projection. Telegram user and
// bot IDs are int64 all the way through the provider and storage layers.
type TelegramConfig struct {
	BotID           int64             `json:"bot_id"`
	Username        string            `json:"bot_username"`
	BotToken        string            `json:"bot_token"`
	BoundUserID     int64             `json:"bound_user_id,omitempty"`
	BoundAt         int64             `json:"bound_at,omitempty"`
	PrivacyOff      bool              `json:"privacy_off"`
	WizardMessenger string            `json:"wizard_messenger,omitempty"`
	StatusCardMode  ChannelHeaderMode `json:"status_card_mode,omitempty"`
}

var telegramToken = regexp.MustCompile(`^[0-9]+:[A-Za-z0-9_-]+$`)

func IsTelegramBotToken(value string) bool {
	return len(value) <= 512 && telegramToken.MatchString(value)
}

func ParseTelegramConfig(raw []byte) (TelegramConfig, error) {
	reader := json.NewDecoder(bytes.NewReader(raw))
	reader.DisallowUnknownFields()
	var config TelegramConfig
	if reader.Decode(&config) != nil || reader.Decode(new(any)) != io.EOF ||
		config.BotID <= 0 || config.BoundUserID < 0 || config.BoundAt < 0 || config.BoundAt != 0 && config.BoundUserID == 0 ||
		config.Username == "" || !IsTelegramBotToken(config.BotToken) ||
		(config.StatusCardMode != "" && !config.StatusCardMode.Valid()) {
		return TelegramConfig{}, ErrInvalidInput
	}
	return config, nil
}
