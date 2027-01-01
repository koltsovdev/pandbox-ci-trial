package main

import "context"

// startBackground runs work until it returns or the returned function is
// called, which cancels it and waits for its end.
func startBackground(parent context.Context, work func(context.Context)) (stop func()) {
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		work(ctx)
	}()
	return func() { cancel(); <-done }
}
