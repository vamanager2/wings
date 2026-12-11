package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	log2 "log"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/apex/log"
	"github.com/spf13/cobra"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/pairing"
	"github.com/pterodactyl/wings/relay"
	"github.com/pterodactyl/wings/router"
	"github.com/pterodactyl/wings/system"
	"github.com/pterodactyl/wings/tunnel"
)

// nodePaths are the pairing files next to the configuration file.
func nodePaths() pairing.Paths { return pairing.PathsFor(configPath) }

// panelURLForEdition returns the Panel a cloud build always uses, or "" for self-hosted.
func fixedPanelURL() string {
	if config.IsCloud() {
		return config.BakedBackendURL()
	}
	return ""
}

// pairIfNeeded runs pairing (and Setup Mode) when there is no configuration yet. It
// blocks until the node is paired and returns false if it was interrupted.
func pairIfNeeded() bool {
	paths := nodePaths()
	if paths.Paired() {
		return true
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ctx, stopStdin := stopOnStdinClose(ctx) // how the Windows service stops the node
	defer stopStdin()

	b := &pairing.Bootstrap{
		Paths:         paths,
		Edition:       config.Edition,
		FixedPanelURL: fixedPanelURL(),
		Version:       system.Version,
		DataDir:       config.DefaultRootDirectory(),
		SetupListen:   setupListen,
		Logf:          log2.Printf,
	}
	log2.Printf("this node is not paired yet (no %s)", paths.Config())
	if err := b.Run(ctx); err != nil {
		if errors.Is(err, context.Canceled) {
			return false
		}
		log2.Fatalf("pairing failed: %v", err)
	}
	return true
}

var setupListen = pairing.DefaultSetupListen

// tunnelURL is the gateway endpoint: tunnel.url from the configuration, or derived from
// the Panel address (remote).
func tunnelURL(c *config.Configuration) (string, error) {
	raw := c.Tunnel.URL
	if raw == "" {
		raw = c.PanelLocation
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("no tunnel url or panel address in the configuration")
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	}
	if c.Tunnel.URL == "" {
		u.Path = strings.TrimRight(u.Path, "/") + tunnel.ConnectPath
	}
	return u.String(), nil
}

// startTunnel opens the outbound tunnel and returns the listener the node API serves
// on. onFatal is called when the Panel no longer knows this node (revoked or deleted).
func startTunnel(ctx context.Context, onFatal func(error)) (*tunnel.Listener, error) {
	c := config.Get()
	u, err := tunnelURL(c)
	if err != nil {
		return nil, err
	}
	paths := nodePaths()
	key, err := pairing.LoadOrCreateIdentity(paths.Identity())
	if err != nil {
		return nil, err
	}
	status, _ := paths.ReadStatus()
	status.Edition, status.NodeUUID, status.PanelURL = config.Edition, c.Uuid, strings.TrimRight(c.PanelLocation, "/")
	status.SetupCode, status.SetupURL, status.PairingCode, status.CodeExpiresAt = "", "", "", time.Time{}

	client := &tunnel.Client{
		URL:      u,
		NodeUUID: c.Uuid,
		Key:      key,
		Version:  system.Version,
		OS:       pairing.DetectSystem(system.Version, config.Edition, config.Get().System.Data).OS,
		OnState: func(s tunnel.State, err error) {
			switch s {
			case tunnel.StateConnected:
				status.Phase, status.Error = pairing.PhaseConnected, ""
				log.WithField("gateway", u).Info("tunnel connected")
			case tunnel.StateWaiting:
				status.Phase = pairing.PhaseConnecting
				if err != nil {
					status.Error = err.Error()
					log.WithField("error", err).Warn("tunnel disconnected, retrying")
				}
			default:
				status.Phase = pairing.PhaseConnecting
			}
			_ = paths.WriteStatus(status)
		},
	}
	l := client.Listener()
	go func() {
		err := client.Run(ctx)
		if errors.Is(err, tunnel.ErrRevoked) || errors.Is(err, tunnel.ErrUnknownNode) {
			onFatal(err)
		}
	}()
	log.WithField("gateway", u).Info("node API is served over the outbound tunnel; no inbound port is opened")
	return l, nil
}

// forgetPairing is called when the Panel revoked or deleted this node: the configuration
// and identity are removed so the next start pairs again with a fresh key.
func forgetPairing(reason error) {
	paths := nodePaths()
	if err := paths.Reset(true); err != nil {
		log.WithField("error", err).Error("failed to remove the old pairing")
	}
	_ = paths.WriteStatus(pairing.Status{Phase: pairing.PhaseRevoked, Edition: config.Edition, Error: reason.Error()})
	log.WithField("reason", reason.Error()).Error("the Panel no longer accepts this node; it will pair again on the next start")
}

var (
	relayRunDir     = filepath.Join(config.RunDirectory(), "relay")
	relayStatusFile = filepath.Join(relayRunDir, "status.json")
)

// nodeStatus is what `status --json` prints: the pairing status plus the relay summary
// while the node runs.
type nodeStatus struct {
	pairing.Status
	Relay *relay.Brief `json:"relay,omitempty"`
}

func newStatusCommand() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Shows whether this node is paired and connected, and the current setup or pairing code.",
		Run: func(cmd *cobra.Command, _ []string) {
			paths := nodePaths()
			st, err := paths.ReadStatus()
			if err != nil {
				fmt.Fprintf(os.Stderr, "could not read %s: %v\n", paths.Status(), err)
				os.Exit(1)
			}
			if st.Phase == "" {
				st.Phase = pairing.PhaseSetup
				if paths.Paired() {
					st.Phase = pairing.PhaseConnecting
				}
				st.Edition = config.Edition
			}
			out := nodeStatus{Status: st, Relay: relay.ReadBrief(relayStatusFile, time.Now())}
			if asJSON {
				_ = json.NewEncoder(os.Stdout).Encode(out)
				return
			}
			printStatus(out)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the status as JSON")
	return cmd
}

func printStatus(st nodeStatus) {
	line := func(k, v string) {
		if v != "" {
			fmt.Printf("  %-14s %s\n", k+":", v)
		}
	}
	fmt.Println("VAManager 2.0 Node")
	line("Edition", st.Edition)
	switch st.Phase {
	case pairing.PhaseSetup:
		line("State", "Setup Mode: waiting for a Panel address")
	case pairing.PhasePairing:
		line("State", "waiting to be paired")
	case pairing.PhaseConnecting:
		line("State", "paired, connecting to the Panel")
	case pairing.PhaseConnected:
		line("State", "connected")
	case pairing.PhaseRevoked:
		line("State", "removed from the Panel; restart the service to pair again")
	}
	line("Panel", st.PanelURL)
	line("Node", st.NodeUUID)
	if st.Relay != nil {
		relayLine := st.Relay.Provider + " (" + st.Relay.State + ")"
		if st.Relay.Error != "" {
			relayLine += ": " + st.Relay.Error
		}
		line("Relay", relayLine)
	}
	if st.PairingCode != "" {
		line("Pairing code", st.PairingCode)
		if !st.CodeExpiresAt.IsZero() {
			line("Code expires", st.CodeExpiresAt.Local().Format("15:04:05"))
		}
		fmt.Println("\n  Enter the pairing code in your Panel under Nodes > Add node.")
	}
	if st.SetupURL != "" && st.SetupCode != "" {
		line("Setup page", st.SetupURL)
		line("Setup code", st.SetupCode)
	}
	line("Last error", st.Error)
}

func newSetupCommand() *cobra.Command {
	var panel string
	var wait time.Duration
	cmd := &cobra.Command{
		Use:   "setup --panel URL",
		Short: "Chooses the Panel this node pairs with (without the Setup Mode web page).",
		Long: "Stores the Panel address. A running node service picks it up within a few seconds and shows a\n" +
			"pairing code; this command waits for that code and prints it.",
		Run: func(cmd *cobra.Command, _ []string) {
			paths := nodePaths()
			if fixed := fixedPanelURL(); fixed != "" {
				fmt.Fprintf(os.Stderr, "This is a cloud build: it always pairs with %s.\n", fixed)
				os.Exit(1)
			}
			if paths.Paired() {
				fmt.Fprintln(os.Stderr, "This node is already paired. Run `vamanager2-node reset` first to pair it with another Panel.")
				os.Exit(1)
			}
			u, err := pairing.ValidatePanelURL(panel)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if _, err := (&pairing.API{PanelURL: u}).Hello(ctx); err != nil {
				fmt.Fprintf(os.Stderr, "%s: %v\n", u, err)
				os.Exit(1)
			}
			if err := paths.WritePanelURL(u); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			fmt.Printf("Panel set to %s.\n", u)
			deadline := time.Now().Add(wait)
			for time.Now().Before(deadline) {
				st, _ := paths.ReadStatus()
				if st.PanelURL == u && st.PairingCode != "" {
					fmt.Printf("\nPairing code: %s\nEnter it in your Panel under Nodes > Add node.\n", st.PairingCode)
					return
				}
				time.Sleep(500 * time.Millisecond)
			}
			fmt.Println("The node service has not shown a pairing code yet. Is it running? Check with `vamanager2-node status`.")
		},
	}
	cmd.Flags().StringVar(&panel, "panel", "", "the Panel address, e.g. https://panel.example.com")
	cmd.Flags().DurationVar(&wait, "wait", 30*time.Second, "how long to wait for the pairing code")
	_ = cmd.MarkFlagRequired("panel")
	return cmd
}

func newResetCommand() *cobra.Command {
	var keepPanel, yes bool
	cmd := &cobra.Command{
		Use:   "reset",
		Short: "Unpairs this node so it can be paired again (game server data is kept).",
		Run: func(cmd *cobra.Command, _ []string) {
			if !yes {
				fmt.Print("This removes the pairing with the Panel. Game server files are kept. Continue? [y/N] ")
				var answer string
				_, _ = fmt.Scanln(&answer)
				if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
					fmt.Println("Cancelled.")
					return
				}
			}
			paths := nodePaths()
			// Tell the Panel (best effort) so the node disappears there right away.
			if paths.Paired() {
				if err := config.FromFile(configPath); err == nil {
					c := config.Get()
					if key, err := pairing.LoadOrCreateIdentity(paths.Identity()); err == nil && c.Uuid != "" && c.PanelLocation != "" {
						ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
						if err := (&pairing.API{PanelURL: c.PanelLocation}).Unpair(ctx, key, c.Uuid); err != nil {
							fmt.Printf("Could not tell the Panel (%v); remove the node there by hand.\n", err)
						}
						cancel()
					}
				}
			}
			if err := paths.Reset(keepPanel); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			fmt.Println("Pairing removed. Restart the node service to pair again:")
			if runtime.GOOS == "windows" {
				fmt.Println("  Restart-Service VAManager2Node   (PowerShell, as an administrator)")
			} else {
				fmt.Println("  sudo systemctl restart vamanager2-node")
			}
		},
	}
	cmd.Flags().BoolVar(&keepPanel, "keep-panel", false, "keep the stored Panel address (self-hosted)")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask for confirmation")
	return cmd
}

// relayManager runs the relay agent (playit / Pangolin); stopped on shutdown.
var relayManager *relay.Manager

// startRelay starts the agent of the stored relay provider and exposes the relay to the
// Panel through the node API. Failures only disable the relay, not the node.
func startRelay(ctx context.Context) {
	paths := nodePaths()
	key, err := pairing.LoadOrCreateIdentity(paths.Identity())
	if err != nil {
		log.WithField("error", err).Warn("relay disabled: cannot load the node identity")
		return
	}
	rc := config.Get().Relay
	host, _ := os.Hostname()
	m, err := relay.NewManager(relay.Options{
		Dir:       paths.Dir,
		RunDir:    relayRunDir,
		Identity:  key,
		PlayitCLI: rc.PlayitCLI,
		Playitd:   rc.Playitd,
		Pangolin:  rc.Pangolin,
		AgentName: "vamanager2-" + host,
		Logf:      func(f string, a ...any) { log.Info(fmt.Sprintf(f, a...)) },
	})
	if err != nil {
		log.WithField("error", err).Warn("relay disabled")
		return
	}
	m.Start(ctx)
	go m.PublishStatus(ctx, relayStatusFile, 10*time.Second)
	relayManager = m
	router.Relay = m
	log.WithField("provider", m.Status().Provider).Info("relay started")
}
