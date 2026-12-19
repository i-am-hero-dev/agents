package gateway

import (
	"bufio"
	"context"
	"net"
	"strconv"
	"testing"
	"time"
)

func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				line, _ := bufio.NewReader(c).ReadString('\n')
				_, _ = c.Write([]byte("echo " + line))
			}()
		}
	}()
	return ln.Addr().String()
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return p
}

func TestServeForwards_PipesToTheTarget(t *testing.T) {
	target := echoServer(t)
	port := freePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		errc <- ServeForwards(ctx, []Forward{{Name: "db", Port: port, Target: target}}, nil, time.Second)
	}()
	var c net.Conn
	var err error
	for i := 0; i < 50; i++ {
		if c, err = net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(port)); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	_, _ = c.Write([]byte("ping\n"))
	got, _ := bufio.NewReader(c).ReadString('\n')
	_ = c.Close()
	if got != "echo ping\n" {
		t.Fatalf("got %q", got)
	}
	cancel()
	if err := <-errc; err != context.Canceled {
		t.Fatalf("ServeForwards returned %v", err)
	}
	if _, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), 200*time.Millisecond); err == nil {
		t.Fatal("the port still listens after ctx ended")
	}
}

func TestCheckForwards_RefusesBadConfig(t *testing.T) {
	for name, fs := range map[string][]Forward{
		"bad name":     {{Name: "DB", Port: 1, Target: "h:1"}},
		"dup name":     {{Name: "a", Port: 1, Target: "h:1"}, {Name: "a", Port: 2, Target: "h:1"}},
		"dup port":     {{Name: "a", Port: 1, Target: "h:1"}, {Name: "b", Port: 1, Target: "h:1"}},
		"port range":   {{Name: "a", Port: 70000, Target: "h:1"}},
		"no host":      {{Name: "a", Port: 1, Target: ":1"}},
		"bad target":   {{Name: "a", Port: 1, Target: "h"}},
		"target range": {{Name: "a", Port: 1, Target: "h:0"}},
	} {
		if CheckForwards(fs) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := CheckForwards([]Forward{{Name: "mongo", Port: 27017, Target: "10.0.0.1:55013"}}); err != nil {
		t.Fatal(err)
	}
}
