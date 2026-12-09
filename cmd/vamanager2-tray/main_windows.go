//go:build windows

// vamanager2-tray shows the VAManager 2.0 Node status in the notification area. It reads
// the service's local status page (127.0.0.1:8098); it needs no privileges.
package main

import (
	_ "embed"
	"encoding/json"
	"net/http"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"fyne.io/systray"
	"golang.org/x/sys/windows"

	"github.com/pterodactyl/wings/winnode"
)

var (
	//go:embed tray-online.ico
	iconOnline []byte
	//go:embed tray-waiting.ico
	iconWaiting []byte
	//go:embed tray-offline.ico
	iconOffline []byte
)

const statusPage = "http://" + winnode.StatusAddr + "/"

func main() {
	// One tray icon per session.
	name, _ := windows.UTF16PtrFromString(`Local\VAManager2Tray`)
	if _, err := windows.CreateMutex(nil, false, name); err == windows.ERROR_ALREADY_EXISTS {
		return
	}
	systray.Run(onReady, func() {})
}

func onReady() {
	systray.SetIcon(iconOffline)
	systray.SetTitle("VAManager 2.0 Node")
	systray.SetTooltip("VAManager 2.0 Node")

	title := systray.AddMenuItem("VAManager 2.0 Node", "")
	title.Disable()
	status := systray.AddMenuItem("Status: …", "")
	status.Disable()
	relay := systray.AddMenuItem("Relay: …", "")
	relay.Disable()
	relay.Hide()
	code := systray.AddMenuItem("Pairing code", "Copy the pairing code")
	code.Hide()
	systray.AddSeparator()
	open := systray.AddMenuItem("Show status / pairing code", "Open the node status page")
	panel := systray.AddMenuItem("Open Panel", "")
	panel.Hide()
	logs := systray.AddMenuItem("View logs", "")
	systray.AddSeparator()
	quit := systray.AddMenuItem("Close this icon", "The node keeps running")

	var view winnode.TrayView
	refresh := func() {
		view = winnode.NewTrayView(fetch())
		switch view.Icon {
		case "online":
			systray.SetIcon(iconOnline)
		case "waiting":
			systray.SetIcon(iconWaiting)
		default:
			systray.SetIcon(iconOffline)
		}
		systray.SetTooltip("VAManager 2.0 Node: " + view.Status)
		status.SetTitle("Status: " + view.Status)
		if view.Relay != "" {
			relay.SetTitle("Relay: " + view.Relay)
			relay.Show()
		} else {
			relay.Hide()
		}
		if view.Code != "" {
			code.SetTitle("Pairing code: " + view.Code + "   (Copy)")
			code.Show()
		} else {
			code.Hide()
		}
		if view.PanelURL != "" {
			panel.Show()
		} else {
			panel.Hide()
		}
	}
	refresh()
	tick := time.NewTicker(5 * time.Second)
	go func() {
		for {
			select {
			case <-tick.C:
				refresh()
			case <-code.ClickedCh:
				copyText(view.Code)
			case <-open.ClickedCh:
				openURL(statusPage)
			case <-panel.ClickedCh:
				openURL(view.PanelURL + "/nodes")
			case <-logs.ClickedCh:
				openURL(statusPage + "logs")
			case <-quit.ClickedCh:
				systray.Quit()
				return
			}
		}
	}()
}

func fetch() (*winnode.State, error) {
	c := &http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get(statusPage + "api/status")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var st winnode.State
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return nil, err
	}
	return &st, nil
}

func openURL(u string) {
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return
	}
	verb, _ := windows.UTF16PtrFromString("open")
	target, _ := windows.UTF16PtrFromString(u)
	_ = windows.ShellExecute(0, verb, target, nil, nil, windows.SW_SHOWNORMAL)
}

func copyText(s string) {
	if s == "" {
		return
	}
	cmd := exec.Command("clip.exe")
	cmd.Stdin = strings.NewReader(s)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	_ = cmd.Run()
}
