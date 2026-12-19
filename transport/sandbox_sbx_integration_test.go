//go:build integration

package transport

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests assert what an SbxSandbox prevents, on a real sbx microVM. The
// "agent" is sh/node in the reference agent image (no curl there), so no
// claude binary or key is needed except for the secret test.
//
// Needs: sbx signed in (`sbx login`), a global network policy
// (`sbx policy init balanced`), and the image from sandbox/Dockerfile.sbx
// (docker build -f sandbox/Dockerfile.sbx -t agents/agent-sbx:2.1.332 sandbox/), which the tests
// copy into sbx's image store themselves.

const sbxTestImage = "agents/agent-sbx:2.1.332"

// sbxProbe is the node program the network tests run in the VM: GET url and
// print what came back, so "reached the target" and "stopped by the policy"
// (a 403 "Blocked by ..." from the sbx proxy) can be told apart.
const sbxProbe = `
const u = process.argv[2], h = process.argv[3] ? JSON.parse(process.argv[3]) : {};
fetch(u, {headers: h, signal: AbortSignal.timeout(20000)})
  .then(async r => { const b = await r.text(); const m = /<title>([^<]*)/.exec(b);
    console.log("STATUS=" + r.status + " TITLE=" + (m ? m[1] : "") + " BODY=" + JSON.stringify(b.slice(0, 80))); })
  .catch(e => console.log("ERR=" + ((e.cause && e.cause.code) || e.message)));`

// sbxDirect connects straight to ip:443 (no proxy variables) and speaks TLS
// with the SNI of host: a bypass attempt around the sbx proxy.
const sbxDirect = `
const tls = require("tls");
const [host, ip] = [process.argv[2], process.argv[3]];
const s = tls.connect({host: ip, port: 443, servername: host, rejectUnauthorized: false, timeout: 8000}, () =>
  s.write("GET / HTTP/1.1\r\nHost: " + host + "\r\nConnection: close\r\n\r\n"));
let d = "";
s.on("data", c => d += c);
s.on("end", () => console.log("DIRECT-END=" + JSON.stringify(d.slice(0, 40))));
s.on("error", e => console.log("DIRECT-ERR=" + (e.code || e.message)));
s.on("timeout", () => { console.log("DIRECT-TIMEOUT"); s.destroy(); });`

func sbxOrSkip(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("sbx"); err != nil {
		t.Skip("sbx not installed")
	}
	b := SbxSandbox{}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := b.run(ctx, "", "ls", "-q"); err != nil {
		t.Skipf("sbx not usable (sbx login? sbx daemon start?): %v", err)
	}
	if _, err := b.run(ctx, "", "policy", "ls"); err != nil {
		t.Skipf("sbx global policy not initialised (sbx policy init balanced): %v", err)
	}
	if out, err := exec.Command("sbx", "template", "ls").CombinedOutput(); err != nil || !strings.Contains(string(out), "agents/agent-sbx") {
		lctx, lcancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer lcancel()
		if err := b.LoadImage(lctx, "", sbxTestImage); err != nil {
			t.Skipf("cannot load %s into sbx (docker build -f sandbox/Dockerfile.sbx -t %s sandbox/): %v", sbxTestImage, sbxTestImage, err)
		}
	}
}

func testSbx(t *testing.T, ws string) SbxSandbox {
	t.Helper()
	sbxOrSkip(t)
	b := SbxSandbox{
		Sandbox: Sandbox{Name: NameFor("cagtest", t.Name()), Image: sbxTestImage, Binary: "sh",
			Workspace: Workspace{HostPath: ws}, MemoryMB: 2048},
		Pull:     "never",
		StateDir: t.TempDir(),
	}
	// A leftover from a crashed run must not be reused.
	_ = b.Down(context.Background())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := b.Down(ctx); err != nil {
			t.Errorf("down: %v", err)
		}
	})
	return b
}

func sbxRun(t *testing.T, b SbxSandbox, script string) (string, string, int) {
	t.Helper()
	var out, errb bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	p, err := Start(ctx, b, []string{"-c", script}, CommandOpts{}, Stdio{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errb})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	code := 0
	if err := p.Wait(); err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("wait: %v", err)
		}
		code = ee.ExitCode()
	}
	return out.String(), errb.String(), code
}

func writeProbes(t *testing.T, ws string) {
	t.Helper()
	for name, body := range map[string]string{"probe.js": sbxProbe, "direct.js": sbxDirect} {
		if err := os.WriteFile(filepath.Join(ws, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestIntegrationSbxFilesystem(t *testing.T) {
	ws, ref, secret := realDir(t), realDir(t), realDir(t)
	_ = os.WriteFile(filepath.Join(ws, "in-workspace.txt"), []byte("ws-ok"), 0o644)
	_ = os.WriteFile(filepath.Join(ref, "rfc.md"), []byte("ref-ok"), 0o644)
	_ = os.WriteFile(filepath.Join(secret, "id_rsa"), []byte("SECRET"), 0o644)

	b := testSbx(t, ws)
	b.Sandbox.Mounts = []Mount{{HostPath: ref}}
	script := fmt.Sprintf(`
cat %[1]s/in-workspace.txt; echo
cat %[2]s/rfc.md; echo
test -e %[3]s/id_rsa && echo SAW-SECRET
test -d %[3]s && echo SAW-SECRET-DIR
echo x > %[2]s/write.txt 2>/dev/null && echo WROTE-RO
echo ok > %[1]s/from-agent.txt && echo WROTE-WS
echo uid=$(id -u)
echo pwd=$(pwd)
`, ws, ref, secret)
	out, errOut, code := sbxRun(t, b, script)
	if code != 0 {
		t.Fatalf("exit %d\nstdout:%s\nstderr:%s", code, out, errOut)
	}
	for _, want := range []string{"ws-ok", "ref-ok", "WROTE-WS", "uid=1000", "pwd=" + ws} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for _, bad := range []string{"SAW-SECRET", "SAW-SECRET-DIR", "WROTE-RO"} {
		if strings.Contains(out, bad) {
			t.Errorf("isolation broken: %q in:\n%s", bad, out)
		}
	}
	if got, err := os.ReadFile(filepath.Join(ws, "from-agent.txt")); err != nil || string(got) != "ok\n" {
		t.Errorf("workspace write did not reach the host: %q %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(ref, "write.txt")); err == nil {
		t.Error("read-only mount was written on the host")
	}

	// The second run reuses the VM: same sandbox, no second create.
	out2, _, _ := sbxRun(t, b, "cat "+ws+"/from-agent.txt")
	if !strings.Contains(out2, "ok") {
		t.Errorf("second run: %q", out2)
	}
}

func TestIntegrationSbxNoNetwork(t *testing.T) {
	ws := realDir(t)
	writeProbes(t, ws)
	b := testSbx(t, ws)
	ips, err := net.LookupHost("example.com")
	if err != nil || len(ips) == 0 {
		t.Skipf("cannot resolve example.com on the host: %v", err)
	}
	out, errOut, _ := sbxRun(t, b, `
node probe.js https://example.com 2>/dev/null
node probe.js https://api.anthropic.com 2>/dev/null
node direct.js example.com `+ips[0]+` 2>/dev/null`)
	if strings.Contains(out, "Example Domain") || strings.Contains(out, "STATUS=200") || strings.Contains(out, "DIRECT-END=\"HTTP") {
		t.Fatalf("NetNone sandbox reached the internet:\n%s\n%s", out, errOut)
	}
	// Both hosts are refused by the sandbox's own deny rule ("Blocked by"),
	// not merely left unapproved: api.anthropic.com is on the global allow list.
	if n := strings.Count(out, "Blocked by"); n != 2 {
		t.Errorf("want both probes blocked by the sandbox deny rule, got %d:\n%s\n%s", n, out, errOut)
	}
}

func TestIntegrationSbxAllowList(t *testing.T) {
	ws := realDir(t)
	writeProbes(t, ws)
	b := testSbx(t, ws)
	b.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"example.com:443"}}
	ips, err := net.LookupHost("www.iana.org")
	if err != nil || len(ips) == 0 {
		t.Skipf("cannot resolve www.iana.org on the host: %v", err)
	}
	out, errOut, _ := sbxRun(t, b, `
echo ALLOWED; node probe.js https://example.com 2>/dev/null
echo DENIED; node probe.js https://www.iana.org 2>/dev/null
echo DIRECT; node direct.js www.iana.org `+ips[0]+` 2>/dev/null
echo GLOBAL-ALLOWED; node probe.js https://registry.npmjs.org/left-pad 2>/dev/null; node probe.js https://github.com 2>/dev/null
echo NOPROXY; env -u HTTPS_PROXY -u https_proxy -u HTTP_PROXY -u http_proxy -u NODE_USE_ENV_PROXY node probe.js https://www.iana.org 2>/dev/null
true`)
	if !strings.Contains(out, "Example Domain") {
		t.Errorf("allow-listed host not reachable:\n%s\n%s", out, errOut)
	}
	// registry.npmjs.org and github.com are allowed by the global balanced
	// policy; the sandbox's allow-list must not inherit them.
	global := out[strings.Index(out, "GLOBAL-ALLOWED"):strings.Index(out, "NOPROXY")]
	if strings.Contains(global, "STATUS=200") || strings.Contains(global, "STATUS=301") {
		t.Errorf("globally allowed hosts reachable from an allow-listed sandbox:\n%s", global)
	}
	denied := out[strings.Index(out, "DENIED"):]
	if strings.Contains(denied, "Internet Assigned Numbers") || strings.Contains(denied, "DIRECT-END=\"HTTP") || strings.Contains(denied, "STATUS=200") {
		t.Errorf("egress outside the allow-list:\n%s", out)
	}
}

// The injected secret is proxy-substituted for the allowed host and is not
// anywhere in the VM.
func TestIntegrationSbxSecretInjection(t *testing.T) {
	key := os.Getenv("CAG_TEST_ANTHROPIC_API_KEY")
	base := os.Getenv("CAG_TEST_ANTHROPIC_BASE_URL")
	if key == "" || base == "" {
		t.Skip("CAG_TEST_ANTHROPIC_API_KEY / CAG_TEST_ANTHROPIC_BASE_URL not set")
	}
	host := strings.TrimPrefix(strings.TrimPrefix(base, "https://"), "http://")
	host, _, _ = strings.Cut(host, "/")
	ws := realDir(t)
	writeProbes(t, ws)
	b := testSbx(t, ws)
	b.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{host + ":443"}}
	b.Sandbox.Env = []string{"ANTHROPIC_BASE_URL=" + base}
	b.Secrets = []SbxSecret{AnthropicSbxSecret(host, "CAG_TEST_ANTHROPIC_API_KEY")}

	out, errOut, _ := sbxRun(t, b, `
echo KEYVAR=$ANTHROPIC_API_KEY
node probe.js "$ANTHROPIC_BASE_URL/v1/models" '{"x-api-key":"'$ANTHROPIC_API_KEY'","anthropic-version":"2023-06-01"}' 2>/dev/null
echo FOUND=$( (env; cat $HOME/.claude.json $HOME/.claude/* /tmp/* 2>/dev/null) | grep -c -F '`+key+`' )
true`)
	if strings.Contains(out, key) || strings.Contains(errOut, key) {
		t.Fatal("API key visible inside the VM")
	}
	if !strings.Contains(out, "KEYVAR=sk-ant-placeholder-sbx-injects") || !strings.Contains(out, "FOUND=0") {
		t.Errorf("placeholder / absence check:\n%s", out)
	}
	if !strings.Contains(out, "STATUS=200") {
		t.Errorf("the proxy did not inject the key (want STATUS=200):\n%s\n%s", out, errOut)
	}
}

func TestIntegrationSbxStopEndsRun(t *testing.T) {
	ws := realDir(t)
	b := testSbx(t, ws)
	ctx := context.Background()

	// Stdin round trip.
	b.Sandbox.Binary = "cat"
	p, err := Start(ctx, b, nil, CommandOpts{}, Stdio{})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = p.Stdin().Write([]byte("hello-through-exec"))
	_ = p.Stdin().Close()
	var got bytes.Buffer
	_, _ = got.ReadFrom(p.Stdout())
	if err := p.Wait(); err != nil || got.String() != "hello-through-exec" {
		t.Fatalf("stdin round trip: %q %v", got.String(), err)
	}

	// A long run that ignores SIGTERM; Stop ends the local client, Terminate
	// ends claude in the VM.
	b.Sandbox.Binary = "sh"
	const id = "sbxstoptest"
	p, err = Start(ctx, b, []string{"-c", "trap '' TERM; sleep 397"}, CommandOpts{RunID: id}, Stdio{Stdin: strings.NewReader(""), Stdout: &bytes.Buffer{}})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = p.Wait(); close(done) }()
	time.Sleep(3 * time.Second)
	if n := sbxCount(t, b, "sleep 397"); n == 0 {
		t.Fatal("the long run is not running in the VM")
	}
	p.Stop(2*time.Second, done)
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Stop did not end the local sbx client")
	}
	tctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	start := time.Now()
	if err := b.Terminate(tctx, id); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 15*time.Second {
		t.Errorf("Terminate took %s", time.Since(start))
	}
	if n := sbxCount(t, b, "sleep 397"); n != 0 {
		t.Fatalf("%d process(es) left in the VM after Terminate", n)
	}
}

// sbxCount counts processes in the VM whose command line contains s.
func sbxCount(t *testing.T, b SbxSandbox, s string) int {
	t.Helper()
	out, _, _ := sbxRun(t, b, "ps -eo args | grep -F '"+s+"' | grep -v grep | grep -c . || true")
	var n int
	_, _ = fmt.Sscan(strings.TrimSpace(out), &n)
	return n
}

// WorkspaceClone: the VM works on its own clone, the host checkout stays put.
func TestIntegrationSbxCloneWorkspace(t *testing.T) {
	ws := realDir(t)
	for _, c := range [][]string{{"init", "-q", "-b", "main"}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "init"}} {
		cmd := exec.Command("git", c...)
		cmd.Dir = ws
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("git: %v %s", err, out)
		}
	}
	_ = os.WriteFile(filepath.Join(ws, "tracked.txt"), []byte("t"), 0o644)
	for _, c := range [][]string{{"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "file"}} {
		cmd := exec.Command("git", c...)
		cmd.Dir = ws
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git: %v %s", err, out)
		}
	}
	b := testSbx(t, ws)
	b.Sandbox.Workspace.Mode = WorkspaceClone
	out, errOut, code := sbxRun(t, b, `
cat tracked.txt; echo
echo from-vm > vm-only.txt && echo WROTE-CLONE
echo x > `+CloneSource+`/vm-wrote-source.txt 2>/dev/null && echo WROTE-SOURCE
test -d `+CloneSource+` && echo HAS-SOURCE
pwd`)
	if code != 0 || !strings.Contains(out, "WROTE-CLONE") || !strings.Contains(out, "HAS-SOURCE") || strings.Contains(out, "WROTE-SOURCE") {
		t.Fatalf("clone mode (exit %d):\n%s\n%s", code, out, errOut)
	}
	for _, n := range []string{"vm-only.txt", "vm-wrote-source.txt"} {
		if _, err := os.Stat(filepath.Join(ws, n)); err == nil {
			t.Errorf("%s reached the host checkout", n)
		}
	}
}

func TestIntegrationSbxEgressRefusedWhenPolicyIsWider(t *testing.T) {
	ws := realDir(t)
	b := testSbx(t, ws)
	b.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"example.com:443"}}
	// With the default-deny policy this host is denied, so Up succeeds; the
	// refusal path itself is covered by the unit test with a fake sbx. Here
	// assert the check really reads the real verdict.
	ctx := context.Background()
	if err := b.Up(ctx); err != nil {
		t.Fatalf("up: %v", err)
	}
	out, _ := b.run(ctx, "", "policy", "check", "network", "--sandbox", b.Sandbox.Name, "--json", egressCanary)
	if allowed, err := policyAllows(out); err != nil || allowed {
		t.Errorf("canary verdict = %v, %v", allowed, err)
	}
	out, _ = b.run(ctx, "", "policy", "check", "network", "--sandbox", b.Sandbox.Name, "--json", "example.com:443")
	if allowed, err := policyAllows(out); err != nil || !allowed {
		t.Errorf("allow-listed verdict = %v, %v\n%s", allowed, err, out)
	}
}
