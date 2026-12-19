package transport

import "context"

// Line is one output line of the agent with its journal seq. Partial is set
// for the last bytes the agent wrote without a newline; In for a line a
// controller wrote to the agent (replayed so a client can recount what it
// sent before).
type Line struct {
	Seq     int64
	Text    []byte
	Partial bool
	In      bool
	// Meta marks a journal record that is neither output nor a write (a
	// stdin EOF, a signal): it carries only its seq.
	Meta bool
}

// LineSource is a Process whose output comes as numbered lines.
type LineSource interface {
	// NextLine returns the next line; io.EOF once the agent has exited and
	// everything was read, another error when the connection to the agent
	// was lost (the agent may still run).
	NextLine(ctx context.Context) (Line, error)
}
