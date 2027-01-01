// Package apiconnections owns saved HTTP API credentials. Plaintext never crosses
// the manager boundary; public projections deliberately omit ciphertext too.
package apiconnections

import (
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	MaxDocumentationBytes = 32 << 10
	MaxConnections        = 8
	MaxBodyBytes          = 512 << 10
	MaxHeaderBytes        = 16 << 10
	MaxTokenBytes         = 4096
	MaxNameBytes          = 80
	MaxBaseURLBytes       = 2048
	MaxTargetBytes        = 8192
	RequestTimeout        = 30 * time.Second
	SocketPath            = "/run/pandbox/api.sock"
)

var (
	ErrDestinationDenied = errors.New("destination_denied")
	ErrDisconnected      = errors.New("API connection is disconnected")
	errUnreadableToken   = errors.New("saved API connection token is unreadable")
	ErrNotFound          = errors.New("API connection not found")
	ErrConflict          = errors.New("API connection revision changed")
	ErrInvalid           = errors.New("invalid API connection")
	// ErrTokenRequired: a mobile device would send the saved token to an
	// address it was not saved for, or create a connection without one.
	ErrTokenRequired = errors.New("a new address needs its token")
	idPattern        = regexp.MustCompile(`^api-[a-f0-9]{32}$`)
)

func ValidID(id string) bool { return idPattern.MatchString(id) }

type ConnectionState string

const (
	Connected          ConnectionState = "connected"
	Disconnected       ConnectionState = "disconnected"
	ConnectedWithError ConnectionState = "connected_with_error"
)

type Connection struct {
	ID              string          `bson:"_id" json:"id"`
	Name            string          `bson:"name" json:"name"`
	BaseURL         string          `bson:"base_url" json:"base_url"`
	Documentation   string          `bson:"documentation" json:"documentation"`
	TokenCiphertext []byte          `bson:"token_ciphertext" json:"-"`
	State           ConnectionState `bson:"-" json:"state"`
	Problem         string          `bson:"-" json:"problem,omitempty"`
	TokenConfigured bool            `bson:"-" json:"token_configured"`
	Revision        int64           `bson:"revision" json:"revision"`
	CreatedAt       time.Time       `bson:"created_at" json:"created_at"`
	UpdatedAt       time.Time       `bson:"updated_at" json:"updated_at"`
}

func (c Connection) Public() Connection {
	c.TokenConfigured = len(c.TokenCiphertext) > 0
	c.State, c.Problem = Disconnected, ""
	if c.TokenConfigured {
		c.State = Connected
	}
	c.TokenCiphertext = nil
	return c
}

// A nil token preserves the saved credential on edit. Disconnect removes it.
type Input struct {
	Name             string  `json:"name"`
	BaseURL          string  `json:"base_url"`
	Documentation    string  `json:"documentation"`
	Token            *string `json:"token,omitempty"`
	ExpectedRevision int64   `json:"expected_revision"`
}

func (i Input) Validate() error {
	if !validName(i.Name) || !validDocumentation(i.Documentation) {
		return ErrInvalid
	}
	if _, err := ParseBaseURL(i.BaseURL); err != nil {
		return err
	}
	if i.Token != nil && !validToken(*i.Token) {
		return ErrInvalid
	}
	return nil
}
func validName(name string) bool {
	return strings.TrimSpace(name) != "" && len(name) <= MaxNameBytes && utf8.ValidString(name) && !strings.ContainsAny(name, "\r\n\x00")
}
func validDocumentation(text string) bool {
	return len(text) <= MaxDocumentationBytes && utf8.ValidString(text) && !strings.ContainsRune(text, 0)
}
func validToken(token string) bool {
	return token != "" && len(token) <= MaxTokenBytes && strings.IndexFunc(token, func(r rune) bool { return r < 32 || r == 127 }) < 0
}
