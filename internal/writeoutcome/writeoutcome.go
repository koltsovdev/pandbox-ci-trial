// Package writeoutcome tells a write that certainly failed from one whose
// result is unknown. It imports nothing of Pandbox, so every package may use it.
package writeoutcome

import "errors"

// UnconfirmedError is a write the store attempted without learning its
// result: it may have been saved. A refusal before the write, a conflict and a
// failed read are never one.
type UnconfirmedError struct{ Err error }

func (e *UnconfirmedError) Error() string { return e.Err.Error() }
func (e *UnconfirmedError) Unwrap() error { return e.Err }

// MayHaveSaved reports whether a write that returned err was or may have been
// saved: whoever shows the value has to read it again.
func MayHaveSaved(err error) bool {
	var unconfirmed *UnconfirmedError
	return err == nil || errors.As(err, &unconfirmed)
}
