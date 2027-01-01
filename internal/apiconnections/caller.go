package apiconnections

import (
	"context"
	"errors"
)

// Caller says who asks for a change of a connection. Every change takes one.
// The zero Caller is nobody: it has a device's rules and may write nothing, so
// one that was forgotten opens nothing.
type Caller struct {
	browser  bool
	mayWrite func(context.Context) error
}

// errNobody is a change without a caller, or of a device nobody checks.
var errNobody = errors.New("a change of an API connection without a checked caller")

// Browser is the owner's browser, which may move a saved token to another
// address.
func Browser() Caller { return Caller{browser: true} }

// Device is a mobile device. mayWrite is asked right before every write: the
// device may have been revoked since the request came in.
func Device(mayWrite func(context.Context) error) Caller { return Caller{mayWrite: mayWrite} }

func (c Caller) check(ctx context.Context) error {
	switch {
	case c.browser:
		return nil
	case c.mayWrite == nil:
		return errNobody
	}
	return c.mayWrite(ctx)
}

// needsToken: everyone but a browser sends the token of each address it sets,
// so a saved token never goes to an address a device chose. before is the
// connection at the revision the write replaces, empty for a new one.
func (c Caller) needsToken(before Connection, input Input) bool {
	return !c.browser && input.Token == nil && input.BaseURL != before.BaseURL
}
