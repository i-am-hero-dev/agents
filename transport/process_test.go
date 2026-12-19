package transport

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

type fakeProc struct{ stopped bool }

func (f *fakeProc) Stdin() io.WriteCloser               { return nil }
func (f *fakeProc) Stdout() io.Reader                   { return strings.NewReader("") }
func (f *fakeProc) Wait() error                         { return nil }
func (f *fakeProc) State() *os.ProcessState             { return nil }
func (f *fakeProc) Stop(time.Duration, <-chan struct{}) { f.stopped = true }

type fakeStarter struct {
	Local
	got []string
}

func (s *fakeStarter) Start(_ context.Context, args []string, _ CommandOpts, _ Stdio) (Process, error) {
	s.got = args
	return &fakeProc{}, nil
}

func TestStartUsesStarter(t *testing.T) {
	s := &fakeStarter{}
	p, err := Start(context.Background(), s, []string{"-p"}, CommandOpts{}, Stdio{})
	if err != nil || len(s.got) != 1 {
		t.Fatalf("Starter not used: %v %q", err, s.got)
	}
	if _, ok := p.(*fakeProc); !ok {
		t.Fatalf("got %T", p)
	}
}

func TestStartExecPipes(t *testing.T) {
	p, err := Start(context.Background(), Local{Binary: "cat"}, nil, CommandOpts{}, Stdio{})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(p.Stdin(), "hello")
	_ = p.Stdin().Close()
	out, _ := io.ReadAll(p.Stdout())
	if err := p.Wait(); err != nil || string(out) != "hello" {
		t.Fatalf("cat via pipes: %q %v", out, err)
	}
	if p.State() == nil || !p.State().Exited() {
		t.Fatal("no process state")
	}
}

func TestStartExecStopAndMissingBinary(t *testing.T) {
	p, err := Start(context.Background(), Local{Binary: "sleep"}, []string{"30"}, CommandOpts{},
		Stdio{Stdin: strings.NewReader(""), Stdout: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if p.Stdin() != nil || p.Stdout() != nil {
		t.Fatal("pipes made although Stdio was set")
	}
	done := make(chan struct{})
	go func() { _ = p.Wait(); close(done) }()
	p.Stop(time.Second, done)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not end the process")
	}
	if _, err := Start(context.Background(), Local{Binary: "/nonexistent/claude"}, nil, CommandOpts{}, Stdio{}); err == nil {
		t.Fatal("want error for a missing binary")
	}
}
