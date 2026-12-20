package keeper

import (
	"errors"
	"fmt"
	"time"
)

// Version is the protocol version this package speaks.
const Version = 1

// Record kinds in the journal.
const (
	KindOut     = "out"     // one stdout line of the agent (no newline)
	KindPartial = "partial" // the agent's last stdout bytes, with no newline
	KindIn      = "in"      // one line a controller wrote to the agent's stdin
	KindEOF     = "eof"     // a controller closed the agent's stdin
	KindSignal  = "signal"  // a controller signalled the agent
	KindExit    = "exit"    // the agent ended; nothing follows
	// KindDone is the outcome of a command (in, eof, signal): Ref is the
	// command's record seq, Code "" when it was carried out (a write: the
	// agent's stdin took it), else CodeFailed/CodeExited with Msg. A write
	// is only known to have reached the agent from its done record.
	KindDone = "done"
)

// Record is one journal entry.
type Record struct {
	Seq  int64     `json:"seq"`
	Time time.Time `json:"t"`
	Kind string    `json:"kind"`
	// Line is the data of out, partial and in records.
	Line string `json:"line,omitempty"`
	// ID is the controller's command id (in, eof, signal).
	ID string `json:"id,omitempty"`
	// Epoch is the controller's attach epoch (in, eof, signal).
	Epoch int64 `json:"epoch,omitempty"`
	// Sig is the signal name of a signal record.
	Sig string `json:"sig,omitempty"`
	// Exit is set on the exit record.
	Exit *Exit `json:"exit,omitempty"`
	// Ref, Code and Msg are set on a done record.
	Ref  int64  `json:"ref,omitempty"`
	Code string `json:"code,omitempty"`
	Msg  string `json:"msg,omitempty"`
	// Note is the controller's note on a write (journaled, never sent to
	// the agent), e.g. why it wrote it.
	Note string `json:"note,omitempty"`
}

// Exit is how the agent ended (exit.json and the exit record).
type Exit struct {
	Code   int       `json:"code"`             // -1 when killed by a signal
	Signal string    `json:"signal,omitempty"` // the signal that killed it
	Reason string    `json:"reason,omitempty"` // why the keeper ended it, if it did
	Time   time.Time `json:"time"`
}

// Pending is a control request the agent sent that nobody answered yet.
type Pending struct {
	RequestID string `json:"request_id"`
	Seq       int64  `json:"seq"`  // the out record that carried it
	Line      string `json:"line"` // the raw request line
}

// Snapshot is the keeper's state at the moment of an attach.
type Snapshot struct {
	Running bool      `json:"running"`
	Exit    *Exit     `json:"exit,omitempty"`
	LastSeq int64     `json:"last_seq"`
	Pending []Pending `json:"pending,omitempty"`
	// Commands maps the recent command ids to the seq of their record.
	Commands map[string]int64 `json:"commands,omitempty"`
	AgentPID int              `json:"agent_pid"`
}

// Info is keeper.json.
type Info struct {
	Version   int       `json:"version"`
	KeeperPID int       `json:"keeper_pid"`
	AgentPID  int       `json:"agent_pid"`
	Args      []string  `json:"args"`
	Started   time.Time `json:"started"`
}

// request is a controller → keeper line.
type request struct {
	Op    string `json:"op"`
	V     int    `json:"v,omitempty"`
	After int64  `json:"after,omitempty"`
	Epoch int64  `json:"epoch,omitempty"`
	ID    string `json:"id,omitempty"`
	Line  string `json:"line,omitempty"`
	Sig   string `json:"sig,omitempty"`
	Note  string `json:"note,omitempty"`
}

// message is a keeper → controller line.
type message struct {
	T        string    `json:"t"`
	V        int       `json:"v,omitempty"`
	Epoch    int64     `json:"epoch,omitempty"`
	Snapshot *Snapshot `json:"snapshot,omitempty"`
	Rec      *Record   `json:"rec,omitempty"`
	ID       string    `json:"id,omitempty"`
	Seq      int64     `json:"seq,omitempty"`
	Dup      bool      `json:"dup,omitempty"`
	Code     string    `json:"code,omitempty"`
	Msg      string    `json:"msg,omitempty"`
}

// Error codes of an err message.
const (
	CodeFenced     = "fenced"
	CodeExited     = "exited"
	CodeBadRequest = "bad_request"
	// CodeFailed: the command was journaled but not carried out (a stdin
	// write failed, stdin was closed, the signal failed).
	CodeFailed = "failed"
	// CodeCursor: the attach cursor is past the end of the journal (seq
	// holds the last seq).
	CodeCursor = "cursor"
	// CodeUnrecorded: the command was carried out or not, but its done
	// record could not be journaled; the controller is disconnected.
	CodeUnrecorded = "unrecorded"
	// CodeBroken: the attach is refused, the journal lacks an outcome.
	CodeBroken = "broken"
)

var (
	ErrPending     = errors.New("keeper: command already in flight")
	ErrUnsupported = errors.New("keeper: lookup unsupported")
	// ErrFenced: a newer controller attached; this one may not write.
	ErrFenced = errors.New("keeper: fenced by a newer controller")
	// ErrFailed: the keeper could not carry the command out (CodeFailed).
	ErrFailed = errors.New("keeper: command failed")
	// ErrExited: the agent has ended.
	ErrExited = errors.New("keeper: agent exited")
	// ErrUncertain: the connection ended before the keeper answered a
	// command, so whether it reached the agent is unknown. Resend it with the
	// same id after a new attach, or look it up in Snapshot.Commands.
	ErrUncertain = errors.New("keeper: command outcome unknown")
	// ErrBehind: the controller did not take records fast enough and
	// Attach's MaxQueue filled; the connection was dropped. Re-attach from
	// the last seq taken and resend uncertain commands with their ids.
	ErrBehind = errors.New("keeper: controller fell behind")
	// ErrCanceled: the command was not sent (its context ended first); it
	// may be sent again with the same id.
	ErrCanceled = errors.New("keeper: command not sent")
	// ErrBroken: the keeper could not journal a command's outcome, so its
	// journal cannot be replayed safely; it refuses every attach. Terminal
	// for this keeper: stop the agent and start over (resume the
	// conversation from its transcript).
	ErrBroken = errors.New("keeper: journal broken")
	// ErrRecorded wraps ErrFailed/ErrExited for a command that is in the
	// journal: its done record, which follows, holds the same outcome.
	ErrRecorded = errors.New("keeper: command journaled")
	// ErrVersion: the keeper speaks another protocol version.
	ErrVersion = errors.New("keeper: protocol version mismatch")
)

// Signal names.
const (
	SigInterrupt = "interrupt"
	SigTerminate = "terminate"
	SigKill      = "kill"
)

// CursorError: an attach asked for records after a seq the journal does
// not have yet. Nothing was fenced.
type CursorError struct{ After, Last int64 }

func (e *CursorError) Error() string {
	return fmt.Sprintf("keeper: cursor %d is past the journal's last seq %d", e.After, e.Last)
}
