package router

import (
	"context"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/pterodactyl/wings/environment/docker"
	"github.com/pterodactyl/wings/minecraft"
	"github.com/pterodactyl/wings/server"
)

// getServerMinecraftPlayers returns who is online on a Minecraft: Java Edition server.
// The node asks the server itself (status ping, then RCON for the full list), because
// the Panel cannot reach game ports behind a node's tunnel.
func getServerMinecraftPlayers(c *gin.Context) {
	s := ExtractServer(c)
	if s.Environment.State() != "running" {
		c.JSON(http.StatusOK, minecraft.Report{Reachable: false, Error: "server is not running"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	alloc := s.Config().Allocations.DefaultMapping
	host := minecraft.HostFor(alloc.Ip)
	props := readMinecraftProperties(s)
	rconHosts := []string{host}
	if ip := containerIP(ctx, s); ip != "" {
		rconHosts = append(rconHosts, ip)
	}
	c.JSON(http.StatusOK, minecraft.Players(ctx, host, alloc.Port, props, rconHosts...))
}

func readMinecraftProperties(s *server.Server) *minecraft.Properties {
	f, _, err := s.Filesystem().File("server.properties")
	if err != nil {
		return nil
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return nil
	}
	p := minecraft.ParseProperties(data)
	return &p
}

// containerIP is the server container's address on its Docker network, where an
// unpublished RCON port can still be reached from the node.
func containerIP(ctx context.Context, s *server.Server) string {
	env, ok := s.Environment.(*docker.Environment)
	if !ok {
		return ""
	}
	info, err := env.ContainerInspect(ctx)
	if err != nil || info.NetworkSettings == nil {
		return ""
	}
	for _, n := range info.NetworkSettings.Networks {
		if n != nil && n.IPAddress != "" {
			return n.IPAddress
		}
	}
	return ""
}
