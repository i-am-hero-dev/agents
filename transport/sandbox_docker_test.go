package transport

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDaemon is a tiny Docker Engine API on a unix socket: enough of it to
// drive DockerSandbox and Engine without a real daemon. The "container" echoes
// its stdin to stdout, writes "err" to stderr, and exits with exitCode.
type fakeDaemon struct {
	mu         sync.Mutex
	sock       string
	images     map[string]bool
	networks   map[string]bool
	containers map[string]*fakeCtr
	created    []ContainerSpec
	calls      []string
	exitCode   int
	failCreate bool
	pullErr    bool
	nextID     int
}

type fakeCtr struct {
	name    string
	labels  map[string]string
	exited  chan struct{}
	once    sync.Once
	running bool
}

func (c *fakeCtr) exit() { c.once.Do(func() { close(c.exited) }) }

func newFakeDaemon(t *testing.T) *fakeDaemon {
	t.Helper()
	dir, err := os.MkdirTemp("", "fd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	f := &fakeDaemon{sock: filepath.Join(dir, "d.sock"), images: map[string]bool{}, networks: map[string]bool{}, containers: map[string]*fakeCtr{}}
	l, err := net.Listen("unix", f.sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: f}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return f
}

func (f *fakeDaemon) engine() Engine { return Engine{Socket: f.sock} }

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	f.mu.Lock()
	f.calls = append(f.calls, r.Method+" "+p)
	f.mu.Unlock()
	parts := strings.Split(strings.Trim(p, "/"), "/")
	switch {
	case p == "/_ping":
		_, _ = io.WriteString(w, "OK")
	case r.Method == http.MethodGet && parts[0] == "images":
		ref := strings.TrimSuffix(strings.TrimPrefix(p, "/images/"), "/json")
		f.mu.Lock()
		ok := f.images[ref]
		f.mu.Unlock()
		if !ok {
			writeJSON(w, 404, map[string]string{"message": "no such image"})
			return
		}
		writeJSON(w, 200, map[string]string{})
	case p == "/images/create":
		ref := r.URL.Query().Get("fromImage") + ":" + r.URL.Query().Get("tag")
		if f.pullErr {
			_, _ = io.WriteString(w, `{"status":"x"}{"error":"denied"}`)
			return
		}
		f.mu.Lock()
		f.images[ref] = true
		f.mu.Unlock()
		_, _ = io.WriteString(w, `{"status":"Pulling"}{"status":"Done"}`)
	case p == "/networks/create":
		var n NetworkSpec
		_ = json.NewDecoder(r.Body).Decode(&n)
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.networks[n.Name] {
			writeJSON(w, 409, map[string]string{"message": "exists"})
			return
		}
		f.networks[n.Name] = true
		writeJSON(w, 201, map[string]string{"Id": "net-" + n.Name})
	case parts[0] == "networks" && len(parts) == 2 && r.Method == http.MethodGet:
		writeJSON(w, 200, map[string]string{"Id": "net-" + parts[1]})
	case parts[0] == "networks" && len(parts) == 2 && r.Method == http.MethodDelete:
		f.mu.Lock()
		defer f.mu.Unlock()
		if !f.networks[parts[1]] {
			writeJSON(w, 404, map[string]string{"message": "no such network"})
			return
		}
		delete(f.networks, parts[1])
		w.WriteHeader(204)
	case parts[0] == "networks" && len(parts) == 3 && parts[2] == "connect":
		w.WriteHeader(200)
	case p == "/containers/create":
		var s ContainerSpec
		_ = json.NewDecoder(r.Body).Decode(&s)
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failCreate {
			writeJSON(w, 500, map[string]string{"message": "boom"})
			return
		}
		f.nextID++
		id := "c" + string(rune('0'+f.nextID))
		f.created = append(f.created, s)
		f.containers[id] = &fakeCtr{name: r.URL.Query().Get("name"), labels: s.Labels, exited: make(chan struct{})}
		writeJSON(w, 201, map[string]string{"Id": id})
	case p == "/containers/json":
		var filt map[string][]string
		_ = json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filt)
		f.mu.Lock()
		var out []map[string]string
		for id, c := range f.containers {
			match := true
			for _, kv := range filt["label"] {
				k, v, _ := strings.Cut(kv, "=")
				if c.labels[k] != v {
					match = false
				}
			}
			if match {
				out = append(out, map[string]string{"Id": id})
			}
		}
		f.mu.Unlock()
		writeJSON(w, 200, out)
	case parts[0] == "containers" && len(parts) >= 2:
		f.mu.Lock()
		c := f.containers[parts[1]]
		f.mu.Unlock()
		if c == nil {
			writeJSON(w, 404, map[string]string{"message": "no such container"})
			return
		}
		f.container(w, r, parts[1], c, parts)
	default:
		writeJSON(w, 404, map[string]string{"message": "unknown " + p})
	}
}

func (f *fakeDaemon) container(w http.ResponseWriter, r *http.Request, id string, c *fakeCtr, parts []string) {
	if len(parts) == 2 && r.Method == http.MethodDelete {
		f.mu.Lock()
		delete(f.containers, id)
		f.mu.Unlock()
		c.exit()
		w.WriteHeader(204)
		return
	}
	switch parts[2] {
	case "start":
		f.mu.Lock()
		already := c.running
		c.running = true
		f.mu.Unlock()
		if already {
			w.WriteHeader(304)
			return
		}
		w.WriteHeader(204)
	case "kill":
		if r.URL.Query().Get("signal") == "SIGKILL" || c.labels[labelRole] != "agent" {
			c.exit()
		}
		w.WriteHeader(204)
	case "wait":
		<-c.exited
		f.mu.Lock()
		code := f.exitCode
		f.mu.Unlock()
		writeJSON(w, 200, map[string]any{"StatusCode": code})
	case "attach":
		hj := w.(http.Hijacker)
		conn, buf, err := hj.Hijack()
		if err != nil {
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 101 UPGRADED\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
		go func() { <-c.exited; _ = conn.Close() }() // the daemon ends the stream at exit
		go func() {
			defer conn.Close()
			frame := func(stream byte, b []byte) {
				hdr := make([]byte, 8)
				hdr[0] = stream
				binary.BigEndian.PutUint32(hdr[4:], uint32(len(b)))
				_, _ = conn.Write(append(hdr, b...))
			}
			frame(0, []byte("echo-of-stdin-ignored"))
			frame(2, []byte("err"))
			in, _ := io.ReadAll(buf)
			frame(1, in)
			c.exit()
		}()
	}
}

func fakeSandbox(f *fakeDaemon, ws string) DockerSandbox {
	f.images["img:1"] = true
	return DockerSandbox{
		Sandbox: Sandbox{Name: "sb", Image: "img:1", Workspace: Workspace{HostPath: ws}},
		Engine:  f.engine(),
	}
}

func TestDockerSandboxRunNoNetwork(t *testing.T) {
	f := newFakeDaemon(t)
	d := fakeSandbox(f, "/src/repo")
	d.Sandbox.Mounts = []Mount{{HostPath: "/ref"}}
	d.Sandbox.Env = []string{"PLAIN=1"}
	t.Setenv("MY_SECRET", "s3")
	d.Sandbox.Secrets = []string{"MY_SECRET", "ABSENT_SECRET"}

	var out, errb strings.Builder
	p, err := Start(context.Background(), d, []string{"-p"}, CommandOpts{Env: []string{"X=1"}}, Stdio{Stdin: strings.NewReader("prompt"), Stdout: &out, Stderr: &errb})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	if out.String() != "prompt" || errb.String() != "err" {
		t.Fatalf("stdout %q stderr %q", out.String(), errb.String())
	}
	if p.State() != nil || p.Stdin() != nil || p.Stdout() != nil {
		t.Fatal("unexpected pipes/state")
	}
	s := f.created[0]
	hc := s.HostConfig
	if hc.NetworkMode != "none" || !hc.ReadonlyRootfs || hc.CapDrop[0] != "ALL" || !hc.Init ||
		hc.PidsLimit != DefaultPIDs || hc.Memory != DefaultMemoryMB<<20 || hc.MemorySwap != hc.Memory || hc.NanoCPUs != 2e9 {
		t.Errorf("not hardened: %+v", hc)
	}
	if strings.Join(hc.Binds, ",") != "/src/repo:/src/repo,/ref:/ref:ro" {
		t.Errorf("binds %q", hc.Binds)
	}
	if !strings.Contains(hc.Tmpfs[agentHome], "uid=1000") || s.User != "1000" || s.WorkingDir != "/src/repo" {
		t.Errorf("user/home: %+v %q %q", hc.Tmpfs, s.User, s.WorkingDir)
	}
	env := strings.Join(s.Env, " ")
	for _, want := range []string{"PLAIN=1", "MY_SECRET=s3", "X=1", "HOME=/home/agent", "CAG_RUN_ID="} {
		if !strings.Contains(env, want) {
			t.Errorf("env missing %q: %s", want, env)
		}
	}
	if strings.Contains(env, "ABSENT_SECRET") || strings.Contains(env, "HTTPS_PROXY") {
		t.Errorf("env %s", env)
	}
	if len(f.containers) != 0 {
		t.Errorf("container not removed after Wait")
	}
	if strings.Join(s.Cmd, " ") != "claude -p --strict-mcp-config" {
		t.Errorf("cmd %q", s.Cmd)
	}
}

func TestDockerSandboxPipesExitAndOpenNet(t *testing.T) {
	f := newFakeDaemon(t)
	f.exitCode = 3
	d := fakeSandbox(f, "/src/repo")
	d.Sandbox.Network.Mode = NetOpen
	d.Sandbox.User = "1000:1000"
	p, err := Start(context.Background(), d, nil, CommandOpts{WorkDir: "/src/repo/sub"}, Stdio{})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(p.Stdin(), "abc")
	_ = p.Stdin().Close()
	got, _ := io.ReadAll(p.Stdout())
	err = p.Wait()
	var ee *ContainerExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 3 || ee.Error() != "exit status 3" {
		t.Fatalf("want exit 3, got %v", err)
	}
	if string(got) != "abc" {
		t.Fatalf("stdout %q", got)
	}
	if s := f.created[0]; s.HostConfig.NetworkMode != "bridge" || s.WorkingDir != "/src/repo/sub" {
		t.Errorf("open net / workdir: %q %q", s.HostConfig.NetworkMode, s.WorkingDir)
	}
}

func TestDockerSandboxGatewayAndClone(t *testing.T) {
	f := newFakeDaemon(t)
	f.images[DefaultGatewayImage] = true
	d := fakeSandbox(f, "/src/repo")
	d.GatewayImage = DefaultGatewayImage
	d.Runtime = "runsc"
	d.Sandbox.Workspace.Mode = WorkspaceClone
	d.Sandbox.Network = Network{Mode: NetAllow, Allow: AnthropicHosts}
	d.Routes = []GatewayRoute{AnthropicRoute("sk-real")}

	for range 2 { // second run reuses network and gateway
		p, err := Start(context.Background(), d, []string{"-p"}, CommandOpts{}, Stdio{Stdin: strings.NewReader(""), Stdout: io.Discard})
		if err != nil {
			t.Fatal(err)
		}
		_ = p.Wait()
	}
	var gw, agent []ContainerSpec
	for _, s := range f.created {
		if s.Labels[labelRole] == "gateway" {
			gw = append(gw, s)
		} else {
			agent = append(agent, s)
		}
	}
	if len(gw) != 1 || len(agent) != 2 {
		t.Fatalf("gateway created %d times, agents %d", len(gw), len(agent))
	}
	genv := strings.Join(gw[0].Env, "\n")
	if !strings.Contains(genv, "sk-real") || !strings.Contains(genv, "GATEWAY_ALLOW=api.anthropic.com:443,claude.ai") {
		t.Errorf("gateway env: %s", genv)
	}
	a := agent[0]
	aenv := strings.Join(a.Env, "\n")
	if strings.Contains(aenv, "sk-real") {
		t.Fatal("real key in the agent container env")
	}
	for _, want := range []string{"HTTPS_PROXY=http://gateway:3128", "ANTHROPIC_BASE_URL=http://gateway:3128/r/anthropic", "NO_PROXY=gateway"} {
		if !strings.Contains(aenv, want) {
			t.Errorf("agent env missing %q", want)
		}
	}
	if a.HostConfig.NetworkMode != "sb-net" || a.HostConfig.Runtime != "runsc" {
		t.Errorf("agent net/runtime %q %q", a.HostConfig.NetworkMode, a.HostConfig.Runtime)
	}
	if a.HostConfig.Binds[0] != "/src/repo:"+CloneSource+":ro" || a.Entrypoint[0] != "sh" || a.WorkingDir != agentHome {
		t.Errorf("clone mode: binds %q entry %q wd %q", a.HostConfig.Binds, a.Entrypoint, a.WorkingDir)
	}
	if !f.networks["sb-net"] {
		t.Fatal("network not created")
	}
	if err := d.Down(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.networks["sb-net"] || len(f.containers) != 0 {
		t.Fatalf("Down left %v %v", f.networks, f.containers)
	}
	if err := d.Down(context.Background()); err != nil {
		t.Fatalf("second Down: %v", err)
	}
}

func TestDockerSandboxStop(t *testing.T) {
	f := newFakeDaemon(t)
	d := fakeSandbox(f, "/src/repo")
	pr, _ := io.Pipe() // stdin never ends: only Stop can end the run
	p, err := Start(context.Background(), d, nil, CommandOpts{}, Stdio{Stdin: pr, Stdout: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = p.Wait(); close(done) }()
	p.Stop(50*time.Millisecond, done) // SIGTERM ignored by the fake agent, SIGKILL ends it
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop did not end the run")
	}
}

func TestDockerSandboxConfigErrors(t *testing.T) {
	f := newFakeDaemon(t)
	d := fakeSandbox(f, "/src/repo")
	d.Routes = []GatewayRoute{AnthropicRoute("k")}
	if _, err := Start(context.Background(), d, nil, CommandOpts{}, Stdio{}); !errors.Is(err, ErrSandbox) {
		t.Errorf("routes without allow mode: %v", err)
	}
	d.Sandbox.Network = Network{Mode: NetAllow, Allow: []string{"a.com"}}
	if _, err := Start(context.Background(), d, nil, CommandOpts{}, Stdio{}); !errors.Is(err, ErrSandbox) {
		t.Errorf("no gateway image: %v", err)
	}
	d = fakeSandbox(f, "relative")
	if _, err := Start(context.Background(), d, nil, CommandOpts{}, Stdio{}); !errors.Is(err, ErrSandbox) {
		t.Errorf("bad spec: %v", err)
	}
	if err := d.Down(context.Background()); !errors.Is(err, ErrSandbox) {
		t.Errorf("Down bad spec: %v", err)
	}
	d = fakeSandbox(f, "/src/repo")
	f.failCreate = true
	if _, err := Start(context.Background(), d, nil, CommandOpts{}, Stdio{}); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("create failure: %v", err)
	}
	d.Sandbox.Image = "missing:1"
	f.pullErr = true
	if err := d.Up(context.Background()); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Errorf("pull failure: %v", err)
	}
	if d.Command(context.Background(), nil, CommandOpts{}) == nil {
		t.Error("Command must return a command")
	}
}

func TestEngineBasics(t *testing.T) {
	f := newFakeDaemon(t)
	e := f.engine()
	ctx := context.Background()
	if err := e.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.EnsureImage(ctx, "alpine:3"); err != nil || !f.images["alpine:3"] {
		t.Fatalf("pull: %v", err)
	}
	if err := e.PullImage(ctx, "registry:5000/x"); err != nil || !f.images["registry:5000/x:latest"] {
		t.Fatalf("pull default tag: %v %v", err, f.images)
	}
	id1, err := e.CreateNetwork(ctx, NetworkSpec{Name: "n"})
	if err != nil {
		t.Fatal(err)
	}
	id2, err := e.CreateNetwork(ctx, NetworkSpec{Name: "n"})
	if err != nil || id1 != id2 {
		t.Fatalf("existing network: %q %q %v", id1, id2, err)
	}
	if err := e.RemoveNetwork(ctx, "n"); err != nil {
		t.Fatal(err)
	}
	if err := e.RemoveNetwork(ctx, "n"); err != nil {
		t.Fatalf("missing network: %v", err)
	}
	if err := e.KillContainer(ctx, "nope", "SIGTERM"); err != nil {
		t.Fatalf("kill missing: %v", err)
	}
	if err := e.RemoveContainer(ctx, "nope"); err != nil {
		t.Fatalf("remove missing: %v", err)
	}
	if _, err := e.WaitContainer(ctx, "nope", ""); !IsNotFound(err) {
		t.Fatalf("wait missing: %v", err)
	}
	if _, err := e.Attach(ctx, "nope", nil, nil); err == nil {
		t.Fatal("attach missing must fail")
	}
	var ee *EngineError
	err = e.StartContainer(ctx, "nope")
	if !errors.As(err, &ee) || ee.Status != 404 || !strings.Contains(ee.Error(), "no such container") {
		t.Fatalf("start missing: %v", err)
	}
	if err := (Engine{Socket: "/nonexistent.sock"}).Ping(ctx); err == nil {
		t.Fatal("ping a missing socket must fail")
	}
	if _, err := (Engine{Socket: "/nonexistent.sock"}).Attach(ctx, "x", nil, nil); err == nil {
		t.Fatal("attach a missing socket must fail")
	}
	if (Engine{APIVersion: "1.44"}).path("/x") != "/v1.44/x" {
		t.Fatal("api version path")
	}
}

func TestEngineSocketDefault(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix:///tmp/from-env.sock")
	if got := (Engine{}).socket(); got != "/tmp/from-env.sock" {
		t.Fatalf("DOCKER_HOST: %q", got)
	}
	t.Setenv("DOCKER_HOST", "tcp://1.2.3.4:2375")
	t.Setenv("HOME", t.TempDir())
	if got := (Engine{}).socket(); got != "/var/run/docker.sock" {
		t.Fatalf("fallback: %q", got)
	}
	if got := (Engine{Socket: "/s"}).socket(); got != "/s" {
		t.Fatalf("explicit: %q", got)
	}
}

func TestDemux(t *testing.T) {
	var out, errb strings.Builder
	frame := func(s byte, b string) []byte {
		h := make([]byte, 8)
		h[0] = s
		binary.BigEndian.PutUint32(h[4:], uint32(len(b)))
		return append(h, b...)
	}
	in := append(append(append(frame(1, "a"), frame(2, "b")...), frame(9, "z")...), frame(1, "c")...)
	if err := demux(bufio.NewReader(strings.NewReader(string(in))), &out, &errb); err != nil {
		t.Fatal(err)
	}
	if out.String() != "ac" || errb.String() != "b" {
		t.Fatalf("demux %q %q", out.String(), errb.String())
	}
	if err := demux(strings.NewReader(string(frame(1, "abc")[:10])), nil, nil); err == nil {
		t.Fatal("short frame must error")
	}
	if err := demux(strings.NewReader("\x01\x00\x00"), nil, nil); err == nil {
		t.Fatal("short header must error")
	}
}

func TestGatewayURL(t *testing.T) {
	if GatewayURL("mcp") != "http://gateway:3128/r/mcp" {
		t.Fatal(GatewayURL("mcp"))
	}
}
