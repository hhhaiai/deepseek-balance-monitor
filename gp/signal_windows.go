//go:build windows

package main

import (
	"os"
	"os/signal"
)

func notifySignals(channel chan<- os.Signal) {
	signal.Notify(channel, os.Interrupt)
}
