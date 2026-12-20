package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSocketReadsFrames(t *testing.T) {
	for _, tc := range []struct {
		name    string
		frames  []byte
		want    string
		wantErr error
	}{
		{"text", []byte{0x81, 1, 'a'}, "a", nil},
		{"fragmented", []byte{1, 1, 'a', 0x8a, 0, 0x80, 1, 'b'}, "ab", nil},
		{"extended", []byte{0x81, 126, 0, 1, 'a'}, "a", nil},
		{"long", []byte{0x81, 127, 0, 0, 0, 0, 0, 0, 0, 1, 'a'}, "a", nil},
		{"masked", []byte{0x81, 0x80}, "", errors.New("codex: invalid WebSocket frame")},
		{"reserved bit", []byte{0xc1, 0}, "", errors.New("codex: invalid WebSocket frame")},
		{"fragmented control", []byte{0x09, 0}, "", errors.New("codex: invalid WebSocket frame")},
		{"unexpected continuation", []byte{0x80, 0}, "", errors.New("codex: invalid WebSocket continuation")},
		{"size limit", []byte{0x81, 127, 0, 0, 0, 0, 2, 0, 0, 0}, "", errors.New("codex: WebSocket message exceeds limit")},
		{"unknown opcode", []byte{0x83, 0}, "", errors.New("codex: unsupported WebSocket opcode")},
		{"truncated length", []byte{0x81, 126, 1}, "", io.ErrUnexpectedEOF},
		{"truncated long length", []byte{0x81, 127, 1}, "", io.ErrUnexpectedEOF},
		{"truncated body", []byte{0x81, 2, 1}, "", io.ErrUnexpectedEOF},
		{"close", []byte{0x88, 0}, "", io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &socket{reader: bufio.NewReader(bytes.NewReader(tc.frames))}
			got, err := s.read()
			if !sameError(err, tc.wantErr) || string(got) != tc.want {
				t.Fatalf("read = %q, %v, want %q, %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func sameError(a, b error) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Error() == b.Error()
}

func TestSocketPong(t *testing.T) {
	client, peer := net.Pipe()
	defer client.Close()
	defer peer.Close()
	_ = peer.SetDeadline(time.Now().Add(time.Second))
	s := &socket{Conn: client, reader: bufio.NewReader(client)}
	done := make(chan error, 1)
	go func() { _, err := s.read(); done <- err }()
	if _, err := peer.Write([]byte{0x89, 1, '!'}); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 7)
	if _, err := io.ReadFull(peer, got); err != nil {
		t.Fatal(err)
	}
	if got[0] != 0x8a || got[1] != 0x81 || got[2]^got[6] != '!' {
		t.Fatalf("pong = %x", got)
	}
	_ = peer.Close()
	if err := <-done; err != io.EOF {
		t.Fatal(err)
	}
}

func TestSocketWritesMaskedLongFrame(t *testing.T) {
	client, peer := net.Pipe()
	defer client.Close()
	defer peer.Close()
	_ = peer.SetDeadline(time.Now().Add(time.Second))
	s := &socket{Conn: client, reader: bufio.NewReader(client)}
	payload := bytes.Repeat([]byte("hello"), 15000)
	done := make(chan error, 1)
	go func() { done <- s.write(context.Background(), 1, payload) }()
	header := make([]byte, 14)
	if _, err := io.ReadFull(peer, header); err != nil {
		t.Fatal(err)
	}
	if header[0] != 0x81 || header[1] != 0xff || binary.BigEndian.Uint64(header[2:10]) != uint64(len(payload)) {
		t.Fatalf("bad header %x", header)
	}
	data := make([]byte, len(payload))
	if _, err := io.ReadFull(peer, data); err != nil {
		t.Fatal(err)
	}
	for i := range data {
		data[i] ^= header[10+i%4]
	}
	if !bytes.Equal(data, payload) {
		t.Fatal("decoded payload differs")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.write(ctx, 1, payload); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	_ = peer.Close()
	if err := s.write(context.Background(), 1, payload); err == nil {
		t.Fatal("write to closed peer succeeded")
	}
}

func TestRPCTransportFailure(t *testing.T) {
	for _, mode := range []string{"malformed response", "timeout", "write failure"} {
		t.Run(mode, func(t *testing.T) {
			client, peer := net.Pipe()
			defer peer.Close()
			_ = peer.SetDeadline(time.Now().Add(time.Second))
			closed := make(chan error, 1)
			c := newRPC(&socket{Conn: client, reader: bufio.NewReader(client)}, func(message, json.RawMessage) {}, func(err error) { closed <- err })
			defer func() { _ = c.s.Close(); <-c.done }()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			request := make(chan error, 1)
			if mode == "write failure" {
				_ = peer.Close()
			}
			go func() { request <- c.call(ctx, "turn/start", map[string]string{}, nil) }()
			if mode != "write failure" {
				header := make([]byte, 6)
				if _, err := io.ReadFull(peer, header); err != nil {
					t.Fatal(err)
				}
				if _, err := io.CopyN(io.Discard, peer, int64(header[1]&127)); err != nil {
					t.Fatal(err)
				}
				if mode == "malformed response" {
					if _, err := peer.Write([]byte{0x81, 1, '{'}); err != nil {
						t.Fatal(err)
					}
				} else {
					cancel()
				}
			}
			if err := <-request; err == nil {
				t.Fatal("failed RPC reported success")
			}
			c.mu.Lock()
			pending := len(c.pending)
			c.mu.Unlock()
			if pending != 0 {
				t.Fatalf("failed RPC left %d pending callbacks", pending)
			}
			if mode != "write failure" {
				select {
				case err := <-closed:
					if err == nil {
						t.Fatal("connection closed without cause")
					}
				case <-time.After(time.Second):
					t.Fatal("failed RPC left socket open")
				}
			}
		})
	}
}

func TestOutboundMessageValidation(t *testing.T) {
	ctx := context.Background()
	s := &socket{}
	if err := s.write(ctx, 1, make([]byte, maxMessage+1)); err == nil {
		t.Fatal("accepted an oversized WebSocket message")
	}
	c := &rpc{s: s}
	if err := c.write(ctx, map[string]any{"params": make(chan int)}); err == nil {
		t.Fatal("accepted an unencodable RPC message")
	}
}

func TestOpenRejectsWorkspaceSymlinkLoop(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "loop")
	if err := os.Symlink("loop", link); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(Config{ID: "test", Cwd: link, Socket: filepath.Join(dir, "sock")}); err == nil {
		t.Fatal("cyclic workspace link accepted")
	}
}
