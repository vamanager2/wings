package winnode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Port is a published game port.
type Port struct {
	Number int    `json:"port"`
	Proto  string `json:"proto"` // tcp | udp
}

func (p Port) String() string { return fmt.Sprintf("%d/%s", p.Number, p.Proto) }

var dockerPortRe = regexp.MustCompile(`(?:\d+\.\d+\.\d+\.\d+|\[[0-9a-fA-F:]*\]|::):(\d+)(?:-(\d+))?->\d+(?:-\d+)?/(tcp|udp)`)

// ParseDockerPorts reads `docker ps --format {{.Ports}}` output, e.g.
// "0.0.0.0:25565->25565/tcp, [::]:25565->25565/tcp, 0.0.0.0:19132->19132/udp".
func ParseDockerPorts(out string) []Port {
	seen := map[Port]bool{}
	for _, m := range dockerPortRe.FindAllStringSubmatch(out, -1) {
		from, _ := strconv.Atoi(m[1])
		to := from
		if m[2] != "" {
			to, _ = strconv.Atoi(m[2])
		}
		if from < 1 || to > 65535 || to < from || to-from > 1000 {
			continue
		}
		for n := from; n <= to; n++ {
			seen[Port{n, m[3]}] = true
		}
	}
	return sortPorts(seen)
}

func sortPorts(set map[Port]bool) []Port {
	ports := make([]Port, 0, len(set))
	for p := range set {
		ports = append(ports, p)
	}
	sort.Slice(ports, func(i, j int) bool {
		if ports[i].Number != ports[j].Number {
			return ports[i].Number < ports[j].Number
		}
		return ports[i].Proto < ports[j].Proto
	})
	return ports
}

// Networking modes for direct connections.
const (
	// NetMirrored (Windows 11 22H2+): the distro shares the Windows network interfaces;
	// only firewall rules are needed.
	NetMirrored = "mirrored"
	// NetNAT (Windows 10): TCP ports are forwarded with netsh portproxy. portproxy has no
	// UDP support, so UDP games need a relay or Windows 11.
	NetNAT = "nat"
)

// MirroredSupported reports whether this Windows build supports mirrored networking.
func MirroredSupported(build int) bool { return build >= 22621 }

// networkState is what the service has applied, so it only ever removes its own rules.
type networkState struct {
	Firewall []Port `json:"firewall"`
	Proxy    []Port `json:"proxy"`
	Target   string `json:"target,omitempty"`
}

// NetSync keeps Windows Firewall rules (and on NAT, portproxy entries) in line with the
// game ports of a node in direct mode.
type NetSync struct {
	Cmd   Commander
	Netsh string // netsh.exe
	State string // path of network.json
}

func FirewallRuleName(p Port) string { return "VAManager2 game port " + p.String() }

func (n *NetSync) load() networkState {
	var st networkState
	if b, err := os.ReadFile(n.State); err == nil {
		_ = json.Unmarshal(b, &st)
	}
	return st
}

func (n *NetSync) save(st networkState) error {
	b, _ := json.MarshalIndent(st, "", "  ")
	return writeFileAtomic(n.State, append(b, '\n'), 0o644)
}

// Apply makes the rules match ports. mode is NetMirrored or NetNAT; target is the
// distro address for portproxy (NAT only).
func (n *NetSync) Apply(ctx context.Context, ports []Port, mode, target string) error {
	cur := n.load()
	wantFW := map[Port]bool{}
	wantProxy := map[Port]bool{}
	for _, p := range ports {
		wantFW[p] = true
		if mode == NetNAT && p.Proto == "tcp" && target != "" {
			wantProxy[p] = true
		}
	}
	var errs []error
	next := networkState{Target: target}

	have := map[Port]bool{}
	for _, p := range cur.Firewall {
		have[p] = true
		if !wantFW[p] {
			errs = append(errs, n.deleteFirewall(ctx, p))
		}
	}
	for p := range wantFW {
		if !have[p] {
			if err := n.addFirewall(ctx, p); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		next.Firewall = append(next.Firewall, p)
	}

	have = map[Port]bool{}
	for _, p := range cur.Proxy {
		have[p] = true
		if !wantProxy[p] {
			errs = append(errs, n.deleteProxy(ctx, p))
		}
	}
	for p := range wantProxy {
		if !have[p] || cur.Target != target {
			if err := n.addProxy(ctx, p, target); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		next.Proxy = append(next.Proxy, p)
	}

	next.Firewall = sortPorts(toSet(next.Firewall))
	next.Proxy = sortPorts(toSet(next.Proxy))
	errs = append(errs, n.save(next))
	return errors.Join(errs...)
}

// RemoveAll deletes every rule the service created.
func (n *NetSync) RemoveAll(ctx context.Context) error {
	return n.Apply(ctx, nil, NetMirrored, "")
}

func toSet(ports []Port) map[Port]bool {
	m := map[Port]bool{}
	for _, p := range ports {
		m[p] = true
	}
	return m
}

func (n *NetSync) netsh(ctx context.Context, args ...string) error {
	_, err := n.Cmd.Run(ctx, n.Netsh, args...)
	return err
}

func (n *NetSync) addFirewall(ctx context.Context, p Port) error {
	return n.netsh(ctx, "advfirewall", "firewall", "add", "rule", "name="+FirewallRuleName(p),
		"dir=in", "action=allow", "protocol="+strings.ToUpper(p.Proto), "localport="+strconv.Itoa(p.Number))
}

func (n *NetSync) deleteFirewall(ctx context.Context, p Port) error {
	return n.netsh(ctx, "advfirewall", "firewall", "delete", "rule", "name="+FirewallRuleName(p))
}

func (n *NetSync) addProxy(ctx context.Context, p Port, target string) error {
	return n.netsh(ctx, "interface", "portproxy", "add", "v4tov4", "listenaddress=0.0.0.0",
		"listenport="+strconv.Itoa(p.Number), "connectaddress="+target, "connectport="+strconv.Itoa(p.Number))
}

func (n *NetSync) deleteProxy(ctx context.Context, p Port) error {
	return n.netsh(ctx, "interface", "portproxy", "delete", "v4tov4", "listenaddress=0.0.0.0",
		"listenport="+strconv.Itoa(p.Number))
}

// WSLConfigMirrored is the .wslconfig of the service account on Windows 11 22H2+.
const WSLConfigMirrored = "# Written by VAManager 2.0 Node.\n[wsl2]\nnetworkingMode=mirrored\n"

// EnsureWSLConfig writes content to path and reports whether it changed.
func EnsureWSLConfig(path, content string) (bool, error) {
	if b, err := os.ReadFile(path); err == nil && string(b) == content {
		return false, nil
	}
	return true, writeFileAtomic(path, []byte(content), 0o644)
}
