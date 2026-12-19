package transport

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeContainerScript stands in for the `container` CLI: it logs every call to
// $FAKE_STATE/calls.log (tab-separated) and keeps a little state in files, so
// Up/Down/Terminate can be driven without Apple's runtime.
const fakeContainerScript = `#!/bin/sh
S="$FAKE_STATE"
{ printf 'CALL'; for a in "$@"; do printf '\t%s' "$a"; done; printf '\n'; } >> "$S/calls.log"
case "$1" in
network)
  case "$2" in
  create)
    for a in "$@"; do n=$a; done
    [ -e "$S/fail-network" ] && { echo "Error: network boom" >&2; exit 1; }
    [ -e "$S/net-$n" ] && { echo "Error: network $n already exists" >&2; exit 1; }
    : > "$S/net-$n";;
  rm)
    [ -e "$S/fail-netrm" ] && { echo "Error: netrm boom" >&2; exit 1; }
    [ -e "$S/net-$3" ] || { echo "Error: failed to delete one or more networks" >&2; exit 1; }
    rm "$S/net-$3";;
  esac;;
inspect)
  [ -e "$S/fail-inspect" ] && { echo "Error: inspect boom" >&2; exit 1; }
  [ -e "$S/bad-inspect" ] && { echo "not json"; exit 0; }
  [ -e "$S/c-$2.json" ] || { echo "Error: container not found: $2" >&2; exit 1; }
  printf '[%s]\n' "$(cat "$S/c-$2.json")";;
image)
  [ -e "$S/no-image" ] && { echo "Error: image not found" >&2; exit 1; }
  exit 0;;
start)
  [ -e "$S/fail-start" ] && { echo "Error: start boom" >&2; exit 1; }
  sed 's/"stopped"/"running"/' "$S/c-$2.json" > "$S/t" && mv "$S/t" "$S/c-$2.json";;
stop)
  [ -e "$S/fail-stop" ] && { echo "Error: stop boom" >&2; exit 1; }
  [ -e "$S/c-$4.json" ] || { echo "Error: notFound: container with ID $4 not found" >&2; exit 1; };;
rm)
  shift
  for a in "$@"; do [ "$a" = -f ] || n=$a; done
  [ -e "$S/fail-rm" ] && { echo "Error: rm boom" >&2; exit 1; }
  [ -e "$S/c-$n.json" ] || { echo "Error: container with ID $n not found" >&2; exit 1; }
  rm "$S/c-$n.json";;
ls)
  [ -e "$S/fail-ls" ] && { echo "Error: ls boom" >&2; exit 1; }
  [ -e "$S/bad-ls" ] && { echo "not json"; exit 0; }
  printf '['; sep=
  for f in "$S"/c-*.json; do [ -e "$f" ] || continue; printf '%s' "$sep"; cat "$f"; sep=,; done
  printf ']\n';;
run)
  prev=; detached=; name=; cfg=; net=
  for a in "$@"; do
    [ "$prev" = --name ] && name=$a
    [ "$prev" = --network ] && net=$a
    [ "$prev" = --label ] && case "$a" in cag.cfg=*) cfg=${a#cag.cfg=};; esac
    [ "$a" = -d ] && detached=1
    prev=$a
  done
  if [ -n "$detached" ]; then
    [ -e "$S/fail-run" ] && { echo "Error: run boom" >&2; exit 1; }
    printf '%s' "$GATEWAY_ROUTES" > "$S/routes-env"
    printf '{"configuration":{"labels":{"cag.cfg":"%s"}},"id":"%s","status":{"state":"running","networks":[{"network":"default","ipv4Address":"10.88.1.9/24"},{"network":"%s","ipv4Address":"%s"}]}}' \
      "$cfg" "$name" "$net" "${FAKE_GW_IP:-10.88.0.7/24}" > "$S/c-$name.json"
    echo "$name"
  else
    echo "agent-out"
  fi;;
esac
`

// fakeContainer installs the fake CLI and returns a sandbox wired to it, plus
// the state directory.
func fakeContainer(t *testing.T) (AppleSandbox, string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "container")
	if err := os.WriteFile(bin, []byte(fakeContainerScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_STATE", dir)
	ws := t.TempDir()
	return AppleSandbox{
		Sandbox:      Sandbox{Name: "unit", Image: "img:1", Binary: "claude", Workspace: Workspace{HostPath: ws}},
		GatewayImage: "gw:1",
		Container:    bin,
		ready:        func(context.Context, string) error { return nil },
		probe:        func(context.Context, string, string) error { return nil },
	}, dir
}

// calls returns the logged calls, one slice of arguments each.
func calls(t *testing.T, dir string) [][]string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "calls.log"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var out [][]string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		out = append(out, strings.Split(l, "\t")[1:])
	}
	return out
}

func countCalls(t *testing.T, dir string, prefix ...string) int {
	t.Helper()
	n := 0
	for _, c := range calls(t, dir) {
		if len(c) >= len(prefix) && strings.Join(c[:len(prefix)], " ") == strings.Join(prefix, " ") {
			n++
		}
	}
	return n
}

func flag(t *testing.T, argv []string, name string) string {
	t.Helper()
	for i, a := range argv {
		if a == name && i+1 < len(argv) {
			return argv[i+1]
		}
	}
	t.Fatalf("%s missing in %v", name, argv)
	return ""
}

func has(argv []string, name string) bool {
	for _, a := range argv {
		if a == name {
			return true
		}
	}
	return false
}

func hasPair(argv []string, name, value string) bool {
	for i, a := range argv {
		if a == name && i+1 < len(argv) && argv[i+1] == value {
			return true
		}
	}
	return false
}

func normalized(t *testing.T, a AppleSandbox) Sandbox {
	t.Helper()
	s, err := a.spec()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestAppleRunArgvNone(t *testing.T) {
	a, _ := fakeContainer(t)
	ref := t.TempDir()
	a.Sandbox.Mounts = []Mount{{HostPath: ref}, {HostPath: "/data/rw", Target: "/mnt/rw", Writable: true}}
	a.Sandbox.CPUs = 1.2
	a.Sandbox.Env = []string{"PLAIN=1"}
	t.Setenv("MY_SECRET", "s3cret-value")
	a.Sandbox.Secrets = []string{"MY_SECRET", "NOT_SET_ON_HOST"}
	s := normalized(t, a)
	argv, inherit, err := a.runArgv(s, []string{"--print", "hi"}, CommandOpts{Env: []string{"EXTRA_TOKEN=tok-123"}, WorkDir: "/ignored"}, "abc123", "")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(argv, " ")
	for _, want := range []string{"--rm", "-i", "--read-only", "--init", "--network none", "--no-dns", "--cap-drop ALL",
		"--cpus 2", "-m 4096M", "--ulimit nproc=1024", "--tmpfs /tmp", "--tmpfs /home/agent", "-u 1000",
		"--name cag-abc123", "--label cag.sandbox=unit", "--label cag.run=abc123", "-e HOME=/home/agent", "-e PLAIN=1"} {
		if !strings.Contains(joined, want) {
			t.Errorf("argv lacks %q:\n%s", want, joined)
		}
	}
	ws := s.Workspace.HostPath
	for _, v := range []string{ws + ":" + ws, ref + ":" + ref + ":ro", "/data/rw:/mnt/rw"} {
		if !hasPair(argv, "-v", v) {
			t.Errorf("mount %q missing:\n%s", v, joined)
		}
	}
	// Workdir override wins for a bind workspace.
	if got := flag(t, argv, "-w"); got != "/ignored" {
		t.Errorf("workdir = %q", got)
	}
	// Image then the command, last.
	n := len(argv)
	if argv[n-4] != "claude" || argv[n-3] != "--print" || argv[n-2] != "hi" || argv[n-1] != "--strict-mcp-config" || argv[n-5] != s.Image {
		t.Errorf("tail of argv: %v", argv[n-5:])
	}
	// Secret and per-run values: by name in argv, by value in the environment.
	if strings.Contains(joined, "s3cret-value") || strings.Contains(joined, "tok-123") {
		t.Errorf("secret value in argv:\n%s", joined)
	}
	if !hasPair(argv, "-e", "MY_SECRET") || !hasPair(argv, "-e", "EXTRA_TOKEN") || !hasPair(argv, "-e", EnvRunID) || has(argv, "NOT_SET_ON_HOST") {
		t.Errorf("inherit flags wrong:\n%s", joined)
	}
	wantInherit := strings.Join([]string{"MY_SECRET=s3cret-value", "EXTRA_TOKEN=tok-123", EnvRunID + "=abc123"}, "|")
	if strings.Join(inherit, "|") != wantInherit {
		t.Errorf("inherit = %v", inherit)
	}
	if has(argv, "--entrypoint") || has(argv, "--cap-add") {
		t.Errorf("NetNone must not need an entrypoint or capabilities:\n%s", joined)
	}
}

func TestAppleRunArgvOpen(t *testing.T) {
	a, _ := fakeContainer(t)
	a.Sandbox.Network = Network{Mode: NetOpen}
	argv, _, err := a.runArgv(normalized(t, a), nil, CommandOpts{}, "r1", "")
	if err != nil {
		t.Fatal(err)
	}
	if has(argv, "--network") || has(argv, "--no-dns") {
		t.Errorf("NetOpen runs on the default network:\n%v", argv)
	}
}

func TestAppleRunArgvAllow(t *testing.T) {
	a, _ := fakeContainer(t)
	a.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"example.com:443"}}
	a.Sandbox.User = "1000:1001"
	a.Routes = []GatewayRoute{AnthropicRoute("real-key")}
	argv, _, err := a.runArgv(normalized(t, a), []string{"-p", "x"}, CommandOpts{}, "r2", "10.88.0.7")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(argv, "\n")
	if strings.Contains(joined, "real-key") {
		t.Fatal("route secret in agent argv")
	}
	for _, want := range []struct{ k, v string }{
		{"--network", "unit-net"}, {"-u", "0"}, {"--entrypoint", "sh"},
		{"-e", "HTTPS_PROXY=http://10.88.0.7:3128"}, {"-e", "NO_PROXY=10.88.0.7"},
		{"-e", "ANTHROPIC_BASE_URL=http://10.88.0.7:3128/r/anthropic"},
		{"-e", "ANTHROPIC_API_KEY=sk-ant-placeholder-gateway-injects"},
		{"--cap-add", "NET_ADMIN"}, {"--cap-add", "SETUID"}, {"--cap-add", "SETGID"}, {"--cap-add", "SETPCAP"},
	} {
		if !hasPair(argv, want.k, want.v) {
			t.Errorf("missing %s %s:\n%s", want.k, want.v, joined)
		}
	}
	if !has(argv, "--no-dns") {
		t.Error("an allow-list sandbox must not get DNS")
	}
	// After the image: -c <script> sh claude -p x; the script cuts routes to the gateway and drops to 1000:1001.
	i := indexOf(argv, "img:1")
	if i < 0 || argv[i+1] != "-c" || argv[i+3] != "sh" || argv[i+4] != argv[indexOf(argv, "-w")+1] || strings.Join(argv[i+5:], " ") != "claude -p x --strict-mcp-config" {
		t.Fatalf("entry after image: %v", argv[i:])
	}
	script := argv[i+2]
	// Nothing the agent could plant may run as root: PATH is fixed and cwd is /
	// before the first ip, and the image PATH comes back only after setpriv.
	iPath, iCd, iIP, iSetpriv, iRestore := strings.Index(script, "PATH=/usr/sbin:/usr/bin:/sbin:/bin"), strings.Index(script, "\ncd /\n"),
		strings.Index(script, "ip route flush"), strings.Index(script, "exec setpriv"), strings.Index(script, "PATH=$2")
	if !(0 < iPath && iPath < iCd && iCd < iIP && iIP < iSetpriv && iSetpriv < iRestore) {
		t.Errorf("lock-down script order wrong (PATH %d, cd %d, ip %d, setpriv %d, restore %d):\n%s", iPath, iCd, iIP, iSetpriv, iRestore, script)
	}
	for _, want := range []string{"ip route flush dev eth0", "ip route add 10.88.0.7/32 dev eth0", "--reuid=1000 --regid=1001", "--no-new-privs", "--bounding-set=-all", "set -e"} {
		if !strings.Contains(script, want) {
			t.Errorf("lock-down script lacks %q:\n%s", want, script)
		}
	}
}

func indexOf(s []string, v string) int {
	for i, x := range s {
		if x == v {
			return i
		}
	}
	return -1
}

func TestAppleRunArgvClone(t *testing.T) {
	for _, allow := range []bool{false, true} {
		a, _ := fakeContainer(t)
		a.Sandbox.Workspace.Mode = WorkspaceClone
		if allow {
			a.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"example.com"}}
		}
		s := normalized(t, a)
		argv, _, err := a.runArgv(s, []string{"-p", "x"}, CommandOpts{WorkDir: "/ignored"}, "r3", "10.88.0.7")
		if err != nil {
			t.Fatal(err)
		}
		if !hasPair(argv, "-v", s.Workspace.HostPath+":"+CloneSource+":ro") {
			t.Errorf("clone source must be read-only at %s:\n%v", CloneSource, argv)
		}
		if got := flag(t, argv, "-w"); got != agentHome {
			t.Errorf("allow=%v: clone runs from %q", allow, got)
		}
		tail := strings.Join(argv[indexOf(argv, "img:1")+1:], "\x00")
		if !strings.Contains(tail, "git clone") || !strings.HasSuffix(tail, strings.Join([]string{CloneSource, "/home/agent/work", "claude", "-p", "x", "--strict-mcp-config"}, "\x00")) {
			t.Errorf("allow=%v: clone command: %q", allow, tail)
		}
	}
}

func TestAppleRunArgvErrors(t *testing.T) {
	a, _ := fakeContainer(t)
	s := normalized(t, a)
	if _, _, err := a.runArgv(s, nil, CommandOpts{}, "bad id!", ""); !errors.Is(err, ErrSandbox) {
		t.Errorf("bad run id: %v", err)
	}
	a.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"example.com"}}
	if _, _, err := a.runArgv(normalized(t, a), nil, CommandOpts{}, "r1", "not-an-ip"); !errors.Is(err, ErrSandbox) {
		t.Errorf("bad gateway ip: %v", err)
	}
}

func TestAppleSpecErrors(t *testing.T) {
	cases := map[string]func(a *AppleSandbox){
		"invalid sandbox": func(a *AppleSandbox) { a.Sandbox.Image = "" },
		"name too long":   func(a *AppleSandbox) { a.Sandbox.Name = strings.Repeat("a", appleNameMax+1) },
		"routes need allow": func(a *AppleSandbox) {
			a.Routes = []GatewayRoute{AnthropicRoute("k")}
		},
		"gateway image": func(a *AppleSandbox) {
			a.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"example.com"}}
			a.GatewayImage = ""
		},
		"numeric user": func(a *AppleSandbox) {
			a.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"example.com"}}
			a.Sandbox.User = "node"
		},
		"colon in path": func(a *AppleSandbox) { a.Sandbox.Mounts = []Mount{{HostPath: "/a:b"}} },
	}
	for name, mut := range cases {
		a, _ := fakeContainer(t)
		mut(&a)
		if _, err := a.spec(); !errors.Is(err, ErrSandbox) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if (AppleSandbox{}).bin() != "container" {
		t.Error("default binary")
	}
}

func TestAppleUpNoneDoesNothing(t *testing.T) {
	a, dir := fakeContainer(t)
	if err := a.Up(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(calls(t, dir)); n != 0 {
		t.Errorf("NetNone Up called container %d times", n)
	}
}

func TestAppleUpCreatesAndReuses(t *testing.T) {
	a, dir := fakeContainer(t)
	a.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"example.com:443", "*.anthropic.com"}}
	a.Routes = []GatewayRoute{AnthropicRoute("super-secret-key")}
	ctx := context.Background()
	ip, err := a.up(ctx)
	if err != nil || ip != "10.88.0.7" {
		t.Fatalf("up: %q %v", ip, err)
	}
	var run []string
	for _, c := range calls(t, dir) {
		if c[0] == "run" {
			run = c
		}
	}
	if run == nil {
		t.Fatal("no gateway run")
	}
	if !hasPair(run, "--network", "unit-net") || !hasPair(run, "--network", "default") || !has(run, "--read-only") ||
		!hasPair(run, "--cap-drop", "ALL") || !hasPair(run, "-u", "65532") || !hasPair(run, "-e", "GATEWAY_ALLOW=example.com:443,*.anthropic.com") {
		t.Errorf("gateway argv: %v", run)
	}
	if strings.Contains(strings.Join(run, " "), "super-secret-key") || !has(run, "GATEWAY_ROUTES") {
		t.Errorf("gateway routes must be passed by environment only: %v", run)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "routes-env")); !strings.Contains(string(b), "super-secret-key") {
		t.Errorf("gateway did not receive its routes: %q", b)
	}
	if !hasPair(calls(t, dir)[0], "--label", "cag.sandbox=unit") && countCalls(t, dir, "network", "create", "--internal") != 1 {
		t.Errorf("network not created internal")
	}

	// A second Up reuses both.
	if _, err := a.up(ctx); err != nil {
		t.Fatal(err)
	}
	if n := countCalls(t, dir, "run"); n != 1 {
		t.Errorf("gateway started %d times", n)
	}
	if n := countCalls(t, dir, "network", "create"); n != 2 {
		t.Errorf("network create attempted %d times (exists is tolerated)", n)
	}

	// A different allow-list replaces the gateway, so nothing stale is reused.
	a.Sandbox.Network.Allow = []string{"example.com:443"}
	if _, err := a.up(ctx); err != nil {
		t.Fatal(err)
	}
	if countCalls(t, dir, "rm", "-f", "unit-gw") != 1 || countCalls(t, dir, "run") != 2 {
		t.Errorf("changed config must replace the gateway: %v", calls(t, dir))
	}
}

func TestAppleUpStartsStoppedGateway(t *testing.T) {
	a, dir := fakeContainer(t)
	a.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"example.com"}}
	s := normalized(t, a)
	json := `{"configuration":{"labels":{"cag.cfg":"` + a.gatewayCfg(s) + `"}},"id":"unit-gw","status":{"state":"stopped","networks":[{"network":"unit-net","ipv4Address":"10.1.2.3/24"}]}}`
	_ = os.WriteFile(filepath.Join(dir, "c-unit-gw.json"), []byte(json), 0o644)
	ip, err := a.up(context.Background())
	if err != nil || ip != "10.1.2.3" {
		t.Fatalf("up: %q %v", ip, err)
	}
	if countCalls(t, dir, "start", "unit-gw") != 1 || countCalls(t, dir, "run") != 0 {
		t.Errorf("stopped gateway must be started, not recreated: %v", calls(t, dir))
	}
}

func TestAppleUpErrors(t *testing.T) {
	allow := Network{Mode: NetAllow, Allow: []string{"example.com"}}
	cases := map[string]struct {
		flagFile string
		pre      func(a *AppleSandbox, dir string)
		want     string
	}{
		"network":       {flagFile: "fail-network", want: "sandbox network"},
		"inspect":       {flagFile: "fail-inspect", want: "container inspect"},
		"bad inspect":   {flagFile: "bad-inspect", want: "unexpected output"},
		"missing image": {flagFile: "no-image", want: "container build"},
		"run":           {flagFile: "fail-run", want: "sandbox gateway"},
		"no address": {pre: func(a *AppleSandbox, dir string) {
			s := normalized(t, *a)
			j := `{"configuration":{"labels":{"cag.cfg":"` + a.gatewayCfg(s) + `"}},"status":{"state":"running","networks":[]}}`
			_ = os.WriteFile(filepath.Join(dir, "c-unit-gw.json"), []byte(j), 0o644)
		}, want: "no address"},
		"start": {pre: func(a *AppleSandbox, dir string) {
			s := normalized(t, *a)
			j := `{"configuration":{"labels":{"cag.cfg":"` + a.gatewayCfg(s) + `"}},"status":{"state":"stopped","networks":[]}}`
			_ = os.WriteFile(filepath.Join(dir, "c-unit-gw.json"), []byte(j), 0o644)
			_ = os.WriteFile(filepath.Join(dir, "fail-start"), nil, 0o644)
		}, want: "gateway start"},
		"replace": {pre: func(a *AppleSandbox, dir string) {
			j := `{"configuration":{"labels":{"cag.cfg":"old"}},"status":{"state":"running","networks":[]}}`
			_ = os.WriteFile(filepath.Join(dir, "c-unit-gw.json"), []byte(j), 0o644)
			_ = os.WriteFile(filepath.Join(dir, "fail-rm"), nil, 0o644)
		}, want: "gateway replace"},
	}
	for name, c := range cases {
		a, dir := fakeContainer(t)
		a.Sandbox.Network = allow
		if c.flagFile != "" {
			_ = os.WriteFile(filepath.Join(dir, c.flagFile), nil, 0o644)
		}
		if c.pre != nil {
			c.pre(&a, dir)
		}
		if _, err := a.up(context.Background()); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
	// A config error comes before any call.
	a, dir := fakeContainer(t)
	a.Sandbox.Image = ""
	if err := a.Up(context.Background()); !errors.Is(err, ErrSandbox) || len(calls(t, dir)) != 0 {
		t.Errorf("invalid spec: %v", err)
	}
	// The wait for the gateway to listen is part of Up.
	a, _ = fakeContainer(t)
	a.Sandbox.Network = allow
	a.ready = func(context.Context, string) error { return errors.New("not listening") }
	if err := a.Up(context.Background()); err == nil || !strings.Contains(err.Error(), "not listening") {
		t.Errorf("ready error: %v", err)
	}
}

func TestAppleCommand(t *testing.T) {
	a, dir := fakeContainer(t)
	cmd := a.Command(context.Background(), []string{"--print"}, CommandOpts{RunID: "run1", Env: []string{"TOK=abc"}})
	if cmd.Err != nil {
		t.Fatal(cmd.Err)
	}
	if cmd.Args[0] != a.Container || cmd.Args[1] != "run" || cmd.Args[len(cmd.Args)-2] != "--print" || cmd.Args[len(cmd.Args)-1] != "--strict-mcp-config" {
		t.Errorf("args = %v", cmd.Args)
	}
	env := strings.Join(cmd.Env, "\n")
	if !strings.Contains(env, "TOK=abc") || !strings.Contains(env, EnvRunID+"=run1") {
		t.Errorf("client env lacks the inherited values")
	}
	if len(calls(t, dir)) != 0 {
		t.Error("a NetNone Command must only build the command")
	}

	// An id is generated when the caller gave none.
	cmd = a.Command(context.Background(), nil, CommandOpts{})
	if !hasPair(cmd.Args, "--label", labelRole+"=agent") || !strings.Contains(strings.Join(cmd.Args, " "), "--name cag-") {
		t.Errorf("args = %v", cmd.Args)
	}

	// Errors surface when the command starts.
	bad := a
	bad.Sandbox.Image = ""
	if err := bad.Command(context.Background(), nil, CommandOpts{}).Start(); !errors.Is(err, ErrSandbox) {
		t.Errorf("invalid spec: %v", err)
	}
	gw := a
	gw.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"example.com"}}
	_ = os.WriteFile(filepath.Join(dir, "fail-network"), nil, 0o644)
	if err := gw.Command(context.Background(), nil, CommandOpts{}).Start(); err == nil || !strings.Contains(err.Error(), "sandbox network") {
		t.Errorf("up failure: %v", err)
	}
	_ = os.Remove(filepath.Join(dir, "fail-network"))
	gw.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"example.com"}}
	t.Setenv("FAKE_GW_IP", "bogus")
	if err := gw.Command(context.Background(), nil, CommandOpts{}).Start(); err == nil {
		t.Error("a gateway without a usable address must fail the run")
	}
}

func TestAppleStartRunsThroughFake(t *testing.T) {
	a, _ := fakeContainer(t)
	var out strings.Builder
	p, err := Start(context.Background(), a, []string{"x"}, CommandOpts{}, Stdio{Stdin: strings.NewReader(""), Stdout: &out})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Wait(); err != nil || strings.TrimSpace(out.String()) != "agent-out" {
		t.Fatalf("%q %v", out.String(), err)
	}
}

func TestAppleTerminate(t *testing.T) {
	a, dir := fakeContainer(t)
	ctx := context.Background()
	_ = os.WriteFile(filepath.Join(dir, "c-cag-r1.json"), []byte(`{}`), 0o644)
	if err := a.Terminate(ctx, "r1"); err != nil {
		t.Fatal(err)
	}
	if countCalls(t, dir, "stop", "-t", "2", "cag-r1") != 1 || countCalls(t, dir, "rm", "-f", "cag-r1") != 1 {
		t.Errorf("calls: %v", calls(t, dir))
	}
	if _, err := os.Stat(filepath.Join(dir, "c-cag-r1.json")); err == nil {
		t.Error("container still there")
	}
	// Already gone is fine.
	if err := a.Terminate(ctx, "r1"); err != nil {
		t.Errorf("second Terminate: %v", err)
	}
	// Invalid id.
	if err := a.Terminate(ctx, "../x"); err == nil {
		t.Error("invalid id accepted")
	}
	// A real failure is reported.
	_ = os.WriteFile(filepath.Join(dir, "fail-stop"), nil, 0o644)
	if err := a.Terminate(ctx, "r1"); err == nil || !strings.Contains(err.Error(), "stop boom") {
		t.Errorf("stop failure: %v", err)
	}
}

func TestAppleDown(t *testing.T) {
	a, dir := fakeContainer(t)
	ctx := context.Background()
	write := func(name, sandbox string) {
		j := `{"id":"` + name + `","configuration":{"labels":{"cag.sandbox":"` + sandbox + `"}}}`
		_ = os.WriteFile(filepath.Join(dir, "c-"+name+".json"), []byte(j), 0o644)
	}
	write("unit-gw", "unit")
	write("cag-run1", "unit")
	write("other-gw", "other")
	_ = os.WriteFile(filepath.Join(dir, "net-unit-net"), nil, 0o644)
	if err := a.Down(ctx); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"c-unit-gw.json", "c-cag-run1.json", "net-unit-net"} {
		if _, err := os.Stat(filepath.Join(dir, gone)); err == nil {
			t.Errorf("%s not removed", gone)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "c-other-gw.json")); err != nil {
		t.Error("another sandbox's container was removed")
	}
	// Nothing left: still fine (network already gone).
	if err := a.Down(ctx); err != nil {
		t.Errorf("second Down: %v", err)
	}

	for flagFile, want := range map[string]string{"fail-ls": "container ls", "bad-ls": "container ls", "fail-rm": "container rm", "fail-netrm": "network rm"} {
		a, dir := fakeContainer(t)
		_ = os.WriteFile(filepath.Join(dir, "c-unit-gw.json"), []byte(`{"id":"unit-gw","configuration":{"labels":{"cag.sandbox":"unit"}}}`), 0o644)
		_ = os.WriteFile(filepath.Join(dir, "net-unit-net"), nil, 0o644)
		_ = os.WriteFile(filepath.Join(dir, flagFile), nil, 0o644)
		if err := a.Down(ctx); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", flagFile, err, want)
		}
	}
	bad := a
	bad.Sandbox.Image = ""
	if err := bad.Down(ctx); !errors.Is(err, ErrSandbox) {
		t.Errorf("invalid spec: %v", err)
	}
}

func TestAppleWaitListening(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := waitListening(context.Background(), l.Addr().String()); err != nil {
		t.Errorf("listening gateway: %v", err)
	}
	addr := l.Addr().String()
	_ = l.Close()

	old := appleReadyTimeout
	appleReadyTimeout = 400 * time.Millisecond
	defer func() { appleReadyTimeout = old }()
	if err := waitListening(context.Background(), addr); err == nil || !strings.Contains(err.Error(), "not accepting") {
		t.Errorf("closed port: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	appleReadyTimeout = time.Minute
	if err := waitListening(ctx, addr); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: %v", err)
	}
}

func TestAppleHelpers(t *testing.T) {
	if checkIP("1.2.3.4") != nil || checkIP("x") == nil {
		t.Error("checkIP")
	}
	var ci containerInfo
	if ci.ip("n") != "" {
		t.Error("empty info has no ip")
	}
	if _, err := (AppleSandbox{Container: "/nonexistent/container"}).inspect(context.Background(), "x"); err == nil {
		t.Error("missing binary must be an error")
	}
}

func TestAppleProbeTarget(t *testing.T) {
	for _, c := range []struct {
		allow []string
		want  string
	}{
		{[]string{"*.anthropic.com", "api.anthropic.com:443"}, "api.anthropic.com:443"},
		{[]string{"claude.ai"}, "claude.ai:443"},
		{[]string{"*.a.com"}, ""},
		{nil, ""},
	} {
		if got := probeTarget(c.allow); got != c.want {
			t.Errorf("probeTarget(%v) = %q, want %q", c.allow, got, c.want)
		}
	}
}

// fakeProxy answers every connection with reply (or hangs up when empty).
func fakeProxy(t *testing.T, reply string) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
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
			buf := make([]byte, 512)
			n, _ := c.Read(buf)
			if reply != "" && strings.HasPrefix(string(buf[:n]), "CONNECT example.com:443 ") {
				_, _ = c.Write([]byte(reply))
			}
			_ = c.Close()
		}
	}()
	return l.Addr().String()
}

func TestAppleProbeEgress(t *testing.T) {
	ctx := context.Background()
	if err := probeEgress(ctx, fakeProxy(t, "HTTP/1.1 200 Connection Established\r\n\r\n"), "example.com:443"); err != nil {
		t.Errorf("healthy gateway: %v", err)
	}
	for name, addr := range map[string]string{
		"502":      fakeProxy(t, "HTTP/1.1 502 Bad Gateway\r\n\r\n"),
		"hang up":  fakeProxy(t, ""),
		"no proxy": "127.0.0.1:1",
	} {
		err := probeEgress(ctx, addr, "example.com:443")
		if err == nil || !strings.Contains(err.Error(), "container system stop && container system start") {
			t.Errorf("%s: err = %v, want the recovery hint", name, err)
		}
	}
}

func TestAppleUpProbesGateway(t *testing.T) {
	a, _ := fakeContainer(t)
	a.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"*.example.com", "example.com:443"}}
	var gotAddr, gotTarget string
	a.probe = func(_ context.Context, addr, target string) error { gotAddr, gotTarget = addr, target; return nil }
	if _, err := a.up(context.Background()); err != nil {
		t.Fatal(err)
	}
	if gotAddr != "10.88.0.7:3128" || gotTarget != "example.com:443" {
		t.Errorf("probe(%q, %q)", gotAddr, gotTarget)
	}
	a.probe = func(context.Context, string, string) error { return errors.New("no egress") }
	if _, err := a.up(context.Background()); err == nil || !strings.Contains(err.Error(), "no egress") {
		t.Errorf("probe failure must fail Up: %v", err)
	}
	// Only wildcards: nothing to probe, Up still works.
	a.Sandbox.Network.Allow = []string{"*.example.com"}
	if _, err := a.up(context.Background()); err != nil {
		t.Errorf("wildcard-only allow-list: %v", err)
	}
	// Default probe is used when none is injected (reaches a real, closed address).
	a.probe = nil
	a.Sandbox.Network.Allow = []string{"example.com"}
	old := appleProbeTimeout
	appleProbeTimeout = 300 * time.Millisecond
	defer func() { appleProbeTimeout = old }()
	if _, err := a.up(context.Background()); err == nil || !strings.Contains(err.Error(), "container system stop") {
		t.Errorf("default probe: %v", err)
	}
}

func TestAppleRunArgvMCPGatewayByIP(t *testing.T) {
	a, _ := fakeContainer(t)
	routes, cfg, err := MCPRoutes(MCPServer{Name: "kb", URL: "https://kb.example/mcp", Value: "Bearer secret-tok"})
	if err != nil {
		t.Fatal(err)
	}
	a.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"example.com:443"}}
	a.Routes = routes
	in := []string{"-p", "x", "--mcp-config", cfg}
	argv, _, err := a.runArgv(normalized(t, a), in, CommandOpts{}, "r3", "10.88.0.7")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(argv, "\n")
	if !strings.Contains(joined, "http://10.88.0.7:3128/r/mcp-kb/") || strings.Contains(joined, "http://gateway:3128") {
		t.Fatalf("MCP URL not pointed at the gateway IP:\n%s", joined)
	}
	if strings.Contains(joined, "secret-tok") {
		t.Fatal("MCP token in agent argv")
	}
	if in[3] != cfg {
		t.Fatal("caller's args were modified")
	}
}

func TestAppleRunArgvForwards(t *testing.T) {
	a, _ := fakeContainer(t)
	a.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"example.com:443"}}
	a.Sandbox.User = "1000:1001"
	a.Forwards = []TCPForward{{Name: "test-mongo", Port: 27017, Target: "10.0.0.1:55013"}}
	argv, _, err := a.runArgv(normalized(t, a), []string{"-p", "x"}, CommandOpts{}, "r3", "10.88.0.7")
	if err != nil {
		t.Fatal(err)
	}
	if !hasPair(argv, "-e", "SANDBOX_FWD_TEST_MONGO=10.88.0.7:27017") {
		t.Errorf("the agent is not told where the forward is:\n%s", strings.Join(argv, "\n"))
	}
	if strings.Contains(strings.Join(argv, " "), "55013") {
		t.Error("the agent must not see the target, only the gateway's address")
	}
	script := argv[indexOf(argv, "img:1")+2]
	if !strings.Contains(script, "ip route add 10.88.0.7/32 dev eth0") || strings.Count(script, "ip route add") != 1 {
		t.Errorf("forwards must not add routes: still one route to the gateway:\n%s", script)
	}
}

func TestAppleSpecForwardErrors(t *testing.T) {
	for name, fw := range map[string][]TCPForward{
		"gateway port": {{Name: "x", Port: 3128, Target: "h:1"}},
		"bad target":   {{Name: "x", Port: 5000, Target: "nope"}},
		"dup name":     {{Name: "x", Port: 5000, Target: "h:1"}, {Name: "x", Port: 5001, Target: "h:1"}},
	} {
		a, _ := fakeContainer(t)
		a.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"example.com:443"}}
		a.Sandbox.User = "1000"
		a.Forwards = fw
		if _, err := a.spec(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	a, _ := fakeContainer(t)
	a.Forwards = []TCPForward{{Name: "x", Port: 5000, Target: "h:1"}}
	a.Sandbox.User = "1000"
	if _, err := a.spec(); err == nil {
		t.Error("forwards without NetAllow accepted")
	}
}
