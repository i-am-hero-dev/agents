package pi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/i-am-hero-dev/agents/transport"
)

// CommandError is Pi's refusal of a command.
type CommandError struct{ Command, Message string }

func (e *CommandError) Error() string { return "pi: " + e.Command + ": " + e.Message }

// command is every command this package writes. The journal replays them, so
// the reader parses the same type back.
type command struct {
	ID       string  `json:"id,omitempty"`
	Type     string  `json:"type"`
	Message  string  `json:"message,omitempty"`
	Images   []image `json:"images,omitempty"`
	Behavior string  `json:"streamingBehavior,omitempty"`
	Provider string  `json:"provider,omitempty"`
	ModelID  string  `json:"modelId,omitempty"`
	// Of an extension_ui_response.
	Value     string `json:"value,omitempty"`
	Cancelled bool   `json:"cancelled,omitempty"`
}

type response struct {
	Success bool
	Error   string
	Data    json.RawMessage
}

// process is a started, taken-over or replayed agent (a transport
// KeeperProcess or JournalProcess).
type process interface {
	transport.Process
	transport.LineSource
}

// errNotSent: the line was not written, or that is not known because the
// connection to the keeper is gone.
var errNotSent = errors.New("not sent")

// write sends one line. It returns once the keeper has it in its journal and
// the agent's stdin.
func (r *run) write(c command) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = r.p.Stdin().Write(append(b, '\n'))
	return err
}

// newID is unique for the life of the keeper: every attach has its own epoch.
func (r *run) newID() string { return fmt.Sprintf("a%d-%d", r.epoch, r.nextID.Add(1)) }

// call sends a command and waits for its response, ctx, or the end of the run.
func (r *run) call(ctx context.Context, c command) (json.RawMessage, error) {
	if c.ID == "" {
		c.ID = r.newID()
	}
	ch := make(chan response, 1)
	r.waitMu.Lock()
	r.waiting[c.ID] = ch
	r.waitMu.Unlock()
	defer func() {
		r.waitMu.Lock()
		delete(r.waiting, c.ID)
		r.waitMu.Unlock()
	}()
	if err := r.write(c); err != nil {
		return nil, fmt.Errorf("pi: %s: %w: %w", c.Type, errNotSent, err)
	}
	var err error
	select {
	case resp := <-ch:
		return resp.result(c.Type)
	case <-ctx.Done():
		err = ctx.Err()
	case <-r.done:
		err = errEnded
	}
	select { // a response that arrived counts
	case resp := <-ch:
		return resp.result(c.Type)
	default:
		return nil, fmt.Errorf("pi: %s: no response: %w", c.Type, err)
	}
}

func (p response) result(name string) (json.RawMessage, error) {
	if !p.Success {
		return nil, &CommandError{name, p.Error}
	}
	return p.Data, nil
}

// answered hands a response to its caller, if it is still there.
func (r *run) answered(id string, resp response) {
	r.waitMu.Lock()
	defer r.waitMu.Unlock()
	if ch := r.waiting[id]; ch != nil {
		delete(r.waiting, id)
		ch <- resp
	}
}
