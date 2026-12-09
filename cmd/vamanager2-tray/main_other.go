//go:build !windows

// vamanager2-tray is the Windows notification-area app for the node service.
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "vamanager2-tray only runs on Windows.")
	os.Exit(1)
}
