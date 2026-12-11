//go:build !windows

package cmd

import (
	"context"
	"os"

	"github.com/pterodactyl/wings/server"
)

// setupNativeNode does nothing: on Linux servers run in Docker containers.
func setupNativeNode() {}

func notifyStopOnStdinClose(chan<- os.Signal) {}

func syncNativeFirewall(context.Context, *server.Manager) {}
