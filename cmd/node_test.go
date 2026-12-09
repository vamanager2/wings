package cmd

import (
	"testing"

	"github.com/pterodactyl/wings/config"
)

func TestTunnelURL(t *testing.T) {
	cases := []struct {
		remote, tunnel, want string
	}{
		{"https://manager.shiftytech.dev", "", "wss://manager.shiftytech.dev/api/node/connect"},
		{"http://10.0.0.5:8080/", "", "ws://10.0.0.5:8080/api/node/connect"},
		{"https://panel.example.com/sub", "", "wss://panel.example.com/sub/api/node/connect"},
		{"https://panel.example.com", "wss://gw.example.com/custom", "wss://gw.example.com/custom"},
	}
	for _, c := range cases {
		cfg := &config.Configuration{PanelLocation: c.remote}
		cfg.Tunnel.URL = c.tunnel
		got, err := tunnelURL(cfg)
		if err != nil || got != c.want {
			t.Errorf("tunnelURL(%q, %q) = %q, %v; want %q", c.remote, c.tunnel, got, err, c.want)
		}
	}
	if _, err := tunnelURL(&config.Configuration{}); err == nil {
		t.Error("expected an error without any address")
	}
}
