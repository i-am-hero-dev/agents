package transport

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// fakeSbx is a shell script standing in for sbx. It keeps its state in a temp
// dir ($FAKE): argv log, the list of sandboxes, stdin of `secret set-custom`,
// and switches (failcreate, norm, policy.json). `exec` runs its command here.
type fakeSbx struct {
	bin, dir, state string
}

const fakeSbxScript = `d=$FAKE
[ "$1" = --no-input ] || { echo "sbx must be called with --no-input first" >&2; exit 2; }
shift
cmd=$1
printf '%s\n' "$@" >>$d/argv; echo -- >>$d/argv
case "$cmd" in
ls) cat $d/sandboxes 2>/dev/null; true ;;
create)
  [ -e $d/failcreate ] && { echo "create boom" >&2; exit 1; }
  while [ $# -gt 0 ]; do [ "$1" = --name ] && echo "$2" >>$d/sandboxes; shift; done ;;
rm)
  [ -e $d/norm ] && exit 0
  shift
  for n in "$@"; do case $n in -*) ;; *) grep -vx "$n" $d/sandboxes >$d/s2; mv $d/s2 $d/sandboxes ;; esac; done ;;
kit) [ -e $d/failkit ] && { echo "kit invalid" >&2; exit 1; }; true ;;
secret)
  if [ "$2" = set-custom ]; then
    cat >$d/secret_stdin
    if [ -e $d/failsecret ]; then echo "stored $(cat $d/secret_stdin) failed" >&2; exit 1; fi
  fi ;;
policy)
  if [ "$2" = ls ]; then cat $d/policy_ls.json; exit 0; fi
  for last; do :; done
  if grep -qx "$last" $d/allowed_hosts 2>/dev/null; then echo '{"allowed": true}'; exit 0; fi
  cat $d/policy.json; grep -q '"allowed": true' $d/policy.json ;; # like sbx: exit 1 when denied
template) true ;;
exec)
  shift
  while [ $# -gt 0 ]; do
    case $1 in
      -i) shift ;;
      -w) echo "wd=$2" >>$d/exec_meta; shift 2 ;;
      -u) echo "user=$2" >>$d/exec_meta; shift 2 ;;
      -e) eval "echo \"env \$2=\${$2}\" >>$d/exec_meta"; shift 2 ;;
      *) break ;;
    esac
  done
  shift  # sandbox name
  exec "$@" ;;
*) echo "unexpected $cmd" >&2; exit 2 ;;
esac`

func newFakeSbx(t *testing.T) *fakeSbx {
	t.Helper()
	f := &fakeSbx{dir: t.TempDir(), state: t.TempDir()}
	f.bin = writeScript(t, "sbx", fakeSbxScript)
	t.Setenv("FAKE", f.dir)
	f.set("policy.json", `{"allowed": false}`)
	f.set("policy_ls.json", `{"rules": []}`)
	return f
}

func (f *fakeSbx) set(name, body string) {
	_ = os.WriteFile(filepath.Join(f.dir, name), []byte(body), 0o644)
}

func (f *fakeSbx) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(f.dir, name))
	return string(b)
}

func (f *fakeSbx) sandbox(t *testing.T) SbxSandbox {
	t.Helper()
	ws := t.TempDir()
	return SbxSandbox{
		Sbx:      f.bin,
		StateDir: f.state,
		Sandbox: Sandbox{Name: "agent-repo", Image: "img:1", Binary: "cat",
			Workspace: Workspace{HostPath: ws}},
	}
}

func TestSbxKitRendersAndParses(t *testing.T) {
	b := SbxSandbox{Sandbox: Sandbox{
		Name: "agent-repo", Image: "reg.io/a/b:1.2@sha256:ab", Workspace: Workspace{HostPath: "/src/repo"},
		Network: Network{Mode: NetAllow, Allow: []string{"api.anthropic.com:443", "*.example.com"}},
		Env:     []string{"ANTHROPIC_BASE_URL=https://p.example.com", "TRICKY=a\": b\n  injected: yes"},
	}}
	kit, err := b.Kit()
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		SchemaVersion string `yaml:"schemaVersion"`
		Kind          string
		Name          string
		Sandbox       struct {
			Image      string
			Entrypoint []string
		}
		Permissions struct {
			Network struct{ Allow []string }
		}
		Environment struct{ Variables map[string]string }
	}
	if err := yaml.Unmarshal([]byte(kit), &doc); err != nil {
		t.Fatalf("kit is not YAML: %v\n%s", err, kit)
	}
	if doc.SchemaVersion != "2" || doc.Kind != "sandbox" || doc.Name != "agent-repo" ||
		doc.Sandbox.Image != "reg.io/a/b:1.2@sha256:ab" || len(doc.Sandbox.Entrypoint) != 2 {
		t.Errorf("kit = %+v", doc)
	}
	if got := strings.Join(doc.Permissions.Network.Allow, ","); got != "api.anthropic.com:443,*.example.com" {
		t.Errorf("allow = %q", got)
	}
	if doc.Environment.Variables["TRICKY"] != "a\": b\n  injected: yes" || len(doc.Environment.Variables) != 2 {
		t.Errorf("env = %q", doc.Environment.Variables)
	}
}

func TestSbxKitNetworkModes(t *testing.T) {
	mk := func(n Network) string {
		k, err := SbxSandbox{Sandbox: Sandbox{Name: "ab", Image: "i", Workspace: Workspace{HostPath: "/w"}, Network: n}}.Kit()
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	if k := mk(Network{}); strings.Contains(k, "permissions") {
		t.Errorf("NetNone kit grants network:\n%s", k)
	}
	if k := mk(Network{Mode: NetOpen}); !strings.Contains(k, `- "**"`) {
		t.Errorf("NetOpen kit:\n%s", k)
	}
}

func TestSbxSpecRejects(t *testing.T) {
	base := func() SbxSandbox {
		return SbxSandbox{Sandbox: Sandbox{Name: "agent-repo", Image: "img:1", Workspace: Workspace{HostPath: "/w"}}}
	}
	cases := map[string]func(*SbxSandbox){
		"underscore name":  func(b *SbxSandbox) { b.Sandbox.Name = "a_b" },
		"one char name":    func(b *SbxSandbox) { b.Sandbox.Name = "a" },
		"trailing dash":    func(b *SbxSandbox) { b.Sandbox.Name = "ab-" },
		"image with space": func(b *SbxSandbox) { b.Sandbox.Image = "img x" },
		"image newline":    func(b *SbxSandbox) { b.Sandbox.Image = "img\nx" },
		"low memory":       func(b *SbxSandbox) { b.Sandbox.MemoryMB = 256 },
		"colon in path":    func(b *SbxSandbox) { b.Sandbox.Workspace.HostPath = "/w:rw" },
		"colon in mount":   func(b *SbxSandbox) { b.Sandbox.Mounts = []Mount{{HostPath: "/r", Target: "/a:b"}} },
		"reserved env":     func(b *SbxSandbox) { b.Sandbox.Env = []string{"PATH=/x"} },
		"sbx env":          func(b *SbxSandbox) { b.Sandbox.Env = []string{"SBX_X=1"} },
		"bad pull":         func(b *SbxSandbox) { b.Pull = "sometimes" },
		"secret no host":   func(b *SbxSandbox) { b.Secrets = []SbxSecret{{Env: "K", ValueEnv: "V"}} },
		"secret bad host":  func(b *SbxSandbox) { b.Secrets = []SbxSecret{{Env: "K", ValueEnv: "V", Hosts: []string{"a b"}}} },
		"secret bad env":   func(b *SbxSandbox) { b.Secrets = []SbxSecret{{Env: "K=1", ValueEnv: "V", Hosts: []string{"a.io"}}} },
		"secret reserved":  func(b *SbxSandbox) { b.Secrets = []SbxSecret{{Env: "HOME", ValueEnv: "V", Hosts: []string{"a.io"}}} },
		"secret bad value": func(b *SbxSandbox) { b.Secrets = []SbxSecret{{Env: "K", ValueEnv: "V V", Hosts: []string{"a.io"}}} },
		"placeholder": func(b *SbxSandbox) {
			b.Secrets = []SbxSecret{{Env: "K", ValueEnv: "V", Hosts: []string{"a.io"}, Placeholder: "x y"}}
		},
		"root": func(b *SbxSandbox) { b.Sandbox.User = "root" },
	}
	for name, mut := range cases {
		b := base()
		mut(&b)
		if _, err := b.Kit(); !errors.Is(err, ErrSandbox) {
			t.Errorf("%s: err = %v, want ErrSandbox", name, err)
		}
	}
}

func TestSbxCreateArgs(t *testing.T) {
	b := SbxSandbox{Pull: "never", Sandbox: Sandbox{
		Name: "agent-repo", Image: "i", CPUs: 1.5, MemoryMB: 2048,
		Workspace: Workspace{HostPath: "/src/repo", Mode: WorkspaceClone},
		Mounts:    []Mount{{HostPath: "/rfc"}, {HostPath: "/data", Writable: true}, {HostPath: "/x", Target: "/y"}},
	}}
	s, err := b.spec()
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(b.createArgs(s, "/k", nil), " ")
	want := "create --name agent-repo --cpus 2 --memory 2048m --no-progress --pull never --clone --deny-network ** /k /src/repo /rfc:ro /data /x:/y:ro"
	if got != want {
		t.Errorf("create args\n got %s\nwant %s", got, want)
	}
	b.Sandbox.Network = Network{Mode: NetOpen}
	b.Sandbox.Workspace.Mode = WorkspaceBind
	b.Pull = ""
	s, _ = b.spec()
	if got := strings.Join(b.createArgs(s, "/k", nil), " "); strings.Contains(got, "--deny-network") || strings.Contains(got, "--clone") || strings.Contains(got, "--pull") {
		t.Errorf("open/bind args: %s", got)
	}
}

func TestSbxUpCreatesAndReuses(t *testing.T) {
	f := newFakeSbx(t)
	b := f.sandbox(t)
	b.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"cerber.example.com:443"}}
	f.set("allowed_hosts", "cerber.example.com:443\n")
	f.set("policy_ls.json", globalLs)
	b.Sandbox.Env = []string{"ANTHROPIC_BASE_URL=https://cerber.example.com"}
	b.Secrets = []SbxSecret{AnthropicSbxSecret("cerber.example.com", "CAG_TEST_REAL_KEY")}
	t.Setenv("CAG_TEST_REAL_KEY", "real-key-value")
	ctx := context.Background()

	if err := b.Up(ctx); err != nil {
		t.Fatal(err)
	}
	argv := f.read("argv")
	if strings.Contains(argv, "real-key-value") {
		t.Errorf("secret value in sbx argv:\n%s", argv)
	}
	if got := f.read("secret_stdin"); got != "real-key-value" {
		t.Errorf("secret stdin = %q", got)
	}
	for _, want := range []string{"set-custom\n--sandbox\nagent-repo\n--env\nANTHROPIC_API_KEY\n--placeholder\nsk-ant-placeholder-sbx-injects\n--value-stdin\n--host\ncerber.example.com",
		"create\n--name\nagent-repo", "--json\ncag-egress-canary.example.net:443"} {
		if !strings.Contains(argv, want) {
			t.Errorf("argv missing %q:\n%s", want, argv)
		}
	}
	// Globally allowed hosts are denied for this sandbox, except ours.
	if !strings.Contains(argv, "--deny-network\n**.openai.com:443\n--deny-network\ngithub.com:443\n") {
		t.Errorf("global allows not denied:\n%s", argv)
	}
	if strings.Contains(argv, "--deny-network\ncerber.example.com:443") || strings.Contains(argv, "--deny-network\nother-scope") || strings.Contains(argv, "--deny-network\nblocked.example.com") {
		t.Errorf("wrong denies:\n%s", argv)
	}
	kit, err := os.ReadFile(filepath.Join(f.state, "agent-repo", "kit", "spec.yaml"))
	if err != nil || strings.Contains(string(kit), "real-key-value") || !strings.Contains(string(kit), "cerber.example.com:443") {
		t.Errorf("kit = %q, %v", kit, err)
	}
	if fi, _ := os.Stat(filepath.Join(f.state, "agent-repo", "kit", "spec.yaml")); fi.Mode().Perm() != 0o600 {
		t.Errorf("kit mode = %v", fi.Mode())
	}

	// A second Up reuses the VM: no second create.
	before := strings.Count(f.read("argv"), "create\n")
	if err := b.Up(ctx); err != nil {
		t.Fatal(err)
	}
	if after := strings.Count(f.read("argv"), "create\n"); after != before {
		t.Errorf("second Up created again")
	}

	// A changed spec must not silently reuse the old VM.
	b.Sandbox.MemoryMB = 8192
	if err := b.Up(ctx); !errors.Is(err, ErrSandbox) || !strings.Contains(err.Error(), "different configuration") {
		t.Errorf("changed spec: %v", err)
	}
}

const globalLs = `{"rules": [
 {"scope":"global","resource_type":"network","decision":"allow","resources":["github.com:443","cerber.example.com:443","**.openai.com:443"]},
 {"scope":"global","resource_type":"network","decision":"deny","resources":["blocked.example.com:443"]},
 {"scope":"sandbox","resource_type":"network","decision":"allow","resources":["other-scope:443"]},
 {"scope":"global","resource_type":"filesystem","decision":"allow","resources":["/x"]}]}`

func TestSbxAllowListNarrowsGlobalPolicy(t *testing.T) {
	ctx := context.Background()
	newB := func(t *testing.T) (*fakeSbx, SbxSandbox) {
		f := newFakeSbx(t)
		f.set("policy_ls.json", globalLs)
		f.set("allowed_hosts", "cerber.example.com:443\n")
		b := f.sandbox(t)
		b.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"cerber.example.com"}}
		return f, b
	}
	t.Run("globally allowed host still allowed after the denies", func(t *testing.T) {
		f, b := newB(t)
		f.set("allowed_hosts", "cerber.example.com:443\ngithub.com:443\n")
		err := b.Up(ctx)
		if err == nil || !strings.Contains(err.Error(), "github.com:443") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("own host denied by a broader global rule", func(t *testing.T) {
		f, b := newB(t)
		f.set("allowed_hosts", "")
		err := b.Up(ctx)
		if err == nil || !strings.Contains(err.Error(), "cerber.example.com") || !strings.Contains(err.Error(), "allow-list") {
			t.Errorf("err = %v", err)
		}
		_ = f
	})
	t.Run("policy ls unreadable", func(t *testing.T) {
		f, b := newB(t)
		f.set("policy_ls.json", "nope")
		if err := b.Up(ctx); err == nil {
			t.Error("accepted")
		}
	})
	t.Run("reuse re-checks and notices a changed global policy", func(t *testing.T) {
		f, b := newB(t)
		if err := b.Up(ctx); err != nil {
			t.Fatal(err)
		}
		if err := b.Up(ctx); err != nil {
			t.Fatalf("reuse: %v", err)
		}
		f.set("policy_ls.json", strings.Replace(globalLs, `"github.com:443"`, `"github.com:443","new.example.org:443"`, 1))
		if err := b.Up(ctx); err == nil || !strings.Contains(err.Error(), "global sbx network policy changed") {
			t.Errorf("changed global policy: %v", err)
		}
	})
	t.Run("glob entries are not probed", func(t *testing.T) {
		_, b := newB(t)
		b.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"*.x.example.com", "cerber.example.com"}}
		if err := b.Up(ctx); err != nil {
			t.Errorf("err = %v", err)
		}
	})
}

func TestSbxUpUnknownVMIsNotReused(t *testing.T) {
	f := newFakeSbx(t)
	f.set("sandboxes", "agent-repo\n")
	if err := f.sandbox(t).Up(context.Background()); !errors.Is(err, ErrSandbox) {
		t.Errorf("unknown existing VM reused: %v", err)
	}
}

func TestSbxUpFailures(t *testing.T) {
	ctx := context.Background()
	t.Run("create fails and cleans up", func(t *testing.T) {
		f := newFakeSbx(t)
		f.set("failcreate", "")
		b := f.sandbox(t)
		b.Secrets = []SbxSecret{AnthropicSbxSecret("a.example.com", "K_REAL")}
		t.Setenv("K_REAL", "v")
		err := b.Up(ctx)
		if err == nil || !strings.Contains(err.Error(), "create boom") {
			t.Fatalf("err = %v", err)
		}
		if a := f.read("argv"); !strings.Contains(a, "secret\nrm\n--sandbox\nagent-repo") || !strings.Contains(a, "rm\n-f\nagent-repo") {
			t.Errorf("no cleanup:\n%s", a)
		}
	})
	t.Run("kit invalid", func(t *testing.T) {
		f := newFakeSbx(t)
		f.set("failkit", "")
		if err := f.sandbox(t).Up(ctx); err == nil || !strings.Contains(err.Error(), "kit invalid") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("secret value unset", func(t *testing.T) {
		f := newFakeSbx(t)
		b := f.sandbox(t)
		b.Secrets = []SbxSecret{AnthropicSbxSecret("a.example.com", "CAG_SURELY_UNSET")}
		if err := b.Up(ctx); err == nil || !strings.Contains(err.Error(), "CAG_SURELY_UNSET") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("secret store error never shows the value", func(t *testing.T) {
		f := newFakeSbx(t)
		f.set("failsecret", "")
		b := f.sandbox(t)
		b.Secrets = []SbxSecret{AnthropicSbxSecret("a.example.com", "K_REAL")}
		t.Setenv("K_REAL", "topsecretvalue")
		err := b.Up(ctx)
		if err == nil || strings.Contains(err.Error(), "topsecretvalue") || !strings.Contains(err.Error(), "[redacted]") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("global policy wider than the allow-list", func(t *testing.T) {
		f := newFakeSbx(t)
		f.set("policy.json", `{"allowed": true}`)
		b := f.sandbox(t)
		b.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"a.example.com"}}
		err := b.Up(ctx)
		if !errors.Is(err, ErrSandbox) || !strings.Contains(err.Error(), "deny-all") {
			t.Fatalf("err = %v", err)
		}
		if f.read("sandboxes") != "" {
			t.Errorf("VM left behind: %q", f.read("sandboxes"))
		}
	})
	t.Run("unreadable policy verdict fails closed", func(t *testing.T) {
		f := newFakeSbx(t)
		f.set("policy.json", `{"surprise": 1}`)
		if err := f.sandbox(t).Up(ctx); err == nil {
			t.Error("unknown verdict accepted")
		}
		f.set("policy.json", `not json`)
		if err := f.sandbox(t).Up(ctx); err == nil {
			t.Error("garbage verdict accepted")
		}
	})
	t.Run("open network skips the policy check", func(t *testing.T) {
		f := newFakeSbx(t)
		f.set("policy.json", `{"allowed": true}`)
		b := f.sandbox(t)
		b.Sandbox.Network = Network{Mode: NetOpen}
		if err := b.Up(ctx); err != nil {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("invalid spec", func(t *testing.T) {
		f := newFakeSbx(t)
		b := f.sandbox(t)
		b.Sandbox.Name = "A"
		if b.Up(ctx) == nil || b.Down(ctx) == nil {
			t.Error("invalid spec accepted")
		}
	})
	t.Run("sbx missing", func(t *testing.T) {
		b := SbxSandbox{Sbx: "/nonexistent/sbx", StateDir: t.TempDir(),
			Sandbox: Sandbox{Name: "agent-repo", Image: "i", Workspace: Workspace{HostPath: "/w"}}}
		if b.Up(ctx) == nil {
			t.Error("missing sbx accepted")
		}
	})
}

func TestSbxDown(t *testing.T) {
	f := newFakeSbx(t)
	b := f.sandbox(t)
	b.Secrets = []SbxSecret{AnthropicSbxSecret("a.example.com", "K_REAL")}
	t.Setenv("K_REAL", "v")
	ctx := context.Background()
	if err := b.Up(ctx); err != nil {
		t.Fatal(err)
	}
	if err := b.Down(ctx); err != nil {
		t.Fatal(err)
	}
	if f.read("sandboxes") != "" {
		t.Errorf("VM still listed: %q", f.read("sandboxes"))
	}
	if _, err := os.Stat(filepath.Join(f.state, "agent-repo")); !os.IsNotExist(err) {
		t.Errorf("state dir not removed: %v", err)
	}
	// Confirmed in ls, not in the exit code: an rm that does nothing is an error.
	if err := b.Up(ctx); err != nil {
		t.Fatal(err)
	}
	f.set("norm", "")
	if err := b.Down(ctx); err == nil || !strings.Contains(err.Error(), "not removed") {
		t.Errorf("Down with a stuck VM: %v", err)
	}
}

func TestSbxCommandArgvKeepsValuesOut(t *testing.T) {
	t.Setenv("CAG_HOST_SECRET", "host-secret-value")
	b := SbxSandbox{Sbx: "sbx", Sandbox: Sandbox{Name: "agent-repo", Image: "i", Workspace: Workspace{HostPath: "/w"},
		Secrets: []string{"CAG_HOST_SECRET", "CAG_NOT_SET_ANYWHERE"}}}
	cmd := b.Command(context.Background(), []string{"-p", "hi"}, CommandOpts{WorkDir: "/w/sub", RunID: "rid1", Env: []string{"EXTRA=extra-value"}})
	argv := strings.Join(cmd.Args, " ")
	if strings.Contains(argv, "host-secret-value") || strings.Contains(argv, "extra-value") {
		t.Errorf("value in argv: %s", argv)
	}
	for _, want := range []string{"--no-input exec -i -w /w/sub -u 1000", "-e EXTRA", "-e CAG_RUN_ID", "-e CAG_HOST_SECRET", "agent-repo sh -c", "/tmp/cag-run-rid1.pid claude -p hi"} {
		if !strings.Contains(argv, want) {
			t.Errorf("argv missing %q: %s", want, argv)
		}
	}
	if strings.Contains(argv, "CAG_NOT_SET_ANYWHERE") {
		t.Errorf("unset secret forwarded: %s", argv)
	}
	if !strings.Contains(strings.Join(cmd.Env, "\n"), "CAG_HOST_SECRET=host-secret-value") {
		t.Error("value missing from the sbx client environment")
	}

	// Clone mode ignores a caller WorkDir (the clone is the workspace).
	b.Sandbox.Workspace.Mode = WorkspaceClone
	cmd = b.Command(context.Background(), nil, CommandOpts{WorkDir: "/elsewhere"})
	if !strings.Contains(strings.Join(cmd.Args, " "), "-w /w ") {
		t.Errorf("clone workdir: %v", cmd.Args)
	}

	b.Sandbox.Name = "A"
	if c := b.Command(context.Background(), nil, CommandOpts{}); c.Args[0] != "false" {
		t.Errorf("invalid spec command = %v", c.Args)
	}
}

func TestSbxStartRunsInTheVM(t *testing.T) {
	f := newFakeSbx(t)
	b := f.sandbox(t)
	t.Setenv("CAG_HOST_SECRET", "host-secret-value")
	b.Sandbox.Secrets = []string{"CAG_HOST_SECRET"}
	var out strings.Builder
	p, err := Start(context.Background(), b, nil, CommandOpts{RunID: "rid2"}, Stdio{Stdout: &out})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(p.Stdin(), "round-trip")
	_ = p.Stdin().Close()
	if err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	if out.String() != "round-trip" {
		t.Errorf("stdout = %q", out.String())
	}
	meta := f.read("exec_meta")
	for _, want := range []string{"user=1000", "wd=" + b.Sandbox.Workspace.HostPath, "env CAG_RUN_ID=rid2", "env CAG_HOST_SECRET=host-secret-value"} {
		if !strings.Contains(meta, want) {
			t.Errorf("exec meta missing %q:\n%s", want, meta)
		}
	}
	// Up failure surfaces from Start.
	f.set("failcreate", "")
	b.Sandbox.Name = "other-vm"
	if _, err := b.Start(context.Background(), nil, CommandOpts{}, Stdio{}); err == nil {
		t.Error("Start ignored an Up failure")
	}
}

func TestSbxTerminate(t *testing.T) {
	f := newFakeSbx(t)
	b := f.sandbox(t)
	cmd, err := b.TerminateCommand("rid3")
	if err != nil {
		t.Fatal(err)
	}
	argv := strings.Join(cmd.Args[1:], " ")
	if !strings.HasPrefix(argv, "--no-input exec -u 1000 agent-repo sh -c ") || !strings.Contains(argv, "/tmp/cag-run-rid3.pid") {
		t.Errorf("terminate argv: %s", argv)
	}
	if _, err := b.TerminateCommand("bad id!"); err == nil {
		t.Error("invalid id accepted")
	}
	b.Sandbox.Name = "A"
	if _, err := b.TerminateCommand("rid3"); err == nil {
		t.Error("invalid spec accepted")
	}
	b.Sandbox.Name = "agent-repo"
	if err := b.Terminate(context.Background(), "bad id!"); err == nil {
		t.Error("Terminate accepted an invalid id")
	}
	// The kill script runs through the fake exec: a recorded pid that is gone is not an error.
	if err := b.Terminate(context.Background(), "rid3"); err != nil {
		t.Errorf("Terminate = %v", err)
	}
}

func TestSbxTerminateStopsClaude(t *testing.T) {
	f := newFakeSbx(t)
	b := f.sandbox(t)
	b.Sandbox.Binary = "sleep"
	ctx := context.Background()
	p, err := Start(ctx, b, []string{"60"}, CommandOpts{RunID: "rid4"}, Stdio{})
	if err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- p.Wait() }()
	time.Sleep(500 * time.Millisecond)
	if err := b.Terminate(ctx, "rid4"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-waited:
	case <-time.After(10 * time.Second):
		t.Fatal("run did not end after Terminate")
	}
}

func TestPolicyAllows(t *testing.T) {
	for in, want := range map[string]bool{`{"allowed":true}`: true, `{"allowed":false}`: false} {
		if got, err := policyAllows(in); err != nil || got != want {
			t.Errorf("%s = %v, %v", in, got, err)
		}
	}
	for _, in := range []string{``, `[]`, `{}`, `{"allowed":"yes"}`} {
		if _, err := policyAllows(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestSbxLoadImage(t *testing.T) {
	f := newFakeSbx(t)
	b := f.sandbox(t)
	log := filepath.Join(t.TempDir(), "docker.log")
	docker := writeScript(t, "docker", `echo "$@" >>`+log+`; [ "$1" = save ] && echo tar >"$3"; true`)
	if err := b.LoadImage(context.Background(), docker, "agents/sbx-agent:1"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readLog(t, log), "save -o ") || !strings.Contains(f.read("argv"), "template\nload\n") {
		t.Errorf("docker: %s\nsbx: %s", readLog(t, log), f.read("argv"))
	}
	if b.LoadImage(context.Background(), docker, "bad image") == nil {
		t.Error("bad image accepted")
	}
	failing := writeScript(t, "docker", `echo nope >&2; exit 1`)
	if err := b.LoadImage(context.Background(), failing, "img:1"); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Errorf("docker failure: %v", err)
	}
}

func TestSbxDefaults(t *testing.T) {
	if (SbxSandbox{}).sbxBin() != "sbx" {
		t.Error("default binary")
	}
	root, err := (SbxSandbox{}).stateRoot()
	if err != nil || !strings.HasSuffix(root, filepath.Join("agents", "sbx")) {
		t.Errorf("state root = %q, %v", root, err)
	}
	if (SbxSecret{Env: "K"}).placeholder() != "cag-placeholder-K" {
		t.Error("default placeholder")
	}
}

// The kit is rendered from untrusted strings (image, env values, hosts): no
// input may add a line of its own.
func FuzzSbxKit(f *testing.F) {
	f.Add("img:1", "K=v", "a.example.com")
	f.Add("img\n  evil: 1", "K=\"\n  evil: 1", "a.example.com\nevil: 1")
	f.Add("i", "K=\u2028x\x00y", "*.x.io:443")
	f.Fuzz(func(t *testing.T, image, env, host string) {
		b := SbxSandbox{Sandbox: Sandbox{Name: "ab", Image: image, Workspace: Workspace{HostPath: "/w"},
			Env: []string{env}, Network: Network{Mode: NetAllow, Allow: []string{host}}}}
		kit, err := b.Kit()
		if err != nil {
			return
		}
		var doc map[string]any
		if err := yaml.Unmarshal([]byte(kit), &doc); err != nil {
			t.Fatalf("not YAML: %v\n%q", err, kit)
		}
		for _, k := range []string{"schemaVersion", "kind", "name", "description", "sandbox", "permissions", "environment"} {
			delete(doc, k)
		}
		if len(doc) != 0 {
			t.Fatalf("injected keys %v in\n%s", doc, kit)
		}
		var typed struct {
			Sandbox     struct{ Image string }
			Permissions struct{ Network struct{ Allow []string } }
			Environment struct{ Variables map[string]string }
		}
		if err := yaml.Unmarshal([]byte(kit), &typed); err != nil {
			t.Fatal(err)
		}
		k, v, _ := strings.Cut(env, "=")
		if typed.Sandbox.Image != image || len(typed.Permissions.Network.Allow) != 1 || typed.Permissions.Network.Allow[0] != host ||
			typed.Environment.Variables[k] != v {
			t.Fatalf("round trip lost data: %+v from %q %q %q", typed, image, env, host)
		}
	})
}
