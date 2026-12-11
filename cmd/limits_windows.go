//go:build windows

package cmd

// connectionLimits returns the number of connections the HTTP and SFTP servers
// may each have open at once. Windows has no open file limit to base this on.
func connectionLimits() (int, int) {
	return 3072, 1024
}
