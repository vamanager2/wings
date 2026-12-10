package minecraft

import (
	"context"
	"net"
	"strconv"
	"strings"
	"time"

	"emperror.dev/errors"
	"github.com/magiconair/properties"
)

// Properties holds the server.properties values the player list needs.
type Properties struct {
	RconEnabled  bool
	RconPort     int
	RconPassword string
}

// ParseProperties reads server.properties content. Unknown or broken values are ignored.
func ParseProperties(data []byte) Properties {
	p, err := properties.Load(data, properties.UTF8)
	if err != nil {
		return Properties{}
	}
	p.DisableExpansion = true
	port, _ := strconv.Atoi(strings.TrimSpace(p.GetString("rcon.port", "25575")))
	return Properties{
		RconEnabled:  strings.EqualFold(strings.TrimSpace(p.GetString("enable-rcon", "false")), "true"),
		RconPort:     port,
		RconPassword: p.GetString("rcon.password", ""),
	}
}

// Report is the player list of a server as returned to the Panel.
type Report struct {
	// Reachable is false when the server did not answer the status ping (stopped,
	// still starting, or not a Minecraft: Java Edition server).
	Reachable bool `json:"reachable"`
	*Status
	// Complete is true when Players lists everyone online. The status ping only
	// includes a sample (12 players on vanilla); RCON gives the full list.
	Complete bool `json:"complete"`
	// Source is "ping" or "rcon".
	Source string `json:"source,omitempty"`
	Error  string `json:"error,omitempty"`
}

// HostFor returns the address to dial for a server bound to ip: wildcard
// addresses are reached through loopback.
func HostFor(ip string) string {
	switch ip {
	case "", "0.0.0.0":
		return "127.0.0.1"
	case "::", "[::]":
		return "::1"
	}
	return strings.Trim(ip, "[]")
}

// Players builds the report for a server reachable at host:port. props may be nil when
// server.properties could not be read. RCON is tried on each of rconHosts in turn (the
// RCON port is usually not published, so the container's own address comes second).
func Players(ctx context.Context, host string, port int, props *Properties, rconHosts ...string) Report {
	pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	st, err := Ping(pctx, net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return Report{Reachable: false, Error: err.Error()}
	}
	rep := Report{Reachable: true, Status: st, Source: "ping", Complete: len(st.Players) >= st.Online}
	if rep.Complete || props == nil || !props.RconEnabled || props.RconPassword == "" || props.RconPort <= 0 {
		return rep
	}

	if len(rconHosts) == 0 {
		rconHosts = []string{host}
	}
	var out string
	err = nil
	for _, h := range rconHosts {
		rctx, rcancel := context.WithTimeout(ctx, 2*time.Second)
		out, err = Rcon(rctx, net.JoinHostPort(h, strconv.Itoa(props.RconPort)), props.RconPassword, "list")
		rcancel()
		if err == nil || errors.Is(err, ErrRconAuth) {
			break
		}
	}
	if err != nil {
		rep.Error = "rcon: " + err.Error()
		return rep
	}
	names := ParseList(out)
	if names == nil {
		return rep
	}
	known := map[string]string{}
	for _, p := range st.Players {
		known[strings.ToLower(p.Name)] = p.UUID
	}
	list := make([]Player, 0, len(names))
	for _, n := range names {
		list = append(list, Player{Name: n, UUID: known[strings.ToLower(n)]})
	}
	rep.Players, rep.Complete, rep.Source = list, true, "rcon"
	return rep
}
