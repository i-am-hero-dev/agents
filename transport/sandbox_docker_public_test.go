package transport

import "testing"

// A gateway started without the public-only check is replaced when it is
// turned on, and the container gets the switch.
func TestGatewayPublicOnlyChangesTheGatewayConfig(t *testing.T) {
	s := Sandbox{Name: "x"}
	off := DockerSandbox{}.gatewayCfg(s)
	on := DockerSandbox{GatewayPublicOnly: true}.gatewayCfg(s)
	if off == on {
		t.Error("the gateway config hash ignores GatewayPublicOnly")
	}
	if publicOnlyEnv(true) != "1" || publicOnlyEnv(false) != "0" {
		t.Error("publicOnlyEnv")
	}
}

func TestPinUpstreamChangesGatewayConfig(t *testing.T) {
	s := Sandbox{Name: "x"}
	d := DockerSandbox{GatewayPublicOnly: true, Routes: []GatewayRoute{AnthropicRoute("fixture")}}
	before := d.gatewayCfg(s)
	d.Routes[0].PinUpstream = true
	if before == d.gatewayCfg(s) {
		t.Fatal("gateway reused after changing route pinning")
	}
}
