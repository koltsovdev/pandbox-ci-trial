// Package chatintegrations contains the owner check shared by chat providers.
package chatintegrations

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"
)

const (
	codeLifetime     = 5 * time.Minute
	attemptCooldown  = 5 * time.Minute
	maxWrongAttempts = 5
	codeDigits       = 6
)

var ErrBindingAttemptsExhausted = errors.New("too many incorrect binding codes")

// IsBindingCode accepts six ASCII digits, with an optional single space or
// hyphen separating the two groups of three.
func IsBindingCode(value string) bool {
	_, valid := bindingDigits(value)
	return valid
}

func bindingDigits(value string) ([codeDigits]byte, bool) {
	value = strings.TrimSpace(value)
	var digits [codeDigits]byte
	switch len(value) {
	case codeDigits:
		copy(digits[:], value)
	case codeDigits + 1:
		if value[3] != ' ' && value[3] != '-' {
			return digits, false
		}
		copy(digits[:3], value[:3])
		copy(digits[3:], value[4:])
	default:
		return digits, false
	}
	for _, digit := range digits {
		if digit < '0' || digit > '9' {
			return digits, false
		}
	}
	return digits, true
}

// Instance identifies the provider account the owner is verifying. Providers
// determine a stable ID from the server and the bot's identity.
type Instance struct {
	Provider string
	ID       string
}

type Binding struct {
	Instance Instance
	UserID   string
}

func (b Binding) Matches(instance Instance, userID string) bool {
	return b.Instance == instance && b.UserID != "" && b.UserID == userID
}

type Code struct {
	Value     string    `json:"code"`
	ExpiresAt time.Time `json:"expires_at"`
}

type challenge struct {
	instance Instance
	digest   [32]byte
	issuedAt time.Time
	expires  time.Time
}

type attemptBudget struct {
	resetAt time.Time
	seen    map[string]struct{}
}

// Codes keeps one outstanding code per provider in this installation. Wrong
// attempts are scoped to the bot and survive replacement of its challenge.
type Codes struct {
	mu       sync.Mutex
	pending  map[string]challenge
	attempts map[Instance]attemptBudget
}

func (c *Codes) Issue(instance Instance) (Code, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now().UTC()
	for bot, budget := range c.attempts {
		if !now.Before(budget.resetAt) {
			delete(c.attempts, bot)
		}
	}
	if len(c.attempts[instance].seen) >= maxWrongAttempts {
		return Code{}, ErrBindingAttemptsExhausted
	}
	previous := c.pending[instance.Provider]
	for {
		random, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
		if err != nil {
			return Code{}, err
		}
		value := fmt.Sprintf("%06d", random.Int64())
		digest := sha256.Sum256([]byte(value))
		if previous.instance == instance && subtle.ConstantTimeCompare(previous.digest[:], digest[:]) == 1 {
			continue
		}
		expires := now.Add(codeLifetime)
		if c.pending == nil {
			c.pending = make(map[string]challenge)
		}
		c.pending[instance.Provider] = challenge{instance: instance, digest: digest, issuedAt: now, expires: expires}
		return Code{Value: value, ExpiresAt: expires}, nil
	}
}

func (c *Codes) Invalidate(provider string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.pending, provider)
}

// Matches permits a provider to notice a matching code exposed outside its
// direct channel. Only Check changes the challenge or attempt budget.
func (c *Codes) Matches(instance Instance, value string) bool {
	digits, valid := bindingDigits(value)
	if !valid {
		return false
	}
	digest := sha256.Sum256(digits[:])
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, exists := c.pending[instance.Provider]
	return exists && entry.instance == instance && time.Now().Before(entry.expires) &&
		subtle.ConstantTimeCompare(entry.digest[:], digest[:]) == 1
}

func (c *Codes) PendingUntil(instance Instance) *time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, exists := c.pending[instance.Provider]
	if !exists || entry.instance != instance || !time.Now().Before(entry.expires) {
		return nil
	}
	return &entry.expires
}

// BindingMessage carries the provider's timestamp and its precision.
type BindingMessage struct {
	ID        string
	UserID    string
	SentAt    time.Time
	Precision time.Duration
	Direct    bool
}

type BindingCheck string

const (
	BindingRejected       BindingCheck = "invalid_or_expired"
	BindingBeforeIssuance BindingCheck = "before_issuance"
	BindingReplay         BindingCheck = "duplicate"
	BindingAccepted       BindingCheck = "accepted"
)

// Check is the one authoritative check of an inbound message. A matching code
// is consumed even if it was exposed outside the verified bot DM. Only misses
// in verified DMs debit the budget, once per distinct provider message.
// Messages sent before issue cannot affect the current challenge.
func (c *Codes) Check(instance Instance, value string, message BindingMessage) (Binding, BindingCheck) {
	digits, valid := bindingDigits(value)
	if !valid {
		return Binding{}, BindingRejected
	}
	digest := sha256.Sum256(digits[:])
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	entry, exists := c.pending[instance.Provider]
	if !exists || entry.instance != instance {
		return Binding{}, BindingRejected
	}
	if message.SentAt.IsZero() || message.SentAt.Before(entry.issuedAt.Truncate(message.Precision)) {
		return Binding{}, BindingBeforeIssuance
	}
	if message.Direct {
		budget := c.attempts[instance]
		if _, seen := budget.seen[message.ID]; seen && now.Before(budget.resetAt) {
			return Binding{}, BindingReplay
		}
	}
	if !now.Before(entry.expires) {
		c.retire(entry)
		return Binding{}, BindingRejected
	}
	if subtle.ConstantTimeCompare(entry.digest[:], digest[:]) == 1 {
		c.retire(entry)
		if message.Direct && message.UserID != "" {
			return Binding{Instance: instance, UserID: message.UserID}, BindingAccepted
		}
		return Binding{}, BindingRejected
	}
	if message.Direct && message.UserID != "" && message.ID != "" {
		c.debitAttempt(entry, message.ID, now)
	}
	return Binding{}, BindingRejected
}

// Keep the issuance fence for delayed Telegram updates after the code ends.
// The retired entry carries no code digest and no expiry.
func (c *Codes) retire(entry challenge) {
	c.pending[entry.instance.Provider] = challenge{instance: entry.instance, issuedAt: entry.issuedAt}
}

// debitAttempt runs under the same lock as the constant-time comparison.
func (c *Codes) debitAttempt(entry challenge, messageID string, now time.Time) {
	instance := entry.instance
	budget := c.attempts[instance]
	if !now.Before(budget.resetAt) {
		budget.seen = make(map[string]struct{}, maxWrongAttempts)
	}
	budget.seen[messageID] = struct{}{}
	// Each distinct guess keeps its budget active for at least the rest
	// of this challenge's lifetime. Reissuing cannot reset the budget.
	budget.resetAt = now.Add(attemptCooldown)
	if c.attempts == nil {
		c.attempts = make(map[Instance]attemptBudget)
	}
	c.attempts[instance] = budget
	if len(budget.seen) >= maxWrongAttempts {
		c.retire(entry)
	}
}
