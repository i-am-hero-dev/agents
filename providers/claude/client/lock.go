package client

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/i-am-hero-dev/agents/transport"
)

// ErrHeldElsewhere matches (errors.Is) a *HeldError: another process holds
// the session's lock, e.g. a person attached in a terminal.
var ErrHeldElsewhere = errors.New("session is held elsewhere")

// HeldError says who holds a session's lock.
type HeldError struct {
	ID     string // session id
	Holder string // what the holder wrote into the lock file, if anything
}

func (e *HeldError) Error() string {
	if e.Holder == "" {
		return fmt.Sprintf("session %s is held elsewhere", e.ID)
	}
	return fmt.Sprintf("session %s is held elsewhere (%s)", e.ID, e.Holder)
}

// Is makes errors.Is(err, ErrHeldElsewhere) true.
func (e *HeldError) Is(target error) bool { return target == ErrHeldElsewhere }

// SessionLock is an exclusive hold on one session id. Two processes writing
// one session's transcript break it, so everything that opens the session —
// a Session, a terminal wrapper such as `cag attach` — takes the lock first.
// It is advisory: a plain `claude --resume <id>` does not look at it.
type SessionLock struct {
	f    *os.File
	path string
}

// LockPath is the lock file of session id in dir: <dir>/<id>.lock.
func LockPath(dir, id string) string { return filepath.Join(dir, id+".lock") }

// ProjectDir is the CLI's transcript folder for workDir,
// ~/.claude/projects/<slug> ($CLAUDE_CONFIG_DIR/projects/<slug> when that is
// set), where <id>.jsonl lives. It is the natural
// SessionConfig.LockDir for a local session: the lock sits next to the
// transcript it guards.
func ProjectDir(workDir string) (string, error) {
	return ProjectDirEnv(nil, workDir)
}

// ProjectDirEnv is ProjectDir for a local CLI run with env on top of this
// process's environment (Config.Env): its HOME or CLAUDE_CONFIG_DIR decide.
func ProjectDirEnv(env []string, workDir string) (string, error) {
	if workDir == "" {
		workDir = "."
	}
	dir := transport.LocalTranscripts(env, workDir)
	if dir == "" {
		return "", errors.New("client: no HOME to find the transcripts under")
	}
	return dir, nil
}

// LockSession takes the lock of session id in dir (created if missing) and
// writes holder into it, so whoever finds it held can say by whom. It returns
// a *HeldError when another process holds it. On Unix the lock dies with its
// process (flock); on Windows it is an exclusive file that a crashed holder
// leaves behind and that must then be removed by hand.
func LockSession(dir, id, holder string) (*SessionLock, error) {
	if id == "" || strings.ContainsAny(id, `/\`) {
		return nil, fmt.Errorf("client: bad session id %q", id)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := LockPath(dir, id)
	f, err := lockFile(path)
	if errors.Is(err, errLocked) {
		b, _ := os.ReadFile(path)
		return nil, &HeldError{ID: id, Holder: strings.TrimSpace(string(b))}
	}
	if err != nil {
		return nil, err
	}
	_ = f.Truncate(0)
	_, _ = f.WriteAt([]byte(holder+"\n"), 0)
	return &SessionLock{f: f, path: path}, nil
}

// Unlock drops the lock. Safe to call more than once.
func (l *SessionLock) Unlock() error {
	if l == nil || l.f == nil {
		return nil
	}
	f := l.f
	l.f = nil
	return unlockFile(f, l.path)
}

var errLocked = errors.New("locked")
