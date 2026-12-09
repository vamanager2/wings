package environment

import (
	"context"
	"fmt"
	"net"

	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
)

// DefaultV4Subnet is the subnet the node's Docker network uses unless the operator
// changed it. Home machines often already run other Docker stacks on it, so when it is
// taken the node picks a free one instead of failing to start.
const DefaultV4Subnet = "172.18.0.0/16"

// subnetCandidates are tried in order when the default subnet is taken.
func subnetCandidates() []string {
	var out []string
	for i := 18; i <= 31; i++ {
		out = append(out, fmt.Sprintf("172.%d.0.0/16", i))
	}
	for i := 250; i <= 254; i++ {
		out = append(out, fmt.Sprintf("10.%d.0.0/16", i))
	}
	return out
}

func overlaps(a, b *net.IPNet) bool {
	return a.Contains(b.IP) || b.Contains(a.IP)
}

// PickFreeSubnet returns the first candidate IPv4 subnet (and its .1 gateway) that does
// not overlap any of used.
func PickFreeSubnet(used []*net.IPNet) (subnet, gateway string, ok bool) {
	for _, c := range subnetCandidates() {
		_, cand, _ := net.ParseCIDR(c)
		free := true
		for _, u := range used {
			if overlaps(cand, u) {
				free = false
				break
			}
		}
		if free {
			gw := make(net.IP, len(cand.IP.To4()))
			copy(gw, cand.IP.To4())
			gw[3] = 1
			return c, gw.String(), true
		}
	}
	return "", "", false
}

// usedSubnets lists the IPv4 subnets of existing Docker networks and host interfaces.
func usedSubnets(ctx context.Context, cli *client.Client) ([]*net.IPNet, error) {
	var out []*net.IPNet
	networks, err := cli.NetworkList(ctx, network.ListOptions{})
	if err != nil {
		return nil, err
	}
	for _, n := range networks {
		for _, c := range n.IPAM.Config {
			if _, ipn, err := net.ParseCIDR(c.Subnet); err == nil && ipn.IP.To4() != nil {
				out = append(out, ipn)
			}
		}
	}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil && !ipn.IP.IsLoopback() {
				out = append(out, ipn)
			}
		}
	}
	return out, nil
}

// subnetInUse reports whether subnet overlaps any of used.
func subnetInUse(subnet string, used []*net.IPNet) bool {
	_, want, err := net.ParseCIDR(subnet)
	if err != nil {
		return false
	}
	for _, u := range used {
		if overlaps(want, u) {
			return true
		}
	}
	return false
}
