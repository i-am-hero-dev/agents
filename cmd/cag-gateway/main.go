// Command cag-gateway runs the sandbox gateway (see package gateway) in its
// own container beside a sandbox. Configured by environment only:
//
//	GATEWAY_ADDR    listen address (default ":3128")
//	GATEWAY_ALLOW   comma-separated egress allow-list, e.g. "api.anthropic.com:443,*.github.com"
//	GATEWAY_ROUTES  JSON list of {"name","upstream","header","value"} routes
//	GATEWAY_FORWARDS JSON list of {"name","port","target"} TCP forwards
//	GATEWAY_PUBLIC_ONLY "1": refuse to connect to non-public addresses (checked at connect time)
package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/i-am-hero-dev/agents/gateway"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		log.Error("gateway", "err", err)
		os.Exit(1)
	}
}

func forwards() ([]gateway.Forward, error) {
	raw := os.Getenv("GATEWAY_FORWARDS")
	if raw == "" || raw == "null" {
		return nil, nil
	}
	var fs []gateway.Forward
	if err := json.Unmarshal([]byte(raw), &fs); err != nil {
		return nil, err
	}
	return fs, gateway.CheckForwards(fs)
}

func config(log *slog.Logger) (string, gateway.Config, error) {
	addr := os.Getenv("GATEWAY_ADDR")
	if addr == "" {
		addr = ":3128"
	}
	cfg := gateway.Config{Logger: log, PublicOnly: os.Getenv("GATEWAY_PUBLIC_ONLY") == "1"}
	for _, a := range strings.Split(os.Getenv("GATEWAY_ALLOW"), ",") {
		if a = strings.TrimSpace(a); a != "" {
			cfg.Allow = append(cfg.Allow, a)
		}
	}
	if raw := os.Getenv("GATEWAY_ROUTES"); raw != "" && raw != "null" {
		var routes []struct{ Name, Upstream, Header, Value string }
		if err := json.Unmarshal([]byte(raw), &routes); err != nil {
			return "", cfg, err
		}
		for _, r := range routes {
			cfg.Routes = append(cfg.Routes, gateway.Route(r))
		}
	}
	return addr, cfg, nil
}

func run(log *slog.Logger) error {
	addr, cfg, err := config(log)
	if err != nil {
		return err
	}
	g, err := gateway.New(cfg)
	if err != nil {
		return err
	}
	fs, err := forwards()
	if err != nil {
		return err
	}
	if len(fs) > 0 {
		errc := make(chan error, 1)
		go func() { errc <- gateway.ServeForwards(context.Background(), fs, log, cfg.DialTimeout) }()
		select {
		case err := <-errc: // a port that cannot be bound fails the gateway at once
			return err
		case <-time.After(200 * time.Millisecond):
		}
	}
	log.Info("gateway listening", "addr", addr, "allow", len(cfg.Allow), "routes", len(cfg.Routes), "forwards", len(fs))
	srv := &http.Server{Addr: addr, Handler: g, ReadHeaderTimeout: 10 * time.Second}
	return srv.ListenAndServe()
}
