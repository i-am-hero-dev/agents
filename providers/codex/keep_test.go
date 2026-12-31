package codex

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
)

// keepDaemon is an app-server with one thread whose turn runs. It reports the
// turns it was told to interrupt and sends a text delta when asked to.
type keepDaemon struct {
	socket      string
	delta       chan struct{}
	interrupted chan string
	started     chan struct{} // a turn/start came
	// endBeforeSteer: the turn is over when a steer arrives, and it is refused.
	endBeforeSteer bool
	// endAfterRefusal sends the turn's end after the refusal of the steer, not before it.
	endAfterRefusal bool
	// askAfterDelta follows a delta with a request that the session would refuse.
	askAfterDelta bool
	answered      chan struct{} // the session replied to such a request
	silent        string        // a method whose first request gets no reply
	mute          chan struct{}
	deltaOnSilent bool // that method brings a delta instead
	idle          bool // the thread has no running turn
	// deltaBeforeEnd: output comes between the refusal of a steer and the turn's end.
	deltaBeforeEnd bool
	steered        chan struct{} // a turn/steer came
	late           string        // a method whose first request is answered only after release
	refuse         bool          // and that answer is an error
	once           chan struct{}
	release        chan struct{}
	unsubscribed   chan struct{} // a thread/unsubscribe came
}

func startKeepDaemon(t *testing.T, opts ...func(*keepDaemon)) keepDaemon {
	t.Helper()
	dir, err := os.MkdirTemp("", "codex-keep-") // a socket path must be short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	d := keepDaemon{socket: filepath.Join(dir, "s"), delta: make(chan struct{}, 1), interrupted: make(chan string, 2), started: make(chan struct{}, 2), answered: make(chan struct{}, 2), mute: make(chan struct{}, 1), steered: make(chan struct{}, 2), release: make(chan struct{}), once: make(chan struct{}, 1), unsubscribed: make(chan struct{}, 4)}
	d.once <- struct{}{}
	d.mute <- struct{}{}
	for _, o := range opts {
		o(&d)
	}
	listener, err := net.Listen("unix", d.socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go d.serve(conn)
		}
	}()
	return d
}

func (d keepDaemon) serve(conn net.Conn) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		return
	}
	digest := sha1.Sum([]byte(req.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+
		base64.StdEncoding.EncodeToString(digest[:])+"\r\n\r\n")
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = conn.Write(append(binary.BigEndian.AppendUint16([]byte{0x81, 126}, uint16(len(b))), b...))
	}
	requests := make(chan map[string]any)
	go func() {
		defer close(requests)
		for {
			m, err := readClientFrame(reader)
			if err != nil {
				return
			}
			requests <- m
		}
	}()
	var held map[string]any // the reply that waits for release
	var release chan struct{}
	reply := func(v map[string]any, method any) {
		if method == d.late && len(d.once) > 0 {
			<-d.once
			if d.refuse {
				v = map[string]any{"id": v["id"], "error": map[string]any{"code": -32600, "message": "refused"}}
			}
			held, release = v, d.release
			return
		}
		send(v)
	}
	for {
		select {
		case <-release:
			send(held)
			release = nil
		case <-d.delta:
			send(map[string]any{"method": "item/agentMessage/delta", "params": map[string]any{"threadId": "thread", "turnId": "turn", "itemId": "i", "delta": "x"}})
			if d.askAfterDelta {
				send(map[string]any{"id": 900, "method": "item/tool/call", "params": map[string]any{"threadId": "thread"}})
			}
		case m, open := <-requests:
			if !open {
				return
			}
			if m["id"] == nil {
				continue
			}
			if m["method"] == nil {
				d.answered <- struct{}{}
				continue
			}
			if m["method"] == d.silent && len(d.mute) > 0 {
				<-d.mute
				if d.deltaOnSilent {
					d.delta <- struct{}{}
				}
				continue
			}
			result := map[string]any{}
			switch m["method"] {
			case "thread/unsubscribe":
				d.unsubscribed <- struct{}{}
			case "thread/resume":
				turns := []any{map[string]any{"id": "turn", "status": "inProgress"}}
				if d.idle {
					turns = nil
				}
				result["thread"] = map[string]any{"id": "thread", "turns": turns}
			case "turn/steer":
				d.steered <- struct{}{}
				if d.endBeforeSteer || d.endAfterRefusal {
					end := map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": "thread", "turn": map[string]any{"id": "turn", "status": "completed"}}}
					if d.endBeforeSteer {
						send(end)
					}
					send(map[string]any{"id": m["id"], "error": map[string]any{"code": -32600, "message": "no active turn to steer"}})
					if d.endAfterRefusal {
						if d.deltaBeforeEnd {
							send(map[string]any{"method": "item/agentMessage/delta", "params": map[string]any{"threadId": "thread", "turnId": "turn", "itemId": "i", "delta": "x"}})
						} else {
							time.Sleep(100 * time.Millisecond)
						}
						send(end)
					}
					continue
				}
			case "turn/start":
				d.started <- struct{}{}
				result["turn"] = map[string]any{"id": "next"}
			case "turn/interrupt":
				d.interrupted <- m["params"].(map[string]any)["turnId"].(string)
			}
			reply(map[string]any{"id": m["id"], "result": result}, m["method"])
			if m["method"] != d.late && (m["method"] == "turn/interrupt" || m["method"] == "turn/start") {
				// A turn ends at once, so that Close does not wait for it.
				id := "turn"
				if m["method"] == "turn/start" {
					id = "next"
				}
				send(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": "thread", "turn": map[string]any{"id": id, "status": "completed"}}})
			}
		}
	}
}

// readClientFrame reads one masked frame of a short message.
func readClientFrame(r io.Reader) (map[string]any, error) {
	var header [2]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}
	size := int(header[1] & 127)
	if size == 126 {
		var n uint16
		if err := binary.Read(r, binary.BigEndian, &n); err != nil {
			return nil, err
		}
		size = int(n)
	}
	data := make([]byte, 4+size)
	if _, err := io.ReadFull(r, data); err != nil {
		return nil, err
	}
	for i := range data[4:] {
		data[4+i] ^= data[i%4]
	}
	var m map[string]any
	return m, json.Unmarshal(data[4:], &m)
}

// The hook keeps the events of the attach and then fails from keep on.
func TestSessionEndsWhenAnEventCannotBeKept(t *testing.T) {
	for name, test := range map[string]struct {
		keep      int // events that the hook takes
		dropFirst bool
	}{
		"while attaching to a running turn": {keep: 0},
		"during the turn":                   {keep: 2},
		"with the connection gone":          {keep: 2, dropFirst: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			d := startKeepDaemon(t, func(d *keepDaemon) { d.askAfterDelta = true })
			calls := 0
			var s *Session
			s, err := Open(Config{ID: "test", Cwd: t.TempDir(), Socket: d.socket, ThreadID: "thread", KeepPatience: 50 * time.Millisecond,
				Keep: func(context.Context, agent.Event) error {
					if calls++; calls <= test.keep {
						return nil
					}
					if test.dropFirst {
						_ = s.rpc.s.Close() // s.mu is held: the hook runs under it
					}
					return errors.New("disk full")
				}})
			if err != nil {
				t.Fatal(err)
			}
			err = s.Attach(ctx)
			if test.keep == 0 {
				if !errors.Is(err, agent.ErrNotKept) {
					t.Fatalf("attach = %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			} else {
				s.ops.Lock() // keeps the connection open: the request behind the delta could be answered
				d.delta <- struct{}{}
				select {
				case <-d.answered:
					t.Error("a request was dispatched after the loss")
				case <-time.After(200 * time.Millisecond):
				}
				s.ops.Unlock()
			}
			select {
			case turn := <-d.interrupted:
				if turn != "turn" {
					t.Fatalf("interrupted %q", turn)
				}
			case <-ctx.Done():
				t.Fatal("the turn was not interrupted")
			}
			if err := s.Send(ctx, "more"); !errors.Is(err, agent.ErrNotKept) {
				t.Fatalf("Send after the loss = %v", err)
			}
			if s.State() != agent.StateFailed || s.Log().Last() != int64(test.keep) {
				t.Fatalf("state %s, shown %d events", s.State(), s.Log().Last())
			}
			if err := s.Close(); !errors.Is(err, agent.ErrNotKept) {
				t.Fatalf("Close = %v", err)
			}
		})
	}
}
