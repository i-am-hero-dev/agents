package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"regexp"
	"strconv"
	"sync"
	"time"
)

// Forward is a plain TCP pipe through the gateway: the gateway listens on
// Port (on every address it has, so the sandbox side reaches it at the
// gateway's IP) and copies bytes to and from Target. It is how an agent on
// a no-route network reaches a named non-HTTP service, e.g. a test
// database on the host. The caller (the host) names the target; the agent
// can only use the forward, never choose where it goes.
type Forward struct {
	Name   string `json:"name"`   // [a-z0-9-]+, e.g. "mongo"; for logs and env names
	Port   int    `json:"port"`   // port the gateway listens on, 1-65535
	Target string `json:"target"` // host:port the gateway dials, e.g. "10.0.0.1:55013"
}

var forwardName = regexp.MustCompile(`^[a-z0-9-]{1,36}$`)

// CheckForwards validates forwards: names and ports unique and well formed,
// every target a host:port.
func CheckForwards(fs []Forward) error {
	names, ports := map[string]bool{}, map[int]bool{}
	for _, f := range fs {
		if !forwardName.MatchString(f.Name) || names[f.Name] {
			return fmt.Errorf("%w: forward name %q is bad or used twice", ErrConfig, f.Name)
		}
		if f.Port < 1 || f.Port > 65535 || ports[f.Port] {
			return fmt.Errorf("%w: forward %q: port %d is out of range or used twice", ErrConfig, f.Name, f.Port)
		}
		host, port, err := net.SplitHostPort(f.Target)
		if err != nil || host == "" {
			return fmt.Errorf("%w: forward %q: target %q is not host:port", ErrConfig, f.Name, f.Target)
		}
		if p, perr := strconv.Atoi(port); perr != nil || p < 1 || p > 65535 {
			return fmt.Errorf("%w: forward %q: target port %q", ErrConfig, f.Name, port)
		}
		names[f.Name], ports[f.Port] = true, true
	}
	return nil
}

// ServeForwards listens for every forward and pipes connections until ctx
// ends. It returns at once with an error if a forward is invalid or its
// port cannot be bound; otherwise it blocks and returns ctx.Err().
func ServeForwards(ctx context.Context, fs []Forward, log *slog.Logger, dial time.Duration) error {
	if err := CheckForwards(fs); err != nil {
		return err
	}
	if log == nil {
		log = slog.Default()
	}
	if dial <= 0 {
		dial = 10 * time.Second
	}
	var lns []net.Listener
	for _, f := range fs {
		ln, err := net.Listen("tcp", ":"+strconv.Itoa(f.Port))
		if err != nil {
			for _, l := range lns {
				_ = l.Close()
			}
			return fmt.Errorf("forward %q: %w", f.Name, err)
		}
		lns = append(lns, ln)
	}
	var wg sync.WaitGroup
	for i, f := range fs {
		wg.Add(1)
		go func(ln net.Listener, f Forward) {
			defer wg.Done()
			acceptLoop(ctx, ln, f, log, dial)
		}(lns[i], f)
	}
	<-ctx.Done()
	for _, l := range lns {
		_ = l.Close()
	}
	wg.Wait()
	return ctx.Err()
}

func acceptLoop(ctx context.Context, ln net.Listener, f Forward, log *slog.Logger, dial time.Duration) {
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, net.ErrClosed) {
				log.Warn("forward accept", "forward", f.Name, "err", err)
			}
			return
		}
		go pipe(ctx, c, f, log, dial)
	}
}

// pipe copies both ways until either side closes.
func pipe(ctx context.Context, in net.Conn, f Forward, log *slog.Logger, dial time.Duration) {
	defer in.Close()
	d := net.Dialer{Timeout: dial}
	out, err := d.DialContext(ctx, "tcp", f.Target)
	if err != nil {
		log.Warn("forward dial", "forward", f.Name, "err", err)
		return
	}
	defer out.Close()
	log.Info("forward", "forward", f.Name, "from", in.RemoteAddr().String())
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		if tc, ok := dst.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		done <- struct{}{}
	}
	go cp(out, in)
	go cp(in, out)
	<-done
	<-done
}
