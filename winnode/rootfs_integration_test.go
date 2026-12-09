package winnode

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// dockerDistro maps `wsl.exe -d D -u root --exec ARGS` onto `docker exec CONTAINER ARGS`,
// so the in-distro steps run against the real rootfs booted in a container.
type dockerDistro struct {
	container string
	exec      ExecCommander
}

func (d dockerDistro) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	for i, a := range args {
		if a == "--exec" {
			return d.exec.Run(ctx, "docker", append([]string{"exec", d.container}, args[i+1:]...)...)
		}
	}
	return nil, nil // --terminate etc.: nothing to do in a container
}

// TestRootfsIntegration needs the rootfs booted with systemd and the Windows install
// dir's linux\ files mounted at /mnt/c/vam (see installer/windows/test-rootfs.sh):
//
//	VAM2_ROOTFS_CONTAINER=vam2-rootfs-boot go test ./winnode -run Rootfs -v
func TestRootfsIntegration(t *testing.T) {
	c := os.Getenv("VAM2_ROOTFS_CONTAINER")
	if c == "" {
		t.Skip("VAM2_ROOTFS_CONTAINER not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	w := &WSL{Cmd: dockerDistro{container: c}, Exe: "wsl.exe", Distro: DistroName}

	// Start from a fresh install (the container may have run this test before).
	if _, err := w.Sh(ctx, `systemctl stop vamanager2-node 2>/dev/null; rm -f /usr/local/bin/vamanager2-node; rm -rf /etc/vamanager2/* /var/lib/vamanager2/*`); err != nil {
		t.Fatal(err)
	}
	// wslpath exists only under WSL; map the test's "Windows" path to the mount.
	if _, err := w.Sh(ctx, `printf '#!/bin/sh\necho /mnt/c/vam\n' > /usr/local/bin/wslpath && chmod 755 /usr/local/bin/wslpath`); err != nil {
		t.Fatal(err)
	}
	if st, err := w.WaitForSystemd(ctx); err != nil || st != "running" {
		t.Fatalf("systemd: %q %v", st, err)
	}
	updated, err := w.SyncNode(ctx, `C:\Program Files\VAManager 2.0 Node\linux`)
	if err != nil || !updated {
		t.Fatalf("first sync: %v %v", updated, err)
	}
	if updated, err = w.SyncNode(ctx, `C:\Program Files\VAManager 2.0 Node\linux`); err != nil || updated {
		t.Fatalf("second sync must be a no-op: %v %v", updated, err)
	}
	if err := w.SetPanelURL(ctx, "https://panel.test"); err != nil {
		t.Fatal(err)
	}
	if out, _ := w.Exec(ctx, "/bin/cat", "/etc/vamanager2/panel-url"); strings.TrimSpace(string(out)) != "https://panel.test" {
		t.Fatalf("panel-url = %q", out)
	}

	var st *NodeStatus
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		st, err = w.NodeStatus(ctx)
		// panel.test does not resolve: the node keeps trying to pair (the relay starts
		// only once it is paired).
		if err == nil && st.Phase == "pairing" && st.Error != "" {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if st == nil {
		t.Fatalf("no node status: %v", err)
	}
	t.Logf("node: phase=%s panel=%s code=%s relay=%+v error=%s", st.Phase, st.PanelURL, st.PairingCode, st.Relay, st.Error)
	if st.Edition != "selfhosted" || st.PanelURL != "https://panel.test" || !strings.Contains(st.Error, "panel.test") {
		t.Fatalf("status: %+v", st)
	}

	if _, err := w.Exec(ctx, "/usr/bin/docker", "run", "-d", "--name", "vam2-port-test", "-p", "25565:80", "busybox:latest", "sleep", "300"); err == nil {
		defer w.Exec(context.Background(), "/usr/bin/docker", "rm", "-f", "vam2-port-test")
		ports, err := w.PublishedPorts(ctx)
		if err != nil || len(ports) == 0 || ports[0] != (Port{25565, "tcp"}) {
			t.Fatalf("ports: %v %v", ports, err)
		}
	} else {
		t.Logf("skipping the port check (no image pull here): %v", err)
	}
	if addr, err := w.Address(ctx); err != nil || addr == "" {
		t.Fatalf("address: %q %v", addr, err)
	}
	if logs, err := w.NodeLogs(ctx, 20); err != nil || !strings.Contains(string(logs), "vamanager2") {
		t.Fatalf("logs: %v\n%s", err, logs)
	}
	if err := w.StopNode(ctx); err != nil {
		t.Fatal(err)
	}
}
