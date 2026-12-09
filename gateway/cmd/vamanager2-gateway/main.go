// Command vamanager2-gateway holds the outbound tunnels of VAManager 2.0 nodes and
// proxies Panel and browser traffic to them. It runs next to the Panel.
//
// Environment:
//
//	GATEWAY_LISTEN        listen address (default :8081)
//	GATEWAY_SECRET        shared secret with the Panel (required, >= 32 chars)
//	GATEWAY_PANEL_URL     Panel base URL reachable from the gateway (default http://panel)
//	GATEWAY_HEARTBEAT     heartbeat interval to the Panel (default 60s)
//	GATEWAY_TRUSTED_PROXIES comma-separated IPs/CIDRs whose CF-Connecting-IP / X-Forwarded-For
//	                      headers are believed (default: loopback and private ranges)
package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/pterodactyl/wings/gateway"
	"github.com/pterodactyl/wings/system"
)

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	secret := os.Getenv("GATEWAY_SECRET")
	if len(secret) < 32 {
		log.Fatal("GATEWAY_SECRET must be set to at least 32 characters (the same value as the Panel's GATEWAY_SECRET)")
	}
	heartbeat, err := time.ParseDuration(env("GATEWAY_HEARTBEAT", "60s"))
	if err != nil || heartbeat < 5*time.Second {
		log.Fatal("GATEWAY_HEARTBEAT must be a duration of at least 5s")
	}

	panel := &gateway.PanelClient{BaseURL: env("GATEWAY_PANEL_URL", "http://panel"), Secret: secret}
	reporter := &gateway.PanelReporter{Panel: panel, Logf: log.Printf}
	var trusted []*net.IPNet
	if v := os.Getenv("GATEWAY_TRUSTED_PROXIES"); v != "" {
		if trusted, err = gateway.ParseTrustedProxies(strings.Split(v, ",")); err != nil {
			log.Fatalf("GATEWAY_TRUSTED_PROXIES: %v", err)
		}
	}
	gw := gateway.New(gateway.Config{Secret: secret, TrustedProxies: trusted, Logf: log.Printf}, panel, reporter)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go reporter.Run(ctx, gw.Hub, heartbeat)

	srv := &http.Server{
		Addr:              env("GATEWAY_LISTEN", ":8081"),
		Handler:           gw,
		ReadHeaderTimeout: 15 * time.Second,
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		gw.Shutdown(sctx)
		_ = srv.Shutdown(sctx)
	}()

	log.Printf("vamanager2-gateway %s listening on %s", system.Version, srv.Addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
