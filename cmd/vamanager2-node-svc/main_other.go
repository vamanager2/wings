//go:build !windows

// vamanager2-node-svc is the Windows service; on other systems the node runs directly
// (see installer/linux).
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "vamanager2-node-svc only runs on Windows; on Linux use the vamanager2-node service.")
	os.Exit(1)
}
