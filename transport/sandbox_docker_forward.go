package transport

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/i-am-hero-dev/agents/gateway"
)

// checkDockerForwards validates the forwards the gateway will serve: well
// formed, unique, and not on the gateway's own proxy port.
func checkDockerForwards(fs []TCPForward) error {
	if err := gateway.CheckForwards(fs); err != nil {
		return fmt.Errorf("%w: %v", ErrSandbox, err)
	}
	for _, f := range fs {
		if strconv.Itoa(f.Port) == GatewayPort {
			return fmt.Errorf("%w: forward %q: port %d is the gateway's own", ErrSandbox, f.Name, f.Port)
		}
	}
	return nil
}

// gatewayCfg identifies what the gateway was started with, so a changed
// allow-list, route (or secret), forward or image replaces the gateway
// instead of silently reusing the old one. A hash, so the label carries no
// secrets.
func (d DockerSandbox) gatewayCfg(s Sandbox) string {
	b, _ := json.Marshal([]any{d.GatewayImage, s.Network.Allow, d.Routes, d.Forwards, d.GatewayPublicOnly})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:8])
}

// currentGateway returns the sandbox's gateway if it was started with cfg.
// Gateways of the same sandbox started with another configuration are
// removed, so Up creates a fresh one.
func (d DockerSandbox) currentGateway(ctx context.Context, s Sandbox, cfg string) ([]string, error) {
	same, err := d.Engine.ListContainers(ctx, map[string]string{labelSandbox: s.Name, labelRole: "gateway", labelCfg: cfg})
	if err != nil || len(same) > 0 {
		return same, err
	}
	all, err := d.Engine.ListContainers(ctx, map[string]string{labelSandbox: s.Name, labelRole: "gateway"})
	if err != nil {
		return nil, err
	}
	for _, id := range all {
		if err := d.Engine.RemoveContainer(ctx, id); err != nil {
			return nil, fmt.Errorf("sandbox gateway (old configuration): %w", err)
		}
	}
	return nil, nil
}

// publicOnlyEnv is the value of GATEWAY_PUBLIC_ONLY for the gateway container.
func publicOnlyEnv(on bool) string {
	if on {
		return "1"
	}
	return "0"
}
