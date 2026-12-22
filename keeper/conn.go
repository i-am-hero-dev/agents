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
	"sync/atomic"
	"time"
)

// Conn is an attached controller. Read records with Next; send commands
// with Write, EOF and Signal. Close detaches (the agent runs on).
type Conn struct {
	// Epoch is this attach's epoch; Snapshot the keeper's state at attach.
	Epoch    int64
	Snapshot Snapshot

	c net.Conn

	lookupID atomic.Uint64
	wsem     chan struct{} // one request line at a time; a channel so ctx can abandon the wait
	enc      *json.Encoder

	mu       sync.Mutex
	recs     []Record // read but not yet taken by Next, at most maxQueue
	maxQueue int
	notify   chan struct{}
	waiting  map[string]chan message
	err      error // why the connection ended
	detached bool  // Close was called
	done     chan struct{}
}

// DefaultMaxQueue is how many records a Conn holds for Next by default.
const DefaultMaxQueue = 1 << 16

// AttachOptions tune Attach.
type AttachOptions struct {
	// MaxQueue caps the records read but not yet taken by Next (0:
	// DefaultMaxQueue). Answers to commands are read past them, so they are
	// never stuck behind unread records; a controller that lets the queue
	// fill is disconnected with ErrBehind and re-attaches from its last seq.
	MaxQueue int
}

// Attach connects to the keeper in dir and receives every record with
// seq > after (after = 0: from the start). It fences any controller attached
// before. A cursor past the journal's end is a *CursorError and fences
// nothing.
func Attach(ctx context.Context, dir string, after int64) (*Conn, error) {
	return AttachWith(ctx, dir, after, AttachOptions{})
}

// AttachWith is Attach with options.
func AttachWith(ctx context.Context, dir string, after int64, opt AttachOptions) (*Conn, error) {
	if opt.MaxQueue <= 0 {
		opt.MaxQueue = DefaultMaxQueue
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", filepath.Join(dir, fileSock))
	if err != nil {
		return nil, fmt.Errorf("keeper: attach: %w", err)
	}
	// The handshake ends when ctx does, with or without a deadline.
	stop := context.AfterFunc(ctx, func() { _ = c.SetDeadline(time.Unix(1, 0)) })
	defer stop()
	fail := func(err error) (*Conn, error) {
		c.Close()
		if ctx.Err() != nil {
			return nil, fmt.Errorf("keeper: attach: %w", ctx.Err())
		}
		return nil, err
	}
	enc := json.NewEncoder(c)
	if err := enc.Encode(request{Op: "attach", V: Version, After: after}); err != nil {
		return fail(fmt.Errorf("keeper: attach: %w", err))
	}
	br := bufio.NewReaderSize(c, 64*1024)
	dec := json.NewDecoder(br)
	var hello message
	if err := dec.Decode(&hello); err != nil {
		return fail(fmt.Errorf("keeper: attach: %w", err))
	}
	if hello.T == "err" && hello.Code == CodeCursor {
		return fail(&CursorError{After: after, Last: hello.Seq})
	}
	if hello.T == "err" && hello.Code == CodeBroken {
		return fail(fmt.Errorf("%w: %s", ErrBroken, hello.Msg))
	}
	if hello.T == "err" {
		return fail(fmt.Errorf("keeper: attach refused: %s", hello.Msg))
	}
	if hello.T != "hello" || hello.Snapshot == nil {
		return fail(fmt.Errorf("keeper: attach: unexpected %q", hello.T))
	}
	if hello.V != Version {
		return fail(fmt.Errorf("%w: keeper v%d, client v%d", ErrVersion, hello.V, Version))
	}
	if !stop() {
		return fail(ctx.Err()) // ctx ended just now; the deadline may be set
	}
	_ = c.SetDeadline(time.Time{})
	k := &Conn{
		Epoch: hello.Epoch, Snapshot: *hello.Snapshot,
		c: c, enc: enc, wsem: make(chan struct{}, 1), maxQueue: opt.MaxQueue,
		notify:  make(chan struct{}, 1),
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
				full := len(k.recs) >= k.maxQueue
				if !full {
					k.recs = append(k.recs, *m.Rec)
				}
				k.mu.Unlock()
				if full {
					err = ErrBehind // the records already queued stay for Next
					return
				}
				k.wake()
			}
		case "ack", "err":
			k.dispatch(m)
		case "fenced":
			err = ErrFenced
			return
		}
	}
}

// dispatch hands a reply to the command waiting for it. The reply is in the
// channel before the lock is released, and so before the id can be used again.
// The send never blocks: the channel holds one reply and gets only one.
func (k *Conn) dispatch(m message) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if ch := k.waiting[m.ID]; ch != nil {
		delete(k.waiting, m.ID)
		ch <- m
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

// Next returns the next record. When the connection ends it returns, after
// the records still queued, the reason: ErrFenced, ErrBehind, or the read
// error (the agent's exit comes before it as a KindExit record).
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

// WriteNote is Write with a note journaled on the record (never sent to
// the agent).
func (k *Conn) WriteNote(ctx context.Context, id, line, note string) (int64, bool, error) {
	return k.do(ctx, request{Op: "write", ID: id, Line: line, Note: note})
}

// Lookup returns the original result, or ErrPending while a write is in flight.
// A zero sequence and nil error mean the keeper has never seen the ID.
func (k *Conn) Lookup(ctx context.Context, id string) (int64, error) {
	if id == "" {
		return 0, errors.New("keeper: empty lookup id")
	}
	// Correlate each read independently of a write waiting on the same ID.
	seq, _, err := k.do(ctx, request{Op: "lookup", ID: fmt.Sprintf("lookup-%d", k.lookupID.Add(1)), Line: id})
	return seq, err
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
		return 0, false, ErrPending
	}
	k.waiting[r.ID] = ch
	k.mu.Unlock()

	// Not sent yet: ctx may still take it back, with a plain ErrCanceled.
	select {
	case k.wsem <- struct{}{}:
	case <-ctx.Done():
		k.forget(r.ID, ch)
		return 0, false, fmt.Errorf("%w: %w", ErrCanceled, ctx.Err())
	case <-k.done:
		k.forget(r.ID, ch)
		return 0, false, k.Err()
	}
	if ctx.Err() != nil {
		<-k.wsem
		k.forget(r.ID, ch)
		return 0, false, fmt.Errorf("%w: %w", ErrCanceled, ctx.Err())
	}
	// Once bytes may have left, the outcome is the keeper's: a write cut by
	// ctx ruins the stream, so the connection is closed and it is uncertain.
	stop := context.AfterFunc(ctx, func() { _ = k.c.SetWriteDeadline(time.Unix(1, 0)) })
	err := k.enc.Encode(r)
	if !stop() {
		err = errors.Join(err, ctx.Err())
	}
	<-k.wsem
	if err != nil {
		k.forget(r.ID, ch)
		_ = k.c.Close()
		return 0, false, ErrUncertain
	}
	m, err := k.answer(ctx, r.ID, ch)
	if err != nil {
		return 0, false, err
	}
	if m.T == "ack" {
		return m.Seq, m.Dup, nil
	}
	rec := func(err error) error {
		if m.Seq > 0 {
			return fmt.Errorf("%w (%w)", err, ErrRecorded)
		}
		return err
	}
	switch m.Code {
	case CodeBadRequest:
		if r.Op == "lookup" {
			return 0, false, ErrUnsupported
		}
		return 0, false, fmt.Errorf("keeper: %s: %s", m.Code, m.Msg)
	case "pending":
		return m.Seq, false, ErrPending
	case CodeFenced:
		return 0, false, ErrFenced
	case CodeExited:
		return m.Seq, false, rec(fmt.Errorf("%w: %s", ErrExited, m.Msg))
	case CodeFailed:
		return m.Seq, m.Dup, rec(fmt.Errorf("%w: %s", ErrFailed, m.Msg))
	case CodeUnrecorded:
		return m.Seq, m.Dup, fmt.Errorf("%w: %s", ErrUncertain, m.Msg)
	}
	return 0, false, fmt.Errorf("keeper: %s: %s", m.Code, m.Msg)
}

// answer waits for the keeper's reply to a command that was sent. A reply that
// arrived counts even when the connection or ctx ended right after it.
func (k *Conn) answer(ctx context.Context, id string, ch chan message) (message, error) {
	var err error
	select {
	case m := <-ch:
		return m, nil
	case <-k.done:
		err = ErrUncertain
		if errors.Is(k.Err(), ErrFenced) {
			err = fmt.Errorf("%w (%w)", ErrUncertain, ErrFenced)
		}
	case <-ctx.Done():
		err = fmt.Errorf("%w: %w", ErrUncertain, ctx.Err())
	}
	k.forget(id, ch)
	select {
	case m := <-ch:
		return m, nil
	default:
		return message{}, err
	}
}

// forget stops waiting on ch. A later command may already use the same id; its
// registration stays.
func (k *Conn) forget(id string, ch chan message) {
	k.mu.Lock()
	if k.waiting[id] == ch {
		delete(k.waiting, id)
	}
	k.mu.Unlock()
}

// Close detaches. The agent keeps running.
func (k *Conn) Close() error {
	k.mu.Lock()
	k.detached = true
	k.mu.Unlock()
	return k.c.Close()
}
