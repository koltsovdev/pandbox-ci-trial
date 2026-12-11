package conversation

import "time"

const (
	idleSeconds       = 900
	idleTimeout       = idleSeconds * time.Second
	maxMessageChars   = 20_000
	messageQueueLimit = 10
	messagesPerMinute = 10
)
