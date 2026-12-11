//go:build !windows

package winnode

import (
	"context"
	"net/http"
)

// VCRuntimeInstalled is true off Windows, where there is nothing to install.
func VCRuntimeInstalled() bool { return true }

// EnsureVCRuntime does nothing off Windows.
func EnsureVCRuntime(context.Context, *http.Client, string, func(string, ...any)) error { return nil }
