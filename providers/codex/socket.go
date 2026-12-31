package codex

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const maxMessage = 16 << 20

// errNotSent: the caller's time was over before a byte was written.
var errNotSent = errors.New("codex: nothing was sent")

// socket implements app-server's local WebSocket transport. The server
// negotiates neither extensions nor a subprotocol.
type socket struct {
	net.Conn
	reader  *bufio.Reader
	writeMu sync.Mutex
}

func dialSocket(ctx context.Context, path string) (*socket, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	key := base64.StdEncoding.EncodeToString(nonce[:])
	reader := bufio.NewReader(conn)
	if _, err = fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: localhost\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: %s\r\n\r\n", key); err != nil {
		_ = conn.Close()
		return nil, err
	}
	resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	// RFC 6455 requires SHA-1 for this public handshake value.
	digest := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	if resp.StatusCode != http.StatusSwitchingProtocols ||
		!strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") ||
		resp.Header.Get("Sec-WebSocket-Accept") != base64.StdEncoding.EncodeToString(digest[:]) {
		_ = conn.Close()
		return nil, fmt.Errorf("codex: WebSocket upgrade rejected: %s", resp.Status)
	}
	_ = conn.SetDeadline(time.Time{})
	return &socket{Conn: conn, reader: reader}, nil
}

func (s *socket) read() ([]byte, error) {
	var message []byte
	fragmented := false
	for {
		var header [2]byte
		if _, err := io.ReadFull(s.reader, header[:]); err != nil {
			return nil, err
		}
		final, opcode := header[0]&0x80 != 0, header[0]&15
		size := uint64(header[1] & 127)
		if header[0]&0x70 != 0 || header[1]&0x80 != 0 || (opcode >= 8 && (!final || size > 125)) {
			return nil, errors.New("codex: invalid WebSocket frame")
		}
		switch size {
		case 126:
			var n uint16
			if err := binary.Read(s.reader, binary.BigEndian, &n); err != nil {
				return nil, err
			}
			size = uint64(n)
		case 127:
			if err := binary.Read(s.reader, binary.BigEndian, &size); err != nil {
				return nil, err
			}
		}
		if size > uint64(maxMessage-len(message)) {
			return nil, errors.New("codex: WebSocket message exceeds limit")
		}
		data := make([]byte, int(size))
		if _, err := io.ReadFull(s.reader, data); err != nil {
			return nil, err
		}
		switch opcode {
		case 8:
			return nil, io.EOF
		case 9:
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err := s.write(ctx, 10, data)
			cancel()
			if err != nil {
				return nil, err
			}
			continue
		case 10:
			continue
		case 0, 1:
			if (opcode == 0) != fragmented {
				return nil, errors.New("codex: invalid WebSocket continuation")
			}
			message = append(message, data...)
			if final {
				return message, nil
			}
			fragmented = true
		default:
			return nil, errors.New("codex: unsupported WebSocket opcode")
		}
	}
}

func (s *socket) write(ctx context.Context, opcode byte, data []byte) error {
	if len(data) > maxMessage {
		return errors.New("codex: outgoing message exceeds limit")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", errNotSent, err)
	}
	deadline := time.Now().Add(10 * time.Second)
	if limit, ok := ctx.Deadline(); ok && limit.Before(deadline) {
		deadline = limit
	}
	_ = s.SetWriteDeadline(deadline)
	frame := make([]byte, 0, 14+len(data))
	frame = append(frame, 0x80|opcode)
	switch {
	case len(data) < 126:
		frame = append(frame, 0x80|byte(len(data)))
	case len(data) <= 65535:
		frame = binary.BigEndian.AppendUint16(append(frame, 0x80|126), uint16(len(data)))
	default:
		frame = binary.BigEndian.AppendUint64(append(frame, 0x80|127), uint64(len(data)))
	}
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	frame = append(frame, mask[:]...)
	for i, b := range data {
		frame = append(frame, b^mask[i%4])
	}
	_, err := s.Write(frame)
	if err != nil {
		_ = s.Close()
	}
	return err
}
