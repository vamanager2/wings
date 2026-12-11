//go:build !windows

package config

func defaultLocation() string { return "/etc/vamanager2/config.yml" }

// applyPlatformDefaults changes defaults that differ by platform. The struct
// tags already hold the Linux defaults.
func applyPlatformDefaults(*Configuration) {}

// DefaultRootDirectory is where the node keeps its data before a
// configuration file exists.
func DefaultRootDirectory() string { return "/var/lib/vamanager2" }

// RunDirectory holds runtime state (relay status and the like).
func RunDirectory() string { return "/run/vamanager2" }

// NativeProcesses reports whether servers run as plain processes (the native
// Windows node) instead of in Docker containers.
func NativeProcesses() bool { return false }

// normalizePlatformPaths fixes paths a configuration file brought from another
// platform. Linux paths are what the file is written with.
func normalizePlatformPaths(*Configuration) {}
