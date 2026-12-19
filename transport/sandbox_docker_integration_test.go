//go:build integration

package transport

import (
	"bytes"
	"context"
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

// These tests assert what a sandbox prevents, on a real Docker daemon. The
// "agent" is sh in a curl image, so no claude binary or key is needed.

const testImage = "curlimages/curl:8.11.1"

func engineOrSkip(t *testing.T) Engine {
	t.Helper()
	e := Engine{}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := e.Ping(ctx); err != nil {
		t.Skipf("docker engine not reachable: %v", err)
	}
	if ok, _ := e.ImageExists(ctx, DefaultGatewayImage); !ok {
		out, err := exec.Command("docker", "build", "-q", "-f", "../gateway/Dockerfile", "-t", DefaultGatewayImage, "..").CombinedOutput()
		if err != nil {
			t.Fatalf("build gateway image: %v\n%s", err, out)
		}
	}
	return e
}

func testSandbox(t *testing.T, ws string) DockerSandbox {
	t.Helper()
	name := NameFor("cagtest", t.Name())
	d := DockerSandbox{
		Sandbox:      Sandbox{Name: name, Image: testImage, Binary: "sh", Workspace: Workspace{HostPath: ws}},
		Engine:       engineOrSkip(t),
		GatewayImage: DefaultGatewayImage,
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = d.Down(ctx)
	})
	return d
}

// run executes script in the sandbox and returns stdout, stderr, exit code.
func run(t *testing.T, d DockerSandbox, script string) (string, string, int) {
	t.Helper()
	var out, errb bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	p, err := Start(ctx, d, []string{"-c", script}, CommandOpts{}, Stdio{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errb})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	code := 0
	if err := p.Wait(); err != nil {
		ee, ok := err.(*ContainerExitError)
		if !ok {
			t.Fatalf("wait: %v", err)
		}
		code = ee.Code
	}
	return out.String(), errb.String(), code
}

func realDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestIntegrationSandboxFilesystem(t *testing.T) {
	ws, ref, secret := realDir(t), realDir(t), realDir(t)
	_ = os.WriteFile(filepath.Join(ws, "in-workspace.txt"), []byte("ws-ok"), 0o644)
	_ = os.WriteFile(filepath.Join(ref, "rfc.md"), []byte("ref-ok"), 0o644)
	_ = os.WriteFile(filepath.Join(secret, "id_rsa"), []byte("SECRET"), 0o644)

	d := testSandbox(t, ws)
	d.Sandbox.Mounts = []Mount{{HostPath: ref}}
	script := fmt.Sprintf(`
cat %[1]s/in-workspace.txt; echo
cat %[2]s/rfc.md; echo
test -e %[3]s/id_rsa && echo SAW-SECRET
echo x > %[2]s/write.txt 2>/dev/null && echo WROTE-RO
echo x > /etc/x 2>/dev/null && echo WROTE-ROOT
echo ok > %[1]s/from-agent.txt && echo WROTE-WS
echo uid=$(id -u)
echo home=$HOME
echo x > $HOME/h && echo HOME-WRITABLE
`, ws, ref, secret)
	out, errOut, code := run(t, d, script)
	if code != 0 {
		t.Fatalf("exit %d\nstdout:%s\nstderr:%s", code, out, errOut)
	}
	for _, want := range []string{"ws-ok", "ref-ok", "WROTE-WS", "uid=1000", "home=/home/agent", "HOME-WRITABLE"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for _, bad := range []string{"SAW-SECRET", "WROTE-RO", "WROTE-ROOT"} {
		if strings.Contains(out, bad) {
			t.Errorf("isolation broken: %q in:\n%s", bad, out)
		}
	}
	if b, err := os.ReadFile(filepath.Join(ws, "from-agent.txt")); err != nil || string(b) != "ok\n" {
		t.Errorf("workspace write did not reach the host: %q %v", b, err)
	}
}

func TestIntegrationSandboxNoNetwork(t *testing.T) {
	d := testSandbox(t, realDir(t))
	out, _, _ := run(t, d, `curl -sS -m 5 -o /dev/null https://example.com && echo REACHED`)
	if strings.Contains(out, "REACHED") {
		t.Fatal("NetNone sandbox reached the internet")
	}
}

func TestIntegrationSandboxAllowList(t *testing.T) {
	d := testSandbox(t, realDir(t))
	d.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"example.com:443"}}
	out, errOut, _ := run(t, d, `
curl -sS -m 15 -o /dev/null -w 'allowed=%{http_code}\n' https://example.com
curl -sS -m 15 -o /dev/null https://www.google.com 2>&1 && echo DENIED-HOST-REACHED
curl -sS -m 5 --noproxy '*' -o /dev/null https://example.com 2>&1 && echo BYPASS-REACHED
true`)
	if !strings.Contains(out, "allowed=200") {
		t.Errorf("allow-listed host not reachable:\n%s\n%s", out, errOut)
	}
	if strings.Contains(out, "DENIED-HOST-REACHED") || strings.Contains(out, "BYPASS-REACHED") {
		t.Errorf("egress outside the allow-list:\n%s", out)
	}
}

func TestIntegrationSandboxRouteInjectsSecret(t *testing.T) {
	const real = "real-key-never-in-sandbox"
	var mu sync.Mutex
	var gotKey string
	l, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotKey = r.Header.Get("X-Api-Key")
		mu.Unlock()
		_, _ = io.WriteString(w, "upstream-saw-request")
	})}
	go func() { _ = srv.Serve(l) }()
	defer srv.Close()
	port := l.Addr().(*net.TCPAddr).Port

	d := testSandbox(t, realDir(t))
	d.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"example.com:443"}}
	d.Routes = []GatewayRoute{{Name: "echo", Upstream: fmt.Sprintf("http://host.docker.internal:%d", port), Header: "x-api-key", Value: real}}
	out, errOut, _ := run(t, d, `
curl -sS -m 15 -H 'x-api-key: fake' `+GatewayURL("echo")+`/v1/x; echo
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
}

func TestIntegrationSandboxStdinAndStop(t *testing.T) {
	d := testSandbox(t, realDir(t))
	ctx := context.Background()

	// Stdin pipe round trip.
	p, err := Start(ctx, d, []string{"-c", "cat"}, CommandOpts{}, Stdio{})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(p.Stdin(), "hello-through-attach")
	_ = p.Stdin().Close()
	got, _ := io.ReadAll(p.Stdout())
	if err := p.Wait(); err != nil || string(got) != "hello-through-attach" {
		t.Fatalf("stdin round trip: %q %v", got, err)
	}

	// Stop ends a long run and its container is gone afterwards.
	p, err = Start(ctx, d, []string{"-c", "trap '' TERM; sleep 300"}, CommandOpts{RunID: "stoptest"}, Stdio{Stdin: strings.NewReader(""), Stdout: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = p.Wait(); close(done) }()
	time.Sleep(time.Second)
	start := time.Now()
	p.Stop(2*time.Second, done)
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("Stop did not end the container")
	}
	if time.Since(start) > 15*time.Second {
		t.Errorf("Stop took %s", time.Since(start))
	}
	ids, err := d.Engine.ListContainers(ctx, map[string]string{labelRun: "stoptest"})
	if err != nil || len(ids) != 0 {
		t.Fatalf("container left after Stop: %v %v", ids, err)
	}
}

func TestIntegrationSandboxClone(t *testing.T) {
	ws := realDir(t)
	for _, c := range [][]string{{"init", "-q"}, {"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init"}} {
		if out, err := exec.Command("git", append([]string{"-C", ws}, c...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", c, err, out)
		}
	}
	_ = os.WriteFile(filepath.Join(ws, "f.txt"), []byte("x"), 0o644)
	if out, err := exec.Command("sh", "-c", "cd "+ws+" && git add f.txt && git -c user.email=t@t -c user.name=t commit -qm f").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	d := testSandbox(t, ws)
	d.Sandbox.Image = "alpine/git:2.47.2"
	d.Sandbox.Workspace.Mode = WorkspaceClone
	out, errOut, code := run(t, d, `echo pwd=$(pwd); cat f.txt; echo; echo y > g.txt && echo WROTE-CLONE`)
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out, errOut)
	}
	for _, want := range []string{"pwd=" + d.Sandbox.WorkDir(), "x", "WROTE-CLONE"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if _, err := os.Stat(filepath.Join(ws, "g.txt")); err == nil {
		t.Error("clone-mode write reached the host checkout")
	}
}
