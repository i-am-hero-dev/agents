// Package pi implements agent.Session over the RPC mode of the Pi coding
// agent (docs/pi-rpc.md). The agent always runs behind a keeper, so it
// outlives the host, and every event is made from a line of the keeper's
// journal: a later host that replays the journal gets the same events.
package pi

import (
	_ "embed"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/transport"
)

// Version is the Pi release this package was written and tested against.
const Version = "1.10.0"

var (
	// ErrNoConversation: Config.Existing says the session has messages, but
	// Pi found none (another SessionDir or WorkDir, or the file is gone).
	ErrNoConversation = errors.New("pi: the conversation to resume was not found")
	ErrClosed         = errors.New("pi: session closed")
)

// Config opens a session.
type Config struct {
	// ID is the session's id, also Pi's own.
	ID string
	// WorkDir is the agent's working directory (absolute). Pi looks a
	// session up by it, so it must stay the same.
	WorkDir string
	// Existing: the conversation has messages, so a start that does not find
	// them fails (agent host Spec.Existing).
	Existing bool
	// Binary is the pi executable (default "pi").
	Binary string
	// SessionDir is where Pi keeps session files ("": Pi's default).
	SessionDir string
	// Model is "provider/model-id" ("": Pi's default, or the resumed
	// conversation's).
	Model string
	// Env is added to the environment of this process for the agent.
	Env []string
	// Args are further arguments for pi. Extensions (Pi's built-in ones
	// too) and project-local files are off unless Args turn them on. Take
	// care which: an extension that changes a tool's input after the
	// approval makes the approval worthless.
	Args []string

	// NoApprovals starts Pi as it is: it runs every tool without asking.
	NoApprovals bool
	// Unasked names tools (as Pi names them: read, grep...) that run without
	// an approval.
	Unasked []string

	// Keeper starts the keeper: KeeperArgv and Dir are required. Dir is a
	// base directory of this session alone; each agent process gets a
	// numbered one under it. Inner and Tracker are set by this package.
	Keeper transport.Keeper
	// Committed is the last event the consumer handled for good
	// (agent host Spec.Committed). A take-over emits what follows. Without
	// Commits, journals are deleted once delivered.
	Committed *agent.Source
	Commits   bool
	// Counted is, per keeper, the seq of the last turn end whose cost an
	// earlier host counted (agent host Spec.Counted, from SpentMark).
	Counted map[string]int64

	// LogEvents and LogBytes bound the event log (0: defaults).
	LogEvents, LogBytes int
}

var validID = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9])?$`)

func (c *Config) check() error {
	switch {
	case !validID.MatchString(c.ID):
		return errors.New("pi: a session id has letters, digits, '.', '_' and '-', and starts and ends with a letter or digit")
	case !filepath.IsAbs(c.WorkDir):
		return errors.New("pi: WorkDir must be absolute")
	case len(c.Keeper.KeeperArgv) == 0 || !filepath.IsAbs(c.Keeper.Dir):
		return errors.New("pi: Keeper needs KeeperArgv and an absolute Dir")
	case c.Keeper.Inner != nil:
		return &agent.UnsupportedError{Transport: "pi", What: "run in another transport than this host"}
	}
	if c.Model != "" {
		if _, _, err := splitModel(c.Model); err != nil {
			return err
		}
	}
	if c.Binary == "" {
		c.Binary = "pi"
	}
	c.Keeper.Inner = transport.Local{Binary: c.Binary}
	c.Keeper.Tracker = "pi"
	return nil
}

// splitModel splits "provider/model-id"; the id may hold slashes itself.
func splitModel(m string) (provider, id string, err error) {
	provider, id, ok := strings.Cut(m, "/")
	if !ok || provider == "" || id == "" {
		return "", "", errors.New("pi: a model is provider/model-id, got " + m)
	}
	return provider, id, nil
}

//go:embed approve.ts
var approveTS string

// args is the command line of a start. It writes the approval extension next
// to the keeper directories, where only this user can write.
func (c *Config) args(model string) ([]string, error) {
	args := []string{"--mode", "rpc", "--session-id", c.ID, "--no-extensions", "--no-approve"}
	if c.SessionDir != "" {
		args = append(args, "--session-dir", c.SessionDir)
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if !c.NoApprovals {
		names, err := json.Marshal(append([]string{}, c.Unasked...))
		if err != nil {
			return nil, err
		}
		path := filepath.Join(c.Keeper.Dir, "approve.ts")
		src := strings.Replace(approveTS, "/*UNASKED*/ []", string(names), 1)
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			return nil, err
		}
		args = append(args, "--extension", path)
	}
	return append(args, c.Args...), nil
}
