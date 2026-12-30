package cmd

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/apex/log"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/environment"
	"github.com/pterodactyl/wings/internal/nodeupdate"
	"github.com/pterodactyl/wings/remote"
	"github.com/pterodactyl/wings/router"
	"github.com/pterodactyl/wings/server"
	"github.com/pterodactyl/wings/system"
)

// UpdatesEnv is the update folder, set by a Windows service that installs the updates
// the node leaves there.
const UpdatesEnv = "VAM2_UPDATE_DIR"

// setupNodeUpdates lets the Panel update a node that runs under the Windows service.
// A node started some other way has nobody to install the update, so it refuses.
func setupNodeUpdates(manager *server.Manager) {
	dir := os.Getenv(UpdatesEnv)
	if !config.NativeProcesses() || dir == "" || !filepath.IsAbs(dir) {
		return
	}
	key, err := nodeupdate.Key(nodeupdate.PublicKey)
	if err != nil {
		log.WithField("reason", err).Info("updates from the Panel are off")
		return
	}
	cfg := config.Get()
	panel := strings.TrimRight(cfg.PanelLocation, "/")
	router.SetNodeUpdater(&nodeupdate.Updater{
		Dir:      dir,
		Key:      key,
		Platform: runtime.GOOS + "-" + runtime.GOARCH,
		Edition:  config.Edition,
		Current:  system.Version,
		Fetch: func(ctx context.Context, version, name string) (io.ReadCloser, error) {
			u := panel + "/api/remote/node-releases/" + url.PathEscape(version) + "/" + url.PathEscape(name)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
			if err != nil {
				return nil, err
			}
			t := config.Get().Token
			req.Header.Set("Authorization", "Bearer "+t.ID+"."+t.Token)
			req.Header.Set("User-Agent", "VAManager2-Node/v"+system.Version)
			// No overall timeout: the installer is large and home uploads are slow.
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				return nil, err
			}
			if res.StatusCode != http.StatusOK {
				res.Body.Close()
				return nil, fmt.Errorf("the Panel answered %s", res.Status)
			}
			return res.Body, nil
		},
		Warn: func(msg string) { warnPlayers(manager, msg) },
	})
	log.Info("updates from the Panel are on")
}

// warnPlayers tells the players on every running server whose stop command is "stop"
// (Minecraft, Java and Bedrock), which understand "say".
func warnPlayers(manager *server.Manager, msg string) {
	for _, s := range manager.All() {
		stop := s.ProcessConfiguration().Stop
		// A server that was started in a terminal keeps running through the update.
		if s.Environment.State() != environment.ProcessRunningState || s.StartedOutside() ||
			stop.Type != remote.ProcessStopCommand || strings.TrimSpace(stop.Value) != "stop" {
			continue
		}
		if err := s.Environment.SendCommand("say " + msg); err != nil {
			s.Log().WithField("error", err).Warn("could not warn the players about the update")
		}
	}
}
