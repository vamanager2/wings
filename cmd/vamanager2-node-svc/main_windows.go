//go:build windows

// vamanager2-node-svc is the VAManager 2.0 Node Windows service. It runs the native
// node (vamanager2-node.exe, installed next to it) and serves the local status page.
//
//	vamanager2-node-svc install --edition cloud|selfhosted [--panel URL]   (installer)
//	vamanager2-node-svc uninstall [--purge]                                  (uninstaller)
//	vamanager2-node-svc wait [--timeout 15m] [--ini FILE]                    (installer)
//	vamanager2-node-svc fetch-agents                                         (installer)
//	vamanager2-node-svc status
//	vamanager2-node-svc run [--console]                                      (the service)
//	vamanager2-node-svc migrate-wsl         (the service, once: export a WSL-based node)
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/pterodactyl/wings/winnode"
)

func main() {
	if winnode.IsService() {
		run := winnode.RunService
		if len(os.Args) > 1 && os.Args[1] == "migrate-wsl" {
			run = winnode.RunMigrationService
		}
		if err := run(); err != nil {
			os.Exit(1)
		}
		return
	}
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "install", "uninstall", "fetch-agents":
		openSetupLog()
	}
	switch os.Args[1] {
	case "install":
		err = install(os.Args[2:])
	case "uninstall":
		err = uninstall(os.Args[2:])
	case "wait":
		err = wait(os.Args[2:])
	case "fetch-agents":
		err = fetchAgents()
	case "status":
		err = status()
	case "run":
		err = run(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		if setupLog != nil {
			setupLog.Printf("error: %v", err)
		}
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: vamanager2-node-svc install|uninstall|wait|fetch-agents|status|run")
	os.Exit(2)
}

// logf prints a line and, for the installer's commands, keeps it in
// %ProgramData%\VAManager2\logs\setup.log (Setup runs them without a console).
func logf(f string, a ...any) {
	fmt.Printf(f+"\n", a...)
	if setupLog != nil {
		setupLog.Printf(f, a...)
	}
}

var setupLog *winnode.FileLog

func openSetupLog() {
	if p, err := winnode.DefaultPaths(); err == nil && os.MkdirAll(p.Logs(), 0o755) == nil {
		setupLog = &winnode.FileLog{Path: filepath.Join(p.Logs(), "setup.log"), MaxSize: 2 << 20}
	}
}

func install(args []string) error {
	fs := flag.NewFlagSet("install", flag.ExitOnError)
	edition := fs.String("edition", "", "cloud or selfhosted")
	panel := fs.String("panel", "", "self-hosted: the Panel address")
	_ = fs.Parse(args)
	if *edition != "cloud" && *edition != "selfhosted" {
		return fmt.Errorf("--edition must be cloud or selfhosted")
	}
	p := strings.TrimRight(strings.TrimSpace(*panel), "/")
	if p != "" && !strings.HasPrefix(p, "https://") && !strings.HasPrefix(p, "http://") {
		return fmt.Errorf("--panel must be an http(s) URL")
	}
	if *edition == "cloud" {
		p = ""
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	paths, err := winnode.DefaultPaths()
	if err != nil {
		return err
	}
	// Moving a large node from WSL can take a while.
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Hour)
	defer cancel()
	err = winnode.Install(ctx, paths, winnode.InstallOptions{
		Edition: *edition, PanelURL: p, InstallDir: filepath.Dir(exe), Exe: exe, Logf: logf,
	})
	if err == nil {
		logf("the %s service is installed and starting", winnode.ServiceName)
	}
	return err
}

func uninstall(args []string) error {
	fs := flag.NewFlagSet("uninstall", flag.ExitOnError)
	purge := fs.Bool("purge", false, "also delete all game server data")
	_ = fs.Parse(args)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	return winnode.UninstallAll(ctx, *purge, logf)
}

func wait(args []string) error {
	fs := flag.NewFlagSet("wait", flag.ExitOnError)
	timeout := fs.Duration("timeout", 15*time.Minute, "how long to wait")
	ini := fs.String("ini", "", "write the result to this INI file")
	_ = fs.Parse(args)
	paths, err := winnode.DefaultPaths()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	st := winnode.WaitReady(ctx, paths, time.Second)
	if *ini != "" {
		if err := os.WriteFile(*ini, []byte(st.INI()), 0o644); err != nil {
			return err
		}
	}
	fmt.Print(st.INI())
	if !st.Ready() {
		return fmt.Errorf("the node is not ready yet (%s)", st.Phase)
	}
	return nil
}

// fetchAgents installs the relay agents next to the node, and the Visual C++
// runtime Bedrock servers need if Windows does not have it yet.
func fetchAgents() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	paths, err := winnode.DefaultPaths()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	// The data folder is locked to administrators before anything is run from it.
	if err := winnode.LockDownData(paths); err != nil {
		return err
	}
	return errors.Join(
		winnode.FetchAgents(ctx, nil, winnode.AgentsDir(filepath.Dir(exe)), winnode.WindowsAgents, logf),
		winnode.EnsureVCRuntime(ctx, nil, paths.Tmp(), logf),
	)
}

func status() error {
	paths, err := winnode.DefaultPaths()
	if err != nil {
		return err
	}
	b, err := os.ReadFile(paths.Status())
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(b)
	return err
}

// run --console runs the service in this console (for debugging).
func run(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	console := fs.Bool("console", false, "run in this console instead of as a service")
	_ = fs.Parse(args)
	if !*console {
		return winnode.RunService()
	}
	s, err := winnode.NewWindowsService(logf)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	logf("status page: http://%s/ (Ctrl+C stops)", winnode.StatusAddr)
	return winnode.Serve(ctx, s)
}
