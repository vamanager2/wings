//go:build windows

package winnode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/pterodactyl/wings/environment/native"
	"github.com/pterodactyl/wings/internal/winacct"
)

// UninstallAll is run by the uninstaller (as an administrator): the service stops the
// node, unpairs it and removes its firewall rules, then the service is deleted. With
// purge the servers' accounts, all game server data and %ProgramData%\VAManager2 go
// too (including the distro of a node that was moved from WSL).
func UninstallAll(ctx context.Context, purge bool, logf func(string, ...any)) error {
	p, err := DefaultPaths()
	if err != nil {
		return err
	}
	var errs []error
	if err := askServiceToUninstall(ctx, p, logf); err != nil {
		logf("warning: %v", err)
		errs = append(errs, err)
	}
	logf("removing the %s service", ServiceName)
	if err := RemoveService(); err != nil {
		errs = append(errs, err)
	}
	if purge {
		logf("removing the game servers' accounts and all node data")
		if entries, err := os.ReadDir(p.Volumes()); err == nil {
			for _, e := range entries {
				if e.IsDir() {
					if err := winacct.Delete(native.AccountName(e.Name())); err != nil {
						logf("warning: %v", err)
					}
				}
			}
		}
		if err := DeleteServiceAccount(""); err != nil {
			logf("warning: %v", err)
		}
		if err := os.RemoveAll(p.Data); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func askServiceToUninstall(ctx context.Context, p Paths, logf func(string, ...any)) error {
	token, err := ReadControlToken(p)
	if err != nil {
		return fmt.Errorf("cannot read the control token: %w", err)
	}
	if err := StartService(); err != nil {
		return fmt.Errorf("the service is not available, so the node could not be unpaired: %w", err)
	}
	logf("waiting for the service")
	client := &http.Client{Timeout: 5 * time.Second}
	deadline := time.Now().Add(3 * time.Minute)
	for {
		resp, err := client.Get("http://" + StatusAddr + "/api/status")
		if err == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			return errors.New("the service did not answer; the node could not be unpaired")
		}
		time.Sleep(2 * time.Second)
	}
	logf("stopping the game servers, unpairing the node and removing its firewall rules")
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+StatusAddr+"/api/control/uninstall", nil)
	req.Header.Set("X-Control-Token", token)
	resp, err := (&http.Client{Timeout: 5 * time.Minute}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return errors.New(strings.TrimSpace(string(b)))
	}
	return nil
}
