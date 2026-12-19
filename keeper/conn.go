package keeper

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"sync"
)

// Conn is an attached controller. Read records with Next; send commands
// with Write, EOF and Signal. Close detaches (the agent runs on).
type Conn struct {
	// Epoch is this attach's epoch; Snapshot the keeper's state at attach.
	Epoch    int64
	Snapshot Snapshot

	c net.Conn

	wmu sync.Mutex // one request line at a time
	enc *json.Encoder

	mu       sync.Mutex
	recs     []Record      // read but not yet taken by Next; never bounded, so
	notify   chan struct{} // answers are never stuck behind unread records
	waiting  map[string]chan message
	err      error // why the connection ended
	detached bool  // Close was called
	done     chan struct{}
}

// Attach connects to the keeper in dir and receives every record with
// seq > after (after = 0: from the start). It fences any controller attached
// before.
func Attach(ctx context.Context, dir string, after int64) (*Conn, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", filepath.Join(dir, fileSock))
	if err != nil {
		return nil, fmt.Errorf("keeper: attach: %w", err)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	}
	enc := json.NewEncoder(c)
	if err := enc.Encode(request{Op: "attach", V: Version, After: after}); err != nil {
		c.Close()
		return nil, fmt.Errorf("keeper: attach: %w", err)
	}
	br := bufio.NewReaderSize(c, 64*1024)
	dec := json.NewDecoder(br)
	var hello message
	if err := dec.Decode(&hello); err != nil {
		c.Close()
		return nil, fmt.Errorf("keeper: attach: %w", err)
	}
	if hello.T == "err" {
		c.Close()
		return nil, fmt.Errorf("keeper: attach refused: %s", hello.Msg)
	}
	if hello.T != "hello" || hello.Snapshot == nil {
		c.Close()
		return nil, fmt.Errorf("keeper: attach: unexpected %q", hello.T)
	}
	if hello.V != Version {
		c.Close()
		return nil, fmt.Errorf("%w: keeper v%d, client v%d", ErrVersion, hello.V, Version)
	}
	_ = c.SetDeadline(timeZero)
	k := &Conn{
		Epoch: hello.Epoch, Snapshot: *hello.Snapshot,
		c: c, enc: enc, notify: make(chan struct{}, 1),
		waiting: map[string]chan message{}, done: make(chan struct{}),
	}
	go k.read(dec)
	return k, nil
}

func (k *Conn) read(dec *json.Decoder) {
	var err error
	defer func() { k.end(err) }()
	for {
		var m message
		if err = dec.Decode(&m); err != nil {
			return
		}
		switch m.T {
		case "rec":
			if m.Rec != nil {
				k.mu.Lock()
				k.recs = append(k.recs, *m.Rec)
				k.mu.Unlock()
				k.wake()
			}
		case "ack", "err":
			k.mu.Lock()
			ch := k.waiting[m.ID]
			delete(k.waiting, m.ID)
			k.mu.Unlock()
			if ch != nil {
				ch <- m
			}
		case "fenced":
			err = ErrFenced
			return
		}
	}
}

// end records why the connection ended and fails the waiting commands.
// Only the read loop calls it.
func (k *Conn) end(err error) {
	k.mu.Lock()
	switch {
	case k.detached:
		err = errDetached
	case err == nil:
		err = errors.New("keeper: connection closed")
	}
	k.err = err
	close(k.done)
	k.mu.Unlock()
	k.c.Close()
	k.wake()
}

func (k *Conn) wake() {
	select {
	case k.notify <- struct{}{}:
	default:
	}
}

var errDetached = errors.New("keeper: detached")

// Next returns the next record. Records the keeper sends are queued in
// memory without a limit until Next takes them (so answers to commands are
// never stuck behind them): a controller that stops reading grows it. When the connection ends it returns the
// reason: ErrFenced, or the read error (the agent's exit comes before it as
// a KindExit record).
func (k *Conn) Next(ctx context.Context) (Record, error) {
	for {
		k.mu.Lock()
		if len(k.recs) > 0 {
			r := k.recs[0]
			k.recs = k.recs[1:]
			k.mu.Unlock()
			return r, nil
		}
		err := k.err
		k.mu.Unlock()
		if err != nil {
			return Record{}, err
		}
		select {
		case <-k.notify:
		case <-k.done:
		case <-ctx.Done():
			return Record{}, ctx.Err()
		}
	}
}

// Err is why the connection ended, nil while it is open.
func (k *Conn) Err() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.err
}

// Write sends one line to the agent's stdin under command id. It returns
// the seq of the journaled "in" record and whether the keeper had already
// executed that id (dup). ErrUncertain: the connection ended before the
// answer.
func (k *Conn) Write(ctx context.Context, id, line string) (seq int64, dup bool, err error) {
	return k.do(ctx, request{Op: "write", ID: id, Line: line})
}

// EOF closes the agent's stdin.
func (k *Conn) EOF(ctx context.Context, id string) (int64, bool, error) {
	return k.do(ctx, request{Op: "eof", ID: id})
}

// Signal signals the agent's process group (SigInterrupt, SigTerminate,
// SigKill).
func (k *Conn) Signal(ctx context.Context, id, sig string) (int64, bool, error) {
	return k.do(ctx, request{Op: "signal", ID: id, Sig: sig})
}

func (k *Conn) do(ctx context.Context, r request) (int64, bool, error) {
	if r.ID == "" {
		return 0, false, errors.New("keeper: command needs an id")
	}
	r.Epoch = k.Epoch
	ch := make(chan message, 1)
	k.mu.Lock()
	if k.err != nil {
		err := k.err
		k.mu.Unlock()
		return 0, false, err
	}
	if _, busy := k.waiting[r.ID]; busy {
		k.mu.Unlock()
		return 0, false, fmt.Errorf("keeper: command %q already in flight", r.ID)
	}
	k.waiting[r.ID] = ch
	k.mu.Unlock()

	k.wmu.Lock()
	err := k.enc.Encode(r)
	k.wmu.Unlock()
	if err != nil {
		k.forget(r.ID)
		return 0, false, ErrUncertain
	}
	select {
	case m := <-ch:
		if m.T == "ack" {
			return m.Seq, m.Dup, nil
		}
		switch m.Code {
		case CodeFenced:
			return 0, false, ErrFenced
		case CodeExited:
			return m.Seq, false, fmt.Errorf("%w: %s", ErrExited, m.Msg)
		case CodeFailed:
			return m.Seq, m.Dup, fmt.Errorf("%w: %s", ErrFailed, m.Msg)
		}
		return 0, false, fmt.Errorf("keeper: %s: %s", m.Code, m.Msg)
	case <-k.done:
		k.forget(r.ID)
		if errors.Is(k.Err(), ErrFenced) {
			return 0, false, fmt.Errorf("%w (%w)", ErrUncertain, ErrFenced)
		}
		return 0, false, ErrUncertain
	case <-ctx.Done():
		k.forget(r.ID)
		return 0, false, fmt.Errorf("%w: %w", ErrUncertain, ctx.Err())
	}
}

func (k *Conn) forget(id string) {
	k.mu.Lock()
	delete(k.waiting, id)
	k.mu.Unlock()
}

// Close detaches. The agent keeps running.
func (k *Conn) Close() error {
	k.mu.Lock()
	k.detached = true
	k.mu.Unlock()
	return k.c.Close()
}
