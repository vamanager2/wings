package environment

import (
	"net"
	"testing"
)

func cidrs(t *testing.T, in ...string) []*net.IPNet {
	t.Helper()
	var out []*net.IPNet
	for _, s := range in {
		_, n, err := net.ParseCIDR(s)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

func TestPickFreeSubnet(t *testing.T) {
	cases := []struct {
		used          []string
		subnet, gw    string
		expectNoMatch bool
	}{
		{used: nil, subnet: "172.18.0.0/16", gw: "172.18.0.1"},
		{used: []string{"172.17.0.0/16", "172.18.0.0/16"}, subnet: "172.19.0.0/16", gw: "172.19.0.1"},
		// A small network inside the default range also blocks it.
		{used: []string{"172.18.5.0/24"}, subnet: "172.19.0.0/16", gw: "172.19.0.1"},
		// A huge network covering all of 172.16/12 pushes us to 10.x.
		{used: []string{"172.16.0.0/12"}, subnet: "10.250.0.0/16", gw: "10.250.0.1"},
		{used: []string{"172.16.0.0/12", "10.0.0.0/8"}, expectNoMatch: true},
	}
	for _, c := range cases {
		subnet, gw, ok := PickFreeSubnet(cidrs(t, c.used...))
		if c.expectNoMatch {
			if ok {
				t.Errorf("used %v: expected no free subnet, got %s", c.used, subnet)
			}
			continue
		}
		if !ok || subnet != c.subnet || gw != c.gw {
			t.Errorf("used %v: got %s %s %v, want %s %s", c.used, subnet, gw, ok, c.subnet, c.gw)
		}
	}
}

func TestSubnetInUse(t *testing.T) {
	used := cidrs(t, "192.168.1.0/24", "172.18.0.0/16")
	if !subnetInUse(DefaultV4Subnet, used) {
		t.Error("default subnet should be in use")
	}
	if subnetInUse("172.19.0.0/16", used) {
		t.Error("172.19.0.0/16 should be free")
	}
}
