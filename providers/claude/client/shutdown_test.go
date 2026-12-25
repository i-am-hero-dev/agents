package client

import (
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/i-am-hero-dev/agents/transport"
)

type shutdownProcess struct {
	transport.Process
	done  chan struct{}
	grace time.Duration
}

func (p *shutdownProcess) Stop(grace time.Duration, _ <-chan struct{}) {
	p.grace = grace
	close(p.done)
}

func TestShutdownIntervals(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cfg         Config
		exit, grace time.Duration
	}{
		{"defaults", Config{}, 5 * time.Second, 2 * time.Second},
		{"custom", Config{ExitWait: time.Millisecond, TerminateGrace: 10 * time.Second}, time.Millisecond, 10 * time.Second},
		{"negative", Config{ExitWait: -1, TerminateGrace: -1}, 5 * time.Second, 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := &shutdownProcess{done: make(chan struct{})}
				r, w := io.Pipe()
				defer r.Close()
				c := &Client{cfg: tc.cfg, proc: p, done: p.done, stdin: w, closing: make(chan struct{}), baseCancel: func() {}}
				start := time.Now()
				if err := c.Close(); err != nil {
					t.Fatal(err)
				}
				if elapsed := time.Since(start); elapsed != tc.exit || p.grace != tc.grace {
					t.Fatalf("exit/grace = %v/%v, want %v/%v", elapsed, p.grace, tc.exit, tc.grace)
				}
			})
		})
	}
}
