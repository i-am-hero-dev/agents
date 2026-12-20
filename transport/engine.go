package transport

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Engine is a minimal Docker Engine API client over the daemon's unix socket,
// written on net/http so the SDK takes no Docker dependency. It covers what a
// sandbox needs: images, networks, and the container lifecycle with an
// attached stdio stream. Works with Docker Desktop, OrbStack, colima and
// Podman's Docker-compatible socket.
type Engine struct {
	// Socket is the daemon socket path. Empty: DOCKER_HOST (unix:// only),
	// then ~/.docker/run/docker.sock, then /var/run/docker.sock.
	Socket string
	// APIVersion pins the API, e.g. "1.44". Empty uses the daemon default.
	APIVersion string
}

// EngineError is a non-2xx answer from the daemon.
type EngineError struct {
	Status  int
	Message string
}

func (e *EngineError) Error() string {
	return fmt.Sprintf("docker engine: %d %s", e.Status, e.Message)
}

// IsNotFound reports whether err is an EngineError 404.
func IsNotFound(err error) bool {
	var ee *EngineError
	return errors.As(err, &ee) && ee.Status == http.StatusNotFound
}

func (e Engine) socket() string {
	if e.Socket != "" {
		return e.Socket
	}
	if h, ok := strings.CutPrefix(os.Getenv("DOCKER_HOST"), "unix://"); ok && h != "" {
		return h
	}
	if home, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(home, ".docker", "run", "docker.sock")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return "/var/run/docker.sock"
}

func (e Engine) dial(ctx context.Context) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", e.socket())
}

func (e Engine) client() *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return e.dial(ctx) },
	}}
}

func (e Engine) path(p string) string {
	if e.APIVersion != "" {
		return "/v" + e.APIVersion + p
	}
	return p
}

// do sends one request; body is JSON-encoded when non-nil, out is decoded
// from a 2xx JSON answer when non-nil.
func (e Engine) do(ctx context.Context, method, p string, q url.Values, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	u := "http://docker" + e.path(p)
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := e.client().Do(req)
	if err != nil {
		return fmt.Errorf("docker engine %s %s: %w", method, p, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		var m struct {
			Message string `json:"message"`
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if json.Unmarshal(raw, &m) != nil || m.Message == "" {
			m.Message = strings.TrimSpace(string(raw))
		}
		return &EngineError{Status: resp.StatusCode, Message: m.Message}
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// Ping checks the daemon answers.
func (e Engine) Ping(ctx context.Context) error {
	return e.do(ctx, http.MethodGet, "/_ping", nil, nil, nil)
}

// ImageExists reports whether the image is present locally.
func (e Engine) ImageExists(ctx context.Context, ref string) (bool, error) {
	err := e.do(ctx, http.MethodGet, "/images/"+ref+"/json", nil, nil, &struct{}{})
	if IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// PullImage pulls ref (e.g. "alpine:3.20") and waits for the pull to end.
func (e Engine) PullImage(ctx context.Context, ref string) error {
	name, tag := ref, "latest"
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		name, tag = ref[:i], ref[i+1:]
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"http://docker"+e.path("/images/create")+"?"+url.Values{"fromImage": {name}, "tag": {tag}}.Encode(), nil)
	if err != nil {
		return err
	}
	resp, err := e.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return &EngineError{Status: resp.StatusCode, Message: strings.TrimSpace(string(raw))}
	}
	// The pull streams JSON progress; an error arrives as {"error": "..."}.
	dec := json.NewDecoder(resp.Body)
	for {
		var m struct {
			Error string `json:"error"`
		}
		if err := dec.Decode(&m); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		if m.Error != "" {
			return fmt.Errorf("pull %s: %s", ref, m.Error)
		}
	}
}

// EnsureImage pulls ref when it is not present.
func (e Engine) EnsureImage(ctx context.Context, ref string) error {
	ok, err := e.ImageExists(ctx, ref)
	if err != nil || ok {
		return err
	}
	return e.PullImage(ctx, ref)
}

// NetworkSpec is the part of POST /networks/create a sandbox uses.
type NetworkSpec struct {
	Name     string            `json:"Name"`
	Internal bool              `json:"Internal"` // no route to the outside
	Labels   map[string]string `json:"Labels,omitempty"`
}

// CreateNetwork creates a bridge network and returns its id; an existing
// network of the same name is returned as is.
func (e Engine) CreateNetwork(ctx context.Context, n NetworkSpec) (string, error) {
	var out struct{ ID string }
	body := struct {
		NetworkSpec
		Driver         string `json:"Driver"`
		CheckDuplicate bool   `json:"CheckDuplicate"`
	}{n, "bridge", true}
	err := e.do(ctx, http.MethodPost, "/networks/create", nil, body, &out)
	var ee *EngineError
	if errors.As(err, &ee) && ee.Status == http.StatusConflict {
		var cur struct{ ID string }
		if err := e.do(ctx, http.MethodGet, "/networks/"+n.Name, nil, nil, &cur); err != nil {
			return "", err
		}
		return cur.ID, nil
	}
	return out.ID, err
}

// RemoveNetwork deletes a network; a missing one is not an error.
func (e Engine) RemoveNetwork(ctx context.Context, name string) error {
	if err := e.do(ctx, http.MethodDelete, "/networks/"+name, nil, nil, nil); err != nil && !IsNotFound(err) {
		return err
	}
	return nil
}

// ConnectNetwork attaches a container to a network (with optional aliases).
func (e Engine) ConnectNetwork(ctx context.Context, network, container string, aliases ...string) error {
	body := map[string]any{"Container": container}
	if len(aliases) > 0 {
		body["EndpointConfig"] = map[string]any{"Aliases": aliases}
	}
	return e.do(ctx, http.MethodPost, "/networks/"+network+"/connect", nil, body, nil)
}

// ContainerSpec is the subset of the container create body a sandbox needs.
// Field names follow the Engine API exactly.
type ContainerSpec struct {
	Image        string            `json:"Image"`
	Cmd          []string          `json:"Cmd,omitempty"`
	Entrypoint   []string          `json:"Entrypoint,omitempty"`
	Env          []string          `json:"Env,omitempty"`
	User         string            `json:"User,omitempty"`
	WorkingDir   string            `json:"WorkingDir,omitempty"`
	Labels       map[string]string `json:"Labels,omitempty"`
	OpenStdin    bool              `json:"OpenStdin"`
	StdinOnce    bool              `json:"StdinOnce"`
	AttachStdin  bool              `json:"AttachStdin"`
	AttachStdout bool              `json:"AttachStdout"`
	AttachStderr bool              `json:"AttachStderr"`
	HostConfig   HostConfig        `json:"HostConfig"`
}

// HostConfig is the isolation part of a container.
type HostConfig struct {
	Binds          []string          `json:"Binds,omitempty"` // "host:ctr[:ro]"
	Tmpfs          map[string]string `json:"Tmpfs,omitempty"`
	ReadonlyRootfs bool              `json:"ReadonlyRootfs"`
	CapDrop        []string          `json:"CapDrop,omitempty"`
	SecurityOpt    []string          `json:"SecurityOpt,omitempty"`
	NetworkMode    string            `json:"NetworkMode,omitempty"`
	NanoCPUs       int64             `json:"NanoCpus,omitempty"`
	Memory         int64             `json:"Memory,omitempty"`
	MemorySwap     int64             `json:"MemorySwap,omitempty"`
	PidsLimit      int64             `json:"PidsLimit,omitempty"`
	Init           bool              `json:"Init"`
	Runtime        string            `json:"Runtime,omitempty"`
	AutoRemove     bool              `json:"AutoRemove"`
}

// CreateContainer creates (does not start) a container named name.
func (e Engine) CreateContainer(ctx context.Context, name string, s ContainerSpec) (string, error) {
	var out struct{ Id string } //nolint:revive // Engine API field name
	q := url.Values{}
	if name != "" {
		q.Set("name", name)
	}
	if err := e.do(ctx, http.MethodPost, "/containers/create", q, s, &out); err != nil {
		return "", err
	}
	return out.Id, nil
}

// StartContainer starts a created container.
func (e Engine) StartContainer(ctx context.Context, id string) error {
	return e.do(ctx, http.MethodPost, "/containers/"+id+"/start", nil, nil, nil)
}

// KillContainer sends a signal (e.g. "SIGTERM", "SIGKILL"). A container that
// is gone or not running is not an error.
func (e Engine) KillContainer(ctx context.Context, id, signal string) error {
	err := e.do(ctx, http.MethodPost, "/containers/"+id+"/kill", url.Values{"signal": {signal}}, nil, nil)
	var ee *EngineError
	if errors.As(err, &ee) && (ee.Status == http.StatusNotFound || ee.Status == http.StatusConflict) {
		return nil
	}
	return err
}

// RemoveContainer force-removes a container and its anonymous volumes; a
// missing one is not an error.
func (e Engine) RemoveContainer(ctx context.Context, id string) error {
	err := e.do(ctx, http.MethodDelete, "/containers/"+id, url.Values{"force": {"1"}, "v": {"1"}}, nil, nil)
	if IsNotFound(err) {
		return nil
	}
	var ee *EngineError
	if errors.As(err, &ee) && ee.Status == http.StatusConflict && strings.Contains(ee.Message, "in progress") {
		return nil // AutoRemove already removing it
	}
	return err
}

// ContainerExitError is a non-zero container exit; ExitCode matches
// exec.ExitError so callers can treat both the same.
type ContainerExitError struct{ Code int }

func (e *ContainerExitError) Error() string { return fmt.Sprintf("exit status %d", e.Code) }
func (e *ContainerExitError) ExitCode() int { return e.Code }

// WaitContainer blocks until the container stops and returns its exit code.
// condition "next-exit" must be used when waiting is set up before start.
func (e Engine) WaitContainer(ctx context.Context, id, condition string) (int, error) {
	var out struct {
		StatusCode int
		Error      *struct{ Message string }
	}
	q := url.Values{}
	if condition != "" {
		q.Set("condition", condition)
	}
	if err := e.do(ctx, http.MethodPost, "/containers/"+id+"/wait", q, nil, &out); err != nil {
		return -1, err
	}
	if out.Error != nil && out.Error.Message != "" {
		return out.StatusCode, errors.New(out.Error.Message)
	}
	return out.StatusCode, nil
}

// ListContainers returns the ids of containers (running or not) carrying all
// the given labels.
func (e Engine) ListContainers(ctx context.Context, labels map[string]string) ([]string, error) {
	out, err := e.containers(ctx, labels)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(out))
	for _, c := range out {
		ids = append(ids, c.ID)
	}
	return ids, nil
}

type containerSummary struct {
	ID    string `json:"Id"`
	State string
}

func (e Engine) containers(ctx context.Context, labels map[string]string) ([]containerSummary, error) {
	var f []string
	for k, v := range labels {
		f = append(f, k+"="+v)
	}
	filters, _ := json.Marshal(map[string][]string{"label": f})
	var out []containerSummary
	if err := e.do(ctx, http.MethodGet, "/containers/json", url.Values{"all": {"1"}, "filters": {string(filters)}}, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// Attach opens the container's stdio stream (before start, so no output is
// lost). Writes go to the container's stdin; CloseWrite ends stdin. Output is
// demultiplexed into stdout and stderr until the stream ends; the returned
// channel closes when copying is done.
func (e Engine) Attach(ctx context.Context, id string, stdout, stderr io.Writer) (*AttachConn, error) {
	conn, err := e.dial(ctx)
	if err != nil {
		return nil, fmt.Errorf("docker engine attach: %w", err)
	}
	q := url.Values{"stream": {"1"}, "stdin": {"1"}, "stdout": {"1"}, "stderr": {"1"}}
	req := "POST " + e.path("/containers/"+id+"/attach") + "?" + q.Encode() + " HTTP/1.1\r\n" +
		"Host: docker\r\nConnection: Upgrade\r\nUpgrade: tcp\r\nContent-Length: 0\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		_ = conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("docker engine attach: %w", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols && resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		_ = conn.Close()
		return nil, &EngineError{Status: resp.StatusCode, Message: strings.TrimSpace(string(raw))}
	}
	a := &AttachConn{conn: conn, done: make(chan struct{})}
	go func() {
		defer close(a.done)
		a.err = demux(br, stdout, stderr)
	}()
	return a, nil
}

// AttachConn is an attached stdio stream.
type AttachConn struct {
	conn net.Conn
	done chan struct{}
	err  error
}

// Write sends bytes to the container's stdin.
func (a *AttachConn) Write(p []byte) (int, error) { return a.conn.Write(p) }

// CloseWrite ends the container's stdin (the container was created with
// StdinOnce, so it sees EOF).
func (a *AttachConn) CloseWrite() error {
	if cw, ok := a.conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// Done closes when the output stream has ended and been copied.
func (a *AttachConn) Done() <-chan struct{} { return a.done }

// Err is the copy error, valid after Done.
func (a *AttachConn) Err() error { return a.err }

// Close tears the stream down.
func (a *AttachConn) Close() error { return a.conn.Close() }

// demux splits Docker's multiplexed stream (8-byte header: stream id, 3 zero
// bytes, big-endian length) into stdout (1) and stderr (2). Stdin echo (0) is
// dropped. A nil writer discards.
func demux(r io.Reader, stdout, stderr io.Writer) error {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	var hdr [8]byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if err == io.EOF || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		n := int64(binary.BigEndian.Uint32(hdr[4:]))
		var w io.Writer
		switch hdr[0] {
		case 1:
			w = stdout
		case 2:
			w = stderr
		default:
			w = io.Discard
		}
		if _, err := io.CopyN(w, r, n); err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
	}
}

// engineTimeout bounds a single control call (create, start, kill, remove).
const engineTimeout = 30 * time.Second
