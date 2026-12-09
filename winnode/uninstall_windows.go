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
)

// UninstallAll is run by the uninstaller (as an administrator): the service unpairs the
// node and removes its firewall/port rules, then the service is deleted. With purge the
// distro (all game server data), the service account and %ProgramData%\VAManager2 go too.
func UninstallAll(ctx context.Context, purge bool, logf func(string, ...any)) error {
	p, err := DefaultPaths()
	if err != nil {
		return err
	}
	var errs []error
	if err := askServiceToUninstall(ctx, p, purge, logf); err != nil {
		logf("warning: %v", err)
		errs = append(errs, err)
	}
	logf("removing the %s service", ServiceName)
	if err := RemoveService(); err != nil {
		errs = append(errs, err)
	}
	if purge {
		logf("removing the %s account and all node data", ServiceAccount)
		if err := DeleteServiceAccount(); err != nil {
			errs = append(errs, err)
		}
		if err := os.RemoveAll(p.Data); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func askServiceToUninstall(ctx context.Context, p Paths, purge bool, logf func(string, ...any)) error {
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
	logf("unpairing the node and removing its firewall and port rules")
	u := "http://" + StatusAddr + "/api/control/uninstall"
	if purge {
		u += "?purge=1"
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, u, nil)
	req.Header.Set("X-Control-Token", token)
	resp, err := (&http.Client{Timeout: 4 * time.Minute}).Do(req)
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
