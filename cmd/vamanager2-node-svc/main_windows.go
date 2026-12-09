//go:build windows

// vamanager2-node-svc is the VAManager 2.0 Node Windows service. It runs the Linux node
// in the VAManager2 WSL distro.
//
//	vamanager2-node-svc install --edition cloud|selfhosted [--panel URL]   (installer)
//	vamanager2-node-svc uninstall [--purge]                                  (uninstaller)
//	vamanager2-node-svc wait [--timeout 15m] [--ini FILE]                    (installer)
//	vamanager2-node-svc status
//	vamanager2-node-svc run [--console]                                      (the service)
package main

import (
	"context"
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
		if err := winnode.RunService(); err != nil {
			os.Exit(1)
		}
		return
	}
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "install":
		err = install(os.Args[2:])
	case "uninstall":
		err = uninstall(os.Args[2:])
	case "wait":
		err = wait(os.Args[2:])
	case "status":
		err = status()
	case "run":
		err = run(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: vamanager2-node-svc install|uninstall|wait|status|run")
	os.Exit(2)
}

func logf(f string, a ...any) { fmt.Printf(f+"\n", a...) }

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
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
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
