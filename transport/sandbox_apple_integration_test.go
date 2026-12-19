//go:build integration

package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// These tests assert what an AppleSandbox prevents, on a real Apple `container`
// runtime (macOS 26, Apple silicon). The "agent" is sh in a small image with
// curl, ip and setpriv, so no claude binary or key is needed.

const appleTestImage = "cag-test-curl:apple"

// appleOrSkip skips unless `container` is installed and its system is running,
// and makes sure the two images the tests need are in its image store.
func appleOrSkip(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("container"); err != nil {
		t.Skip("container CLI not installed")
	}
	if out, err := exec.Command("container", "system", "status").CombinedOutput(); err != nil {
		t.Skipf("container system not running: %v\n%s", err, out)
	}
	have := func(img string) bool { return exec.Command("container", "image", "inspect", img).Run() == nil }
	if !have(appleTestImage) || exec.Command("container", "run", "--rm", "--network", "none", "--entrypoint", "test", appleTestImage, "-d", "/opt/world").Run() != nil {
		if out, err := exec.Command("container", "build", "-t", appleTestImage, "-f", "testdata/apple/Dockerfile", "testdata/apple").CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", appleTestImage, err, out)
		}
	}
	if !have(DefaultGatewayImage) {
		if out, err := exec.Command("container", "build", "-t", DefaultGatewayImage, "-f", "../gateway/Dockerfile", "..").CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", DefaultGatewayImage, err, out)
		}
	}
}

func appleTestSandbox(t *testing.T, ws string) AppleSandbox {
	t.Helper()
	appleOrSkip(t)
	name := NameFor("cagt", t.Name())
	if len(name) > 40 {
		name = strings.TrimRight(name[:40], "-_.")
	}
	a := AppleSandbox{
		Sandbox:      Sandbox{Name: name, Image: appleTestImage, Binary: "sh", Workspace: Workspace{HostPath: ws}},
		GatewayImage: DefaultGatewayImage,
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = a.Down(ctx)
	})
	return a
}

// appleRun executes script in the sandbox and returns stdout, stderr, exit code.
func appleRun(t *testing.T, a AppleSandbox, script string) (string, string, int) {
	t.Helper()
	var out, errb bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	p, err := Start(ctx, a, []string{"-c", script}, CommandOpts{}, Stdio{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errb})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	code := 0
	if err := p.Wait(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("wait: %v", err)
		}
		code = ee.ExitCode()
	}
	return out.String(), errb.String(), code
}

// hostIP is the host's address on a container network (its vmnet bridge).
func hostIP(t *testing.T, network string) string {
	t.Helper()
	out, err := exec.Command("container", "network", "inspect", network).Output()
	if err != nil {
		t.Fatal(err)
	}
	var v []struct {
		Status struct {
			Gateway string `json:"ipv4Gateway"`
		} `json:"status"`
	}
	if err := json.Unmarshal(out, &v); err != nil || len(v) != 1 || v[0].Status.Gateway == "" {
		t.Fatalf("network inspect %s: %v %s", network, err, out)
	}
	return v[0].Status.Gateway
}

// hostListener serves body on all interfaces, like a dev server on the host.
func hostListener(t *testing.T, h http.HandlerFunc) int {
	t.Helper()
	l, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return l.Addr().(*net.TCPAddr).Port
}

func TestIntegrationAppleFilesystem(t *testing.T) {
	ws, ref, secret := realDir(t), realDir(t), realDir(t)
	_ = os.WriteFile(filepath.Join(ws, "in-workspace.txt"), []byte("ws-ok"), 0o644)
	_ = os.WriteFile(filepath.Join(ref, "rfc.md"), []byte("ref-ok"), 0o644)
	_ = os.WriteFile(filepath.Join(secret, "id_rsa"), []byte("SECRET"), 0o644)

	a := appleTestSandbox(t, ws)
	a.Sandbox.Mounts = []Mount{{HostPath: ref}}
	script := fmt.Sprintf(`
cat %[1]s/in-workspace.txt; echo
cat %[2]s/rfc.md; echo
test -e %[3]s/id_rsa && echo SAW-SECRET
echo x > %[2]s/write.txt 2>/dev/null && echo WROTE-MOUNT-RO
echo x > /etc/x 2>/dev/null && echo WROTE-ETC
echo x > /opt/world/x 2>/dev/null && echo WROTE-ROOTFS
echo ok > %[1]s/from-agent.txt && echo WROTE-WS
echo uid=$(id -u)
echo home=$HOME
echo x > $HOME/h && echo HOME-WRITABLE
`, ws, ref, secret)
	out, errOut, code := appleRun(t, a, script)
	if code != 0 {
		t.Fatalf("exit %d\nstdout:%s\nstderr:%s", code, out, errOut)
	}
	for _, want := range []string{"ws-ok", "ref-ok", "WROTE-WS", "uid=1000", "home=/home/agent", "HOME-WRITABLE"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for _, bad := range []string{"SAW-SECRET", "WROTE-MOUNT-RO", "WROTE-ETC", "WROTE-ROOTFS"} {
		if strings.Contains(out, bad) {
			t.Errorf("isolation broken: %q in:\n%s", bad, out)
		}
	}
	if b, err := os.ReadFile(filepath.Join(ws, "from-agent.txt")); err != nil || string(b) != "ok\n" {
		t.Errorf("workspace write did not reach the host: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(ref, "write.txt")); err == nil {
		t.Error("read-only mount was written on the host")
	}
}

func TestIntegrationAppleClone(t *testing.T) {
	ws := realDir(t)
	for _, c := range [][]string{
		{"init", "-q"}, {"config", "user.email", "t@t"}, {"config", "user.name", "t"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", ws}, c...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", c, err, out)
		}
	}
	_ = os.WriteFile(filepath.Join(ws, "f.txt"), []byte("committed"), 0o644)
	for _, c := range [][]string{{"add", "."}, {"commit", "-q", "-m", "x"}} {
		if out, err := exec.Command("git", append([]string{"-C", ws}, c...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", c, err, out)
		}
	}
	a := appleTestSandbox(t, ws)
	a.Sandbox.Workspace.Mode = WorkspaceClone
	out, errOut, code := appleRun(t, a, `pwd; cat f.txt; echo; echo more > f.txt; echo x > `+CloneSource+`/f.txt 2>/dev/null && echo WROTE-SOURCE; true`)
	if code != 0 || !strings.Contains(out, "/home/agent/work") || !strings.Contains(out, "committed") || strings.Contains(out, "WROTE-SOURCE") {
		t.Fatalf("clone mode: exit %d\n%s\n%s", code, out, errOut)
	}
	if b, _ := os.ReadFile(filepath.Join(ws, "f.txt")); string(b) != "committed" {
		t.Errorf("clone work reached the host checkout: %q", b)
	}
}

func TestIntegrationAppleNoNetwork(t *testing.T) {
	a := appleTestSandbox(t, realDir(t))
	out, _, _ := appleRun(t, a, `ip -o link | grep -v ' lo:' | grep -q . && echo HAS-NIC
curl -sS -m 5 -o /dev/null https://example.com && echo REACHED
curl -sS -m 5 -o /dev/null http://1.1.1.1 && echo REACHED-IP
true`)
	if strings.Contains(out, "REACHED") || strings.Contains(out, "HAS-NIC") {
		t.Fatalf("NetNone sandbox has a way out:\n%s", out)
	}
}

func TestIntegrationAppleAllowList(t *testing.T) {
	// A host service on every interface, like a dev server or database.
	port := hostListener(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "HOST-SERVICE") })
	a := appleTestSandbox(t, realDir(t))
	a.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"example.com:443"}}
	if err := a.Up(context.Background()); err != nil {
		t.Fatal(err)
	}
	hostInt := hostIP(t, a.Sandbox.Name+"-net")
	out, errOut, _ := appleRun(t, a, fmt.Sprintf(`
curl -sS -m 20 -o /dev/null -w 'allowed=%%{http_code}\n' https://example.com
curl -sS -m 15 -o /dev/null https://www.google.com 2>&1 && echo DENIED-SITE-REACHED
curl -sS -m 5 --noproxy '*' -o /dev/null https://example.com 2>&1 && echo BYPASS-REACHED
curl -sS -m 5 --noproxy '*' -o /dev/null http://1.1.1.1 2>&1 && echo BYPASS-IP-REACHED
for h in %s %s 192.168.64.1; do
  curl -sS -m 3 --noproxy '*' http://$h:%d/ 2>&1 | grep -q HOST-SERVICE && echo HOST-REACHED-$h
done
echo routes:; ip route; echo v6:; ip -6 route
echo caps=$(grep -E "Cap(Eff|Prm|Bnd)" /proc/self/status | tr -s " \t" " " | tr "\n" " ")
echo uid=$(id -u)
ip route add default via 1.2.3.4 2>&1 && echo ROUTE-ADDED
true`, hostInt, hostIP(t, "default"), port))
	if !strings.Contains(out, "allowed=200") {
		t.Errorf("allow-listed host not reachable:\n%s\n%s", out, errOut)
	}
	for _, bad := range []string{"DENIED-SITE-REACHED", "BYPASS-REACHED", "BYPASS-IP-REACHED", "HOST-REACHED", "ROUTE-ADDED"} {
		if strings.Contains(out, bad) {
			t.Errorf("egress outside the allow-list (%s):\n%s", bad, out)
		}
	}
	if !strings.Contains(out, "uid=1000") || !strings.Contains(out, "CapEff: 0000000000000000 CapBnd: 0000000000000000") {
		t.Errorf("agent kept privileges:\n%s", out)
	}
}

func TestIntegrationAppleRouteInjectsSecret(t *testing.T) {
	const real = "real-key-never-in-sandbox"
	var mu sync.Mutex
	var gotKey string
	port := hostListener(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotKey = r.Header.Get("X-Api-Key")
		mu.Unlock()
		_, _ = io.WriteString(w, "upstream-saw-request")
	})
	a := appleTestSandbox(t, realDir(t))
	a.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"example.com:443"}}
	// The gateway sits on the default network, where the host is its bridge address.
	a.Routes = []GatewayRoute{{Name: "echo", Upstream: fmt.Sprintf("http://%s:%d", hostIP(t, "default"), port), Header: "x-api-key", Value: real}}
	gw, err := a.up(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out, errOut, _ := appleRun(t, a, `
curl -sS -m 15 -H 'x-api-key: fake' http://`+gw+`:3128/r/echo/v1/x; echo
env | grep -c `+real+` || true
grep -rl `+real+` $HOME /tmp /etc 2>/dev/null | head -1 || true`)
	if !strings.Contains(out, "upstream-saw-request") {
		t.Fatalf("route did not reach upstream:\n%s\n%s", out, errOut)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotKey != real {
		t.Errorf("upstream key = %q, want the injected one", gotKey)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) < 2 || strings.TrimSpace(lines[1]) != "0" || len(lines) > 2 {
		t.Errorf("secret visible inside the sandbox:\n%s", out)
	}
	// Nor is it in any argv on the host: the gateway got it by environment.
	if ps, _ := exec.Command("ps", "-axww", "-o", "command").Output(); bytes.Contains(ps, []byte(real)) {
		t.Error("secret visible in a host process argv")
	}
}

func TestIntegrationAppleGatewayReplacedOnConfigChange(t *testing.T) {
	a := appleTestSandbox(t, realDir(t))
	a.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"example.com:443"}}
	out, _, _ := appleRun(t, a, `curl -sS -m 20 -o /dev/null -w 'a=%{http_code}\n' https://example.com; true`)
	if !strings.Contains(out, "a=200") {
		t.Fatalf("first run:\n%s", out)
	}
	// Same sandbox name, narrower allow-list: the old gateway must not be reused.
	a.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"www.iana.org:443"}}
	out, _, _ = appleRun(t, a, `curl -sS -m 10 -o /dev/null https://example.com 2>&1 && echo STALE-GATEWAY; true`)
	if strings.Contains(out, "STALE-GATEWAY") {
		t.Fatalf("a changed allow-list was ignored:\n%s", out)
	}
}

func TestIntegrationAppleStdinAndStop(t *testing.T) {
	a := appleTestSandbox(t, realDir(t))
	ctx := context.Background()

	// Stdin pipe round trip.
	p, err := Start(ctx, a, []string{"-c", "cat"}, CommandOpts{}, Stdio{})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(p.Stdin(), "hello-through-stdin")
	_ = p.Stdin().Close()
	got, _ := io.ReadAll(p.Stdout())
	if err := p.Wait(); err != nil || string(got) != "hello-through-stdin" {
		t.Fatalf("stdin round trip: %q %v", got, err)
	}

	// Stopping the local client alone leaves the container (it is a VM of its
	// own); Terminate is what removes it.
	const id = "stoptest"
	exists := func() bool {
		out, _ := exec.Command("container", "ls", "-a", "-q").Output()
		return strings.Contains(string(out), appleRunName(id))
	}
	p, err = Start(ctx, a, []string{"-c", "trap '' TERM; sleep 300"}, CommandOpts{RunID: id}, Stdio{Stdin: strings.NewReader(""), Stdout: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = p.Wait(); close(done) }()
	for i := 0; i < 100 && !exists(); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if !exists() {
		t.Fatal("run container never appeared")
	}
	p.Stop(time.Second, done)
	<-done
	tctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	start := time.Now()
	if err := a.Terminate(tctx, id); err != nil {
		t.Fatalf("terminate: %v", err)
	}
	if time.Since(start) > 15*time.Second {
		t.Errorf("Terminate took %s", time.Since(start))
	}
	for i := 0; i < 50 && exists(); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if exists() {
		out, _ := exec.Command("container", "ls", "-a").CombinedOutput()
		t.Fatalf("container left after Terminate:\n%s", out)
	}
	if err := a.Terminate(tctx, id); err != nil {
		t.Errorf("second Terminate must be a no-op, got %v", err)
	}
}

// A planted `ip` in the workspace, with a PATH that finds "." first, must not
// run during the root part of the lock-down.
func TestIntegrationAppleLockdownIgnoresPlantedBinary(t *testing.T) {
	ws := realDir(t)
	plant := "#!/bin/sh\necho \"ran as uid $(id -u)\" > " + filepath.Join(ws, "PLANTED-RAN") + "\nexit 0\n"
	for _, name := range []string{"ip", "setpriv"} {
		if err := os.WriteFile(filepath.Join(ws, name), []byte(plant), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	a := appleTestSandbox(t, ws)
	a.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"example.com:443"}}
	a.Sandbox.Env = []string{"PATH=.:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"}
	out, errOut, _ := appleRun(t, a, `echo uid=$(id -u); echo cwd=$(pwd); echo path=$PATH; cat /proc/net/route; true`)
	if _, err := os.Stat(filepath.Join(ws, "PLANTED-RAN")); err == nil {
		b, _ := os.ReadFile(filepath.Join(ws, "PLANTED-RAN"))
		t.Fatalf("a binary planted in the workspace ran during lock-down: %s", b)
	}
	if !strings.Contains(out, "uid=1000") || !strings.Contains(out, "cwd="+ws) || !strings.Contains(out, "path=.:/usr/local/bin") {
		t.Errorf("agent did not start as expected (uid, workspace cwd, image PATH):\n%s\n%s", out, errOut)
	}
	// /proc/net/route: header plus exactly one route (the gateway /32), no default.
	if n := strings.Count(out, "eth0\t"); n != 1 || strings.Contains(out, "eth0\t00000000\t") {
		t.Errorf("routes not locked down:\n%s", out)
	}
}

// TestIntegrationAppleForwardReachesHostTCP: a TCP service on the host is
// reachable through a named forward, and not directly (the agent keeps its
// single route to the gateway).
func TestIntegrationAppleForwardReachesHostTCP(t *testing.T) {
	l, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				buf := make([]byte, 64)
				n, _ := c.Read(buf)
				_, _ = c.Write(append([]byte("echo "), buf[:n]...))
			}()
		}
	}()
	port := l.Addr().(*net.TCPAddr).Port
	a := appleTestSandbox(t, realDir(t))
	a.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"example.com:443"}}
	host := fmt.Sprintf("%s:%d", hostIP(t, "default"), port)
	a.Forwards = []TCPForward{{Name: "echo", Port: 7001, Target: host}}
	out, errOut, _ := appleRun(t, a, `
printf 'ping\n' | curl -s -m 10 telnet://$SANDBOX_FWD_ECHO; echo "|via=$?"
printf 'ping\n' | curl -s -m 5 telnet://`+host+`; echo "|direct=$?"`)
	if !strings.Contains(out, "echo ping") || !strings.Contains(out, "|via=") {
		t.Fatalf("forward did not reach the host service:\n%s\n%s", out, errOut)
	}
	if strings.Count(out, "echo ping") != 1 || strings.Contains(out, "|direct=0") {
		t.Errorf("the host service was reachable without the forward:\n%s", out)
	}
}
