package transport

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

// gateways returns the gateway specs the fake daemon was asked to create.
func gateways(f *fakeDaemon) []ContainerSpec {
	var gw []ContainerSpec
	for _, s := range f.created {
		if s.Labels[labelRole] == "gateway" {
			gw = append(gw, s)
		}
	}
	return gw
}

// TestDockerSandboxForwards checks that forwards reach the gateway's env,
// the agent learns gateway:<port>, and a changed forward list replaces the
// running gateway instead of reusing a stale one.
func TestDockerSandboxForwards(t *testing.T) {
	f := newFakeDaemon(t)
	f.images[DefaultGatewayImage] = true
	d := fakeSandbox(f, "/src/repo")
	d.GatewayImage = DefaultGatewayImage
	d.Sandbox.Network = Network{Mode: NetAllow, Allow: AnthropicHosts}
	d.Forwards = []TCPForward{{Name: "test-mongo", Port: 27017, Target: "host.docker.internal:55013"}}

	run := func() {
		t.Helper()
		p, err := Start(context.Background(), d, []string{"-p"}, CommandOpts{}, Stdio{Stdin: strings.NewReader(""), Stdout: io.Discard})
		if err != nil {
			t.Fatal(err)
		}
		_ = p.Wait()
	}
	run()
	run()
	if gw := gateways(f); len(gw) != 1 {
		t.Fatalf("same config: gateway created %d times, want 1", len(gw))
	}
	genv := strings.Join(gateways(f)[0].Env, "\n")
	if !strings.Contains(genv, `GATEWAY_FORWARDS=[{"name":"test-mongo","port":27017,"target":"host.docker.internal:55013"}]`) {
		t.Errorf("gateway env: %s", genv)
	}
	var agent ContainerSpec
	for _, s := range f.created {
		if s.Labels[labelRole] == "agent" {
			agent = s
		}
	}
	if aenv := strings.Join(agent.Env, "\n"); !strings.Contains(aenv, "SANDBOX_FWD_TEST_MONGO=gateway:27017") {
		t.Errorf("agent env: %s", aenv)
	}
	if tmp := agent.HostConfig.Tmpfs["/tmp"]; !strings.Contains(tmp, "exec") || strings.Contains(tmp, "noexec") {
		t.Errorf("/tmp must allow exec (go test runs its binary there): %q", tmp)
	}

	d.Forwards = append(d.Forwards, TCPForward{Name: "redis", Port: 6379, Target: "host.docker.internal:55014"})
	run()
	if gw := gateways(f); len(gw) != 2 {
		t.Fatalf("changed forwards: gateway created %d times, want 2", len(gw))
	}
	left := 0
	for _, c := range f.containers {
		if c.labels[labelRole] == "gateway" {
			left++
		}
	}
	if left != 1 {
		t.Fatalf("%d gateways left, want only the new one", left)
	}
}

func TestDockerSandboxForwardErrors(t *testing.T) {
	f := newFakeDaemon(t)
	for name, fw := range map[string][]TCPForward{
		"gateway port": {{Name: "a", Port: 3128, Target: "h:1"}},
		"bad name":     {{Name: "A B", Port: 1, Target: "h:1"}},
		"twice":        {{Name: "a", Port: 1, Target: "h:1"}, {Name: "a", Port: 2, Target: "h:1"}},
	} {
		d := fakeSandbox(f, "/src/repo")
		d.GatewayImage = DefaultGatewayImage
		d.Sandbox.Network = Network{Mode: NetAllow, Allow: AnthropicHosts}
		d.Forwards = fw
		if err := d.Up(context.Background()); !errors.Is(err, ErrSandbox) {
			t.Errorf("%s: err %v, want ErrSandbox", name, err)
		}
	}
}
