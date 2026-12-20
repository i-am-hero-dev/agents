package agent

import (
	"context"
	"errors"
)

// Command identifies one user message. Supply Text or Parts. Set Keeper
// to the original KeeperID on retries to fence a replacement process.
type Command struct {
	ID     string
	Keeper string
	Text   string
	Parts  []Part
}

type CommandState string

const (
	NotSeen        CommandState = "not seen"
	PendingCommand CommandState = "pending"
	Delivered      CommandState = "delivered"
	Accepted       CommandState = "accepted"
	FailedCommand  CommandState = "failed"
	Uncertain      CommandState = "uncertain"
)

// Outcome refers to a single keeper lifetime. Duplicate is true when
// submission found an existing command. Seq identifies the journal input.
type Outcome struct {
	Keeper    string
	Seq       int64
	State     CommandState
	Duplicate bool
}

var (
	ErrKeeperChanged  = errors.New("agent: command belongs to another keeper")
	ErrCommandBusy    = errors.New("agent: command submission in progress")
	ErrInvalidCommand = errors.New("agent: invalid command")
)

// Commands is optional. CommandOutcome must never launch an agent or wait
// for a pending command to finish.
type Commands interface {
	// KeeperID identifies the current live keeper, or is empty if detached.
	KeeperID() string
	SendCommand(context.Context, Command) (Outcome, error)
	InterruptCommand(ctx context.Context, id, expectedKeeper string) (Outcome, error)
	CommandOutcome(context.Context, string) (Outcome, error)
}
