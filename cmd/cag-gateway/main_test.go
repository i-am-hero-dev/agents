package main

import (
	"log/slog"
	"testing"
)

func TestConfigFromEnv(t *testing.T) {
	t.Setenv("GATEWAY_ADDR", "")
	t.Setenv("GATEWAY_ALLOW", " api.anthropic.com:443, ,*.github.com")
	t.Setenv("GATEWAY_ROUTES", `[{"name":"anthropic","upstream":"https://api.anthropic.com","header":"x-api-key","value":"k","pinUpstream":true}]`)
	addr, cfg, err := config(slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if addr != ":3128" || len(cfg.Allow) != 2 || len(cfg.Routes) != 1 || cfg.Routes[0].Value != "k" || !cfg.Routes[0].PinUpstream {
		t.Fatalf("%q %+v", addr, cfg)
	}
	t.Setenv("GATEWAY_ROUTES", "{bad")
	if _, _, err := config(slog.Default()); err == nil {
		t.Fatal("bad routes json must fail")
	}
	t.Setenv("GATEWAY_ROUTES", "null")
	t.Setenv("GATEWAY_ALLOW", "bad host")
	if err := run(slog.Default()); err == nil {
		t.Fatal("bad allow must fail")
	}
}
