package mattermost

import (
	"context"
	"fmt"
	"net/http"
)

func (c client) openDeliveryDM(ctx context.Context, botID, ownerID string) (channel, error) {
	var dm channel
	err := c.request(ctx, http.MethodPost, "/channels/direct", []string{botID, ownerID}, &dm)
	if err == nil && (dm.ID == "" || dm.Type != "D") {
		err = errResponse
	}
	return dm, err
}

func outputNoticeChannelName(channelID, name string) string {
	if name != "" {
		return "~" + name
	}
	return fmt.Sprintf("the session channel (`%s`)", channelID)
}

func outputPauseNotice(name string, reason outputAccessLoss) string {
	return fmt.Sprintf("Agent output delivery to %s is paused: %s. The agent keeps working and its output is saved. Delivery resumes automatically within 5 minutes after access is restored, or immediately when you post any message in the channel. Use `cancel` to request cancellation of the addressed agent’s current turn. To close the room, first restore the bot's ability to post in the channel. Then send `close` as a new top-level message there.", name, reason)
}

func outputResumeNotice(name string) string {
	return fmt.Sprintf("Agent output delivery to %s has resumed. Pending output is being posted now.", name)
}
