package config

import "strings"

// Build-time edition settings (set with -ldflags):
//
//	cloud:      -X github.com/pterodactyl/wings/config.Edition=cloud -X github.com/pterodactyl/wings/config.BackendURL=https://manager.shiftytech.dev
//	selfhosted: -X github.com/pterodactyl/wings/config.Edition=selfhosted
var (
	// Edition is "cloud" or "selfhosted".
	Edition = "selfhosted"
	// BackendURL is the Panel a cloud build always pairs with. Empty for selfhosted builds.
	BackendURL = ""
)

const (
	EditionCloud      = "cloud"
	EditionSelfhosted = "selfhosted"
)

// IsCloud reports whether this is the cloud edition with a baked-in Panel.
func IsCloud() bool {
	return Edition == EditionCloud && BakedBackendURL() != ""
}

// BakedBackendURL returns the build-time Panel URL without a trailing slash.
func BakedBackendURL() string {
	return strings.TrimRight(strings.TrimSpace(BackendURL), "/")
}

// TunnelConfiguration controls the outbound connection to the Panel's gateway.
type TunnelConfiguration struct {
	// When enabled the node API is served over the tunnel and no local port is opened.
	Enabled bool `json:"enabled" yaml:"enabled"`
	// The gateway URL, e.g. wss://manager.example.com/api/node/connect.
	URL string `json:"url" yaml:"url"`
}

// RelayConfiguration locates the relay agents (see package relay). The installers put
// them in /usr/local/lib/vamanager2/bin (vamanager2-fetch-agents); names without a slash
// are looked up in PATH.
type RelayConfiguration struct {
	PlayitCLI string `default:"/usr/local/lib/vamanager2/bin/playit" json:"playit_cli" yaml:"playit_cli"`
	Playitd   string `default:"/usr/local/lib/vamanager2/bin/playitd" json:"playitd" yaml:"playitd"`
	Pangolin  string `default:"/usr/local/lib/vamanager2/bin/pangolin" json:"pangolin" yaml:"pangolin"`
}
