//go:build windows

package server

import "errors"

// checkMountPathParents refuses every custom mount on Windows. Mounts are
// Docker bind mounts, and a native Windows node runs servers without Docker.
func checkMountPathParents(string, int) error {
	return errors.New("custom mounts are not supported on Windows nodes")
}
