//go:build linux

package supervisor

import (
	"os"
	"os/signal"
	"syscall"
)

func signalNotifyContext(channel chan<- os.Signal) {
	signal.Notify(channel, syscall.SIGTERM, syscall.SIGINT)
}
