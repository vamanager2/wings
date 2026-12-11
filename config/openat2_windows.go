//go:build windows

package config

// probeOpenat2 is always false on Windows; the server filesystem confines
// paths with os.Root instead.
func probeOpenat2() bool { return false }
