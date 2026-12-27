// Package client provides an interactive, multi-turn session with the Claude
// CLI over its bidirectional stream-json protocol. Unlike runner (one process
// per call), a Client keeps a single `claude` process alive and feeds it user
// turns on stdin, reading streamed events on stdout — the Go analogue of the
// Python SDK's ClaudeSDKClient. It supports mid-session interrupts and full
// conversational context across turns.
//
// # Human-in-the-loop questions
//
// The CLI's built-in AskUserQuestion tool lets the model ask the user a
// multiple-choice question. Set Config.OnAskUser to answer it:
//
//	OnAskUser: func(ctx context.Context, qs []client.Question) (map[string]string, error) {
//		return map[string]string{qs[0].Question: qs[0].Options[0].Label}, nil
//	}
//
// Answers are keyed by question text; a multi-select answer joins the chosen
// labels with ", "; free text is allowed. AnswerFromStdin builds a terminal
// implementation. OnAskUser wins over CanUseTool for AskUserQuestion only.
// An error from the callback denies the tool call with the error message.
//
// Other tools: OnAskUser alone does NOT approve them. Unless CanUseTool is set,
// every other tool call that reaches the SDK is denied, unless
// PermissionMode is "bypassPermissions" or SkipPermissions is set. Set
// CanUseTool to decide them yourself, or pick a permissive mode explicitly.
package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/i-am-hero-dev/agents/internal/cliout"
	"github.com/i-am-hero-dev/agents/internal/keptdir"
	"github.com/i-am-hero-dev/agents/keeper"
	"github.com/i-am-hero-dev/agents/providers/claude/claudecli"
	"github.com/i-am-hero-dev/agents/transport"
)

// Config configures a Client. Zero values get sane defaults in New.
type Config struct {
	Binary          string              // default "claude" (feeds the default transport)
	Transport       transport.Transport // how the binary is launched; default transport.Local{Binary}
	Model           string              // default "sonnet"
	WorkDir         string              // subprocess working dir
	SystemPrompt    string              // --system-prompt
	AllowedTools    []string            // repeated --allowedTools
	MCPConfigPath   string              // --mcp-config
	PermissionMode  string              // --permission-mode
	SkipPermissions bool                // --dangerously-skip-permissions (default true)
	MaxTurns        int                 // --max-turns (default 50)
	Entrypoint      string              // CLAUDE_CODE_ENTRYPOINT
	Env             []string            // extra env
	ExtraArgs       []string            // verbatim passthrough
	StartTimeout    time.Duration       // bound on process startup (default 30s)
	// Shutdown intervals are independent. Non-positive values use defaults.
	InterruptWait  time.Duration // wait for an interrupted turn in Session.StopProc (default 10s)
	ExitWait       time.Duration // wait after closing stdin before stopping the process (default 5s)
	TerminateGrace time.Duration // wait between terminate and kill (default 2s)

	// SessionID starts a new session under this id (--session-id). It must be
	// a UUID; NewSessionID makes one. A host that picks the id up front can
	// reopen the session later with Resume, after its own restart.
	SessionID string

	// Resume reopens an existing session by id (--resume): the conversation
	// so far is loaded and the next turn continues it. Set either SessionID
	// or Resume, not both, unless ForkSession is set.
	Resume string

	// ForkSession, with Resume, continues the old conversation under a new
	// session id (--fork-session) and leaves the old transcript as it was.
	// The new id is SessionID when set, otherwise one the CLI picks (read it
	// from Turn.SessionID).
	ForkSession bool

	// IncludePartialMessages enables token-level streaming
	// (--include-partial-messages): Query's onEvent additionally receives
	// "stream_event" lines whose TextDelta()/ThinkingDelta() carry increments.
	IncludePartialMessages bool

	// IncludeHookEvents enables --include-hook-events: hook lifecycle events are
	// surfaced in the stream for observation.
	IncludeHookEvents bool

	// ControlTimeout bounds how long a control request (Initialize/Interrupt)
	// waits for its acknowledgement (default 30s).
	ControlTimeout time.Duration

	// CallbackTimeout bounds how long a hook callback may run before the SDK
	// abandons it and answers the CLI with an error (default 60s; NoTimeout
	// for no bound). It also bounds CanUseTool / OnAskUser unless
	// ApprovalTimeout is set. A hung callback would otherwise stall the agent.
	CallbackTimeout time.Duration

	// ApprovalTimeout bounds how long CanUseTool / OnAskUser may take to
	// answer, e.g. while a person decides in a remote UI. 0 means
	// CallbackTimeout; NoTimeout waits until the callback returns, the CLI
	// withdraws the request (Interrupt) or the session ends. When it runs out
	// the tool call is denied with ApprovalTimeoutMessage and the turn goes
	// on; it is never allowed by default. The callback's ctx is cancelled.
	ApprovalTimeout time.Duration

	// ApprovalTimeoutMessage is the deny message the model sees when an
	// approval times out (default: "no answer to the permission request
	// within <d>; the tool call was denied").
	ApprovalTimeoutMessage string

	// CanUseTool, when set, is invoked for every tool call the agent attempts,
	// to allow/deny it (the can_use_tool control callback). Setting it switches
	// the session into permission-routing mode: --permission-prompt-tool stdio
	// is added and --dangerously-skip-permissions is dropped.
	CanUseTool CanUseToolFunc

	// OnAskUser, when set, answers the CLI's built-in AskUserQuestion tool: the
	// agent's questions are handed to this callback and the returned answers
	// (question text -> chosen answer) are fed back to the model. It takes
	// precedence over CanUseTool for AskUserQuestion only; every other tool goes
	// to CanUseTool. Setting it enables permission routing like CanUseTool.
	//
	// WITHOUT CanUseTool the SDK denies every other tool call that reaches it
	// (the deny message says to set CanUseTool or a permissive mode), unless
	// PermissionMode is "bypassPermissions" or SkipPermissions is true, in which
	// case they are allowed. The CLI still auto-approves what the mode itself
	// permits without asking. Set CanUseTool to take control of other tools.
	OnAskUser AskUserFunc

	// startEvent, when set, is the first event of the process (a Session's
	// EventStarted), queued before anything the process writes.
	startEvent *Event

	// onRead, when set, sees every stream line as it is read, before the
	// event queue: a Session uses it to know a transcript exists even when
	// its OnEvent lags behind.
	onRead func(*claudecli.StreamEvent)

	// goal, when set, is the Session's goal (see goal.go); goalLaunch is the
	// version withGoal put into this process's flags.
	goal       *goalKeeper
	goalLaunch int64

	// denyOtherTools is set by applyClientDefaults: OnAskUser without CanUseTool
	// and without a permissive mode (bypassPermissions / SkipPermissions).
	denyOtherTools bool

	// Hooks registers hook callbacks keyed by event name ("PreToolUse",
	// "PostToolUse", "Stop", …). Declared to the CLI via the initialize
	// handshake; the CLI then calls them over the control protocol.
	Hooks map[string][]HookMatcher

	// Agents declares custom subagents inline (keyed by name), sent via the
	// initialize handshake. The main agent can delegate to them via the Task
	// tool — no .claude/agents files needed.
	Agents map[string]AgentDefinition

	// Skills is an allowlist of skill names available to the session, sent via
	// initialize. Nil means no restriction (all available skills).
	Skills []string

	// StderrFunc, when set, is called for each line the CLI writes to stderr, as
	// it is written, and the SDK stops forwarding stderr to the parent process.
	// This is the seam for capturing CLI diagnostics into a structured logger.
	// When nil, stderr is forwarded to os.Stderr — which a caller that doesn't
	// tail its own stderr will never see. It runs inline on the stderr reader —
	// keep it quick. (The session's exit error carries a stderr snippet either
	// way; see Close.)
	StderrFunc func(line string)

	// OnEvent, when set, receives every Event of the session in order: each
	// line the CLI writes, each message sent, and the process exit, for the
	// whole life of the process, not only during a Query. It is the seam for a
	// host that streams a session to a UI. It runs on one goroutine of the
	// client, which also feeds Query: keep it quick (copy and return).
	OnEvent func(Event)

	// Process, when set, is an agent that already runs (transport.Reattach
	// to a keeper): New neither starts nor initializes it. It must be a
	// transport.LineSource. Its output is read from the journal's start;
	// lines up to Committed (a seq the caller already handled) update the
	// session's state but produce no events. A control request the CLI
	// asked before the attach is handed to CanUseTool/OnAskUser/hooks only
	// if the keeper's snapshot still lists it as pending. The other Config
	// fields must match the ones the process was started with (hooks are
	// registered under the same ids).
	Process   transport.Process
	Committed int64

	Logger *slog.Logger
}

// Turn is the outcome of a single Query.
type Turn struct {
	// Text is the assistant's final result text for this turn.
	Text string
	// SessionID is the session this turn belongs to.
	SessionID string
	// TotalCostUSD is the cumulative cost reported at the turn's result.
	TotalCostUSD float64
	// NumTurns is the agentic turn count reported by the CLI.
	NumTurns int
	// IsError is true when the CLI reported a result-level error.
	IsError bool
	// Events are all stream events observed during this turn, in order.
	Events []claudecli.StreamEvent
}

// Client is an interactive Claude session. It is NOT safe for concurrent
// Query calls — turns are sequential — but Interrupt and Close may be called
// from other goroutines.
type Client struct {
	offer goalOffer // the goal this process was offered (goal.go)

	cfg        Config
	proc       transport.Process
	stdin      io.WriteCloser
	stderrTail *tailBuffer

	busy atomic.Bool // a turn is running or a message waits (see Busy)

	// results counts the result lines read so far. Each event carries the
	// count at the time it was read (Event.epoch), so a Query can skip the
	// events of turns that ended before it started, even when the pump has
	// not handed them out yet.
	results atomic.Int64

	// Turn accounting by the CLI's echoes (--replay-user-messages), under
	// turnMu: sent counts messages written, taken the echoes read and the
	// messages a hook refused (those get no echo), open is true from either
	// to the next result. A CLI (or a fake) that never echoes leaves echoing
	// false: then busy runs from a write to the next result, as before echoes
	// were used.
	sendMu    sync.Mutex // one Send at a time: write order = sequence order
	turnMu    sync.Mutex
	turnCond  *sync.Cond // on turnMu; signalled when announced grows
	sent      int64
	announced int64 // messages whose EventSent is queued
	taken     int64
	open      bool
	echoing   bool
	// tasks are the background tasks (sub-agents, shell commands) running
	// now, in the order they started; under turnMu. See Tasks.
	tasks []claudecli.TaskEvent
	// ownTurnDue: a background task ended while no turn ran, so the CLI
	// will start a turn by itself; busy until its result. interrupted: an
	// Interrupt since the last write, whose killed tasks get no such turn.
	ownTurnDue  bool
	interrupted bool

	// waiter is the Query that wants this turn's stream events, if any.
	waiterMu sync.Mutex
	waiter   *turnWaiter
	pumped   chan struct{} // closed when pump has delivered the last event

	writeMu sync.Mutex // serializes writes to stdin
	queryMu sync.Mutex // single-flight Query

	reqCounter atomic.Int64

	pendingMu sync.Mutex
	pending   map[string]chan *controlResponse

	hookCallbacks map[string]HookCallback // callback_id -> callback

	// baseCtx is the parent of every callback's context; cancelled by Close
	// and when the process ends. inflight cancels one callback whose request
	// the CLI withdrew (control_cancel_request).
	baseCtx    context.Context
	baseCancel context.CancelFunc
	inflightMu sync.Mutex
	inflight   map[string]*inflightReq

	waitOnce sync.Once
	waitErr  error
	done     chan struct{}
	closing  chan struct{} // closed when Close starts; the pump then drops events
	closed   atomic.Bool
	// detaching is set before Detach cancels the callbacks: the agent lives
	// on, so a cancelled callback must not answer its request.
	detaching atomic.Bool

	// caughtUp closes once a kept process's journal, as it was at attach,
	// is read (lineLoop); New waits for it.
	caughtUp     chan struct{}
	caughtUpOnce sync.Once
	catchErr     error // set before caughtUp closes when the journal could not be read
	unresolved   error // kept: writes whose outcome the journal never recorded
	// Recent identified inputs, reconstructed on replay under turnMu.
	inputs    []commandInput
	keeperID  string      // kept: KeeperID of the keeper, on every event with a Seq
	priorCost float64     // kept, under qmu: total_cost_usd of the last committed result
	priorSent bool        // under qmu: priorCost went out on an event
	lineOut   func(Event) // lineLoop's ordered output (kept processes); read loop only
	kept      bool        // the process is a LineSource: lineLoop publishes the replayable events

	// The read loop never blocks on a consumer: it appends to q and pump
	// hands each event to OnEvent and to a waiting Query. An abandoned Query
	// therefore cannot stall stdout, and the process can always be reaped.
	qmu   sync.Mutex
	qcond *sync.Cond
	q     []Event
	qeof  bool
	runID string // remote-teardown tag; "" for transports without Terminator
}

const (
	defaultBinary  = "claude"
	defaultModel   = "sonnet"
	defaultTurns   = 50
	defaultStartTO = 30 * time.Second
	scanBuf        = 64 * 1024 * 1024
)

// New starts a Claude CLI process in interactive stream-json mode.
func New(ctx context.Context, cfg Config) (*Client, error) {
	if err := cfg.checkSession(); err != nil {
		return nil, err
	}
	applyClientDefaults(&cfg)

	args := buildClientArgs(cfg)

	var env []string
	if cfg.Entrypoint != "" {
		env = append(env, "CLAUDE_CODE_ENTRYPOINT="+cfg.Entrypoint)
	}
	env = append(env, cfg.Env...)

	var runID string
	if _, ok := cfg.Transport.(transport.Terminator); ok {
		runID = transport.NewRunID()
	}
	// Always retain the stderr tail so a dead session can say why it died; then
	// either hand lines to the caller's callback or keep the historical
	// passthrough to the parent's stderr.
	stderrTail := &tailBuffer{}
	var stderr io.Writer
	if cfg.StderrFunc != nil {
		stderr = io.MultiWriter(stderrTail, &cliout.LineWriter{Fn: cfg.StderrFunc})
	} else {
		stderr = io.MultiWriter(stderrTail, os.Stderr)
	}

	proc := cfg.Process
	if proc != nil {
		if _, ok := proc.(transport.LineSource); !ok {
			return nil, fmt.Errorf("client: Process %T is not a transport.LineSource", proc)
		}
		if a, ok := proc.(interface{ After() int64 }); ok && a.After() != 0 {
			return nil, fmt.Errorf("client: Process must replay the journal from the start (Reattach after 0, not %d)", a.After())
		}
		runID = ""
	} else {
		var err error
		proc, err = transport.Start(ctx, cfg.Transport, args, transport.CommandOpts{
			WorkDir: cfg.WorkDir,
			Env:     env,
			RunID:   runID,
		}, transport.Stdio{Stderr: stderr})
		if err != nil {
			return nil, fmt.Errorf("start claude: %w", err)
		}
	}
	stdin := proc.Stdin()
	var stdout io.Reader
	if _, ok := proc.(transport.LineSource); !ok {
		stdout = proc.Stdout() // a LineSource is read line by line instead
	}

	c := &Client{
		cfg:           cfg,
		proc:          proc,
		runID:         runID,
		stdin:         stdin,
		stderrTail:    stderrTail,
		pumped:        make(chan struct{}),
		pending:       make(map[string]chan *controlResponse),
		hookCallbacks: make(map[string]HookCallback),
		done:          make(chan struct{}),
		closing:       make(chan struct{}),
		caughtUp:      make(chan struct{}),
	}
	c.qcond = sync.NewCond(&c.qmu)
	c.turnCond = sync.NewCond(&c.turnMu)
	c.baseCtx, c.baseCancel = context.WithCancel(context.Background())
	if cfg.startEvent != nil {
		c.enqueue(*cfg.startEvent)
	}

	go c.pump()
	if e, ok := proc.(interface{ Epoch() int64 }); ok && e.Epoch() > 1 {
		// Control request ids of this controller never meet those of an
		// earlier one in the replay.
		c.reqCounter.Store(e.Epoch() << 32)
	}
	if cfg.Process != nil {
		// The CLI was initialized by the process's first controller; only
		// the hook callbacks are registered again, under the same ids,
		// before a replayed request can reach them.
		_ = c.buildHooksConfig()
	}
	if ls, ok := proc.(transport.LineSource); ok {
		c.kept = true
		if d, ok := proc.(interface{ Dir() string }); ok {
			c.keeperID = KeeperID(d.Dir())
		}
		go c.lineLoop(ls) // a keeper: lines carry their journal seq
	} else {
		go c.readLoop(stdout)
	}
	if cfg.Process != nil {
		// A Send before the replay is read would be numbered against a
		// state not rebuilt yet.
		select {
		case <-c.caughtUp:
			if c.catchErr != nil {
				_ = c.Detach()
				return nil, fmt.Errorf("client: reading the kept process's journal: %w", c.catchErr)
			}
			// The events of the journal at attach (pending approvals
			// among them) reach OnEvent before New returns.
			c.flush()
		case <-ctx.Done():
			_ = c.Detach()
			return nil, fmt.Errorf("client: reading the kept process's journal: %w", ctx.Err())
		}
		return c, nil
	}

	// When permission/hook callbacks, inline agents, or a skills allowlist are
	// configured, the CLI must learn about them via the initialize handshake
	// before the first turn.
	if cfg.routesPermissions() || len(cfg.Hooks) > 0 || len(cfg.Agents) > 0 || cfg.Skills != nil || cfg.goal != nil {
		ictx, icancel := context.WithTimeout(ctx, cfg.StartTimeout)
		defer icancel()
		if _, err := c.Initialize(ictx); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("initialize control protocol: %w", err)
		}
	}

	return c, nil
}

// routesPermissions reports whether the session must route tool permission
// prompts to the SDK (--permission-prompt-tool stdio).
func (c Config) routesPermissions() bool { return c.CanUseTool != nil || c.OnAskUser != nil }

func applyClientDefaults(cfg *Config) {
	if cfg.Binary == "" {
		cfg.Binary = defaultBinary
	}
	if cfg.Model == "" {
		cfg.Model = defaultModel
	}
	if cfg.MaxTurns == 0 {
		cfg.MaxTurns = defaultTurns
	}
	if cfg.StartTimeout == 0 {
		cfg.StartTimeout = defaultStartTO
	}
	if cfg.ControlTimeout == 0 {
		cfg.ControlTimeout = defaultControlTimeout
	}
	if cfg.Transport == nil {
		cfg.Transport = transport.Local{Binary: cfg.Binary}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	// Permission routing wins: with a can_use_tool callback the SDK must see
	// permission prompts, so never bypass them.
	if cfg.routesPermissions() {
		cfg.denyOtherTools = cfg.CanUseTool == nil && !cfg.SkipPermissions &&
			cfg.PermissionMode != "bypassPermissions"
		cfg.SkipPermissions = false
		if cfg.PermissionMode == "" {
			cfg.PermissionMode = "default"
		}
		return
	}
	// Otherwise SkipPermissions defaults to true unless a permission mode is
	// set — New cannot distinguish unset from false, so the documented default
	// is true and applied only when no permission mode is requested.
	if !cfg.SkipPermissions && cfg.PermissionMode == "" {
		cfg.SkipPermissions = true
	}
}

func buildClientArgs(cfg Config) []string {
	args := []string{
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		// The CLI echoes each user message when it takes it into a turn: the
		// echo, not the time of the write, says which turn a message is in.
		"--replay-user-messages",
		"--model", cfg.Model,
		"--max-turns", strconv.Itoa(cfg.MaxTurns),
	}
	if cfg.SkipPermissions {
		args = append(args, "--dangerously-skip-permissions")
	}
	if cfg.PermissionMode != "" {
		args = append(args, "--permission-mode", cfg.PermissionMode)
	}
	if cfg.routesPermissions() {
		// Route tool-permission prompts to us over the control protocol.
		args = append(args, "--permission-prompt-tool", "stdio")
	}
	if cfg.Resume != "" {
		args = append(args, "--resume", cfg.Resume)
		if cfg.ForkSession {
			args = append(args, "--fork-session")
		}
	}
	if cfg.SessionID != "" {
		args = append(args, "--session-id", cfg.SessionID)
	}
	if cfg.MCPConfigPath != "" {
		args = append(args, "--mcp-config", cfg.MCPConfigPath)
	}
	for _, tool := range cfg.AllowedTools {
		args = append(args, "--allowedTools", tool)
	}
	if cfg.SystemPrompt != "" {
		args = append(args, "--system-prompt", cfg.SystemPrompt)
	}
	if cfg.IncludePartialMessages {
		args = append(args, "--include-partial-messages")
	}
	if cfg.IncludeHookEvents {
		args = append(args, "--include-hook-events")
	}
	args = append(args, cfg.ExtraArgs...)
	return args
}

// readLoop scans stdout, routes control_response lines to the pending waiter
// for their request_id, and fans the rest out on c.events as stream events,
// until EOF. Then it records the process exit status and closes the channels.
func (c *Client) readLoop(stdout io.Reader) {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, scanBuf), scanBuf)
	for scanner.Scan() {
		line := scanner.Bytes()
		cp := make([]byte, len(line))
		copy(cp, line)
		c.handleLine(cp, 0, true, true)
	}
	c.ended()
}

// handleLine handles one line the CLI wrote. emit=false updates the state
// only (a replayed line the caller already handled); control=false does not
// hand a control request to the callbacks (one already settled).
func (c *Client) handleLine(cp []byte, seq int64, emit, control bool) {
	// Lightweight type probe before full parsing.
	var probe struct {
		Type      string `json:"type"`
		RequestID string `json:"request_id"`
	}
	_ = json.Unmarshal(cp, &probe)

	switch probe.Type {
	case "control_response":
		c.goalEvent(c.goalStarted(cp), seq, emit)
		c.routeControlResponse(cp)
		return
	case "control_cancel_request":
		c.handleControlCancel(cp)
		return
	case "control_request":
		// CLI is asking us to decide something (permission/hook). Handle
		// off the read loop so a slow callback doesn't stall stdout.
		if control {
			c.startControlAt(cp, seq, emit)
		}
		return
	}
	if ev := claudecli.ParseStreamLine(cp); ev != nil {
		goal := c.goalLine(ev)
		if c.cfg.onRead != nil && emit {
			c.cfg.onRead(ev)
		}
		e := c.account(ev)
		e.Seq = seq
		if emit {
			if c.lineOut != nil {
				c.lineOut(e) // a kept process: in seq order with held writes
			} else {
				c.enqueue(e)
			}
		}
		c.goalEvent(goal, seq, emit)
	}
}

// lineLoop reads a kept process (a LineSource): the journal from its
// start, then live lines.
//
// Every event that a later host must be able to replay comes from a journal
// line, with its seq, in journal order, the same way live and replayed:
// EventSent from a user message written to the agent, EventPermission from
// the CLI's can_use_tool request, EventPermissionDone from the answer
// written to the agent (or the CLI's withdrawal). Events up to
// Config.Committed are not emitted. Callbacks only act; they publish
// nothing.
//
// The journal as it was at attach (snapshot LastSeq) rebuilds the state;
// nothing is dispatched until it has been read. Then the requests the
// keeper still lists as pending, and that no earlier host answered in the
// journal, go to the callbacks once, and caughtUp closes. If the connection
// is lost before that, nothing is dispatched and New fails.
func (c *Client) lineLoop(ls transport.LineSource) {
	var snap keeper.Snapshot
	if s, ok := ls.(interface{ Snapshot() keeper.Snapshot }); ok {
		snap = s.Snapshot()
	}
	pending := map[string]bool{}
	for _, p := range snap.Pending {
		pending[p.RequestID] = true
	}
	st := &keptState{c: c, perms: map[string]PermissionEvent{}, settled: map[string]bool{}, waitIn: map[int64]waitingIn{}}
	c.lineOut = st.out
	type held struct {
		id   string
		line []byte
		seq  int64
	}
	var hold []held
	caught, dispatch := false, false
	// tryDispatch hands the held requests to the callbacks once the journal
	// at attach is read, except those an earlier host answered (settled) and
	// those whose answer is written but its outcome not known yet.
	tryDispatch := func() {
		if !dispatch {
			return
		}
		rest := hold[:0]
		for _, h := range hold {
			switch {
			case st.settled[h.id]:
			case st.answering(h.id):
				rest = append(rest, h)
			default:
				if pe, ok := st.perms[h.id]; ok && h.seq <= c.cfg.Committed {
					// Still pending, its announcement committed: announced
					// again (same Seq) so this host knows it before its
					// callback runs. A consumer drops the repeat by seq.
					st.out(Event{Kind: EventPermission, Permission: &pe, Seq: h.seq})
				}
				c.startControlAt(h.line, 0, false)
			}
		}
		hold = rest
	}
	catchUp := func(d bool) {
		caught, dispatch = true, d
		if !d {
			hold = nil
		}
		tryDispatch()
		c.caughtUpOnce.Do(func() { close(c.caughtUp) })
	}
	if snap.LastSeq == 0 {
		catchUp(true)
	}
	// process applies one line that is not a write (agent output) in
	// journal order.
	process := func(l transport.Line) {
		replayed := l.Seq <= snap.LastSeq
		emit := l.Seq > c.cfg.Committed
		if l.Partial || l.Meta {
			return
		}
		var p struct {
			Type      string `json:"type"`
			RequestID string `json:"request_id"`
		}
		_ = json.Unmarshal(l.Text, &p)
		switch p.Type {
		case "control_request":
			var req incomingControlRequest
			_ = json.Unmarshal(l.Text, &req)
			if pe, ok := permissionEventOf(req); ok {
				st.perms[req.RequestID] = pe
				if emit {
					// Answered before the attach: history, nobody may
					// answer it again.
					st.out(Event{Kind: EventPermission, Permission: &pe, Seq: l.Seq, Settled: replayed && !pending[req.RequestID]})
				}
			}
			switch {
			case !replayed:
				c.startControlAt(l.Text, l.Seq, false)
			case pending[req.RequestID]:
				hold = append(hold, held{req.RequestID, l.Text, l.Seq})
			}
		case "control_cancel_request":
			c.settle(st, p.RequestID, PermissionEvent{Outcome: "cancelled"}, l.Seq, emit)
			c.handleLine(l.Text, l.Seq, false, false)
		default:
			if !emit && p.Type == "result" {
				// A committed turn's cost: total_cost_usd runs over the
				// process, so the next emitted turn's cost is measured from it.
				if se := claudecli.ParseStreamLine(l.Text); se != nil {
					c.qmu.Lock()
					c.priorCost = se.Cost()
					c.qmu.Unlock()
				}
			}
			c.handleLine(l.Text, l.Seq, emit, false)
		}
	}
	// A write is applied only once its done record says it reached the
	// agent. Until then it and every line after it wait in queue, so state
	// and events follow journal order exactly.
	var queue []transport.Line
	outcome := map[int64]bool{} // write seq -> reached the agent
	var lastRead int64
	ending := false
	drain := func() {
		for len(queue) > 0 {
			h := queue[0]
			if !caught && !ending && h.Seq > snap.LastSeq {
				catchUp(true) // everything through LastSeq is applied
			}
			if h.In {
				ok, known := outcome[h.Seq]
				if !known {
					break
				}
				delete(outcome, h.Seq)
				w := st.waitIn[h.Seq]
				delete(st.waitIn, h.Seq)
				switch {
				case ok:
					c.inLine(h.Text, h.Seq, w.replayed, h.Seq > c.cfg.Committed, h.Note, st)
				case !w.replayed && w.user:
					c.unsend() // this host counted it at Send; it never reached the agent
				}
			} else {
				process(h)
			}
			queue = queue[1:]
		}
		// Caught up once every line through LastSeq is applied, which may
		// take reading a later done record for a write before it.
		if !caught && !ending && lastRead >= snap.LastSeq && (len(queue) == 0 || queue[0].Seq > snap.LastSeq) {
			catchUp(true)
		}
		tryDispatch()
	}
	for {
		// Read to the end (the exit record or a lost connection), not to
		// Close: Wait needs the exit.
		l, err := ls.NextLine(context.Background())
		if err != nil {
			ending = true
			// What the agent wrote happened; writes with no recorded
			// outcome are not applied, and the exit says so.
			n := 0
			for _, h := range queue {
				if h.In {
					if _, known := outcome[h.Seq]; !known {
						n++
						continue
					}
				}
				queue = []transport.Line{h}
				drain()
			}
			queue = nil
			if !caught {
				if errors.Is(err, io.EOF) {
					catchUp(false) // the agent exited: a complete, final state
				} else {
					c.catchErr = err // a partial journal: dispatch nothing
					c.caughtUpOnce.Do(func() { close(c.caughtUp) })
				}
			}
			if n > 0 {
				c.unresolved = fmt.Errorf("%w: %d write(s) to the agent with no recorded outcome", ErrMaybeSent, n)
			}
			break
		}
		replayed := l.Seq <= snap.LastSeq
		lastRead = l.Seq
		switch {
		case l.Done:
			outcome[l.Ref] = !l.Failed
		case l.In:
			st.waitIn[l.Seq] = waitingIn{replayed: replayed, user: isUserLine(l.Text), respID: responseID(l.Text)}
			queue = append(queue, l)
		default:
			queue = append(queue, l)
		}
		drain()
	}
	c.ended()
}

// keptState is what lineLoop knows of a kept process: its permission
// requests, and the writes whose outcome it waits for.
type keptState struct {
	c       *Client
	perms   map[string]PermissionEvent // can_use_tool requests by id
	settled map[string]bool            // answered or withdrawn
	waitIn  map[int64]waitingIn        // writes by seq, outcome not applied yet
}

type waitingIn struct {
	replayed bool
	user     bool   // a user message
	respID   string // the request a control_response answers
}

// out emits e; lineLoop calls it in journal order.
func (st *keptState) out(e Event) { st.c.enqueue(e) }

// answering: an answer to request id is written, its outcome not known.
func (st *keptState) answering(id string) bool {
	for _, w := range st.waitIn {
		if w.respID == id {
			return true
		}
	}
	return false
}

func isUserLine(line []byte) bool {
	var p struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(line, &p) == nil && p.Type == "user"
}

// unsend takes back a message Send counted that did not reach the agent.
func (c *Client) unsend() {
	c.turnMu.Lock()
	defer c.turnMu.Unlock()
	if c.sent > c.taken {
		c.sent--
		if c.announced > c.sent {
			c.announced = c.sent
		}
	}
	c.busy.Store(c.open || c.ownTurnDue || (c.echoing && c.taken < c.sent))
}

// responseID is the request id a control_response line answers.
func responseID(line []byte) string {
	var p struct {
		Type     string `json:"type"`
		Response struct {
			RequestID string `json:"request_id"`
		} `json:"response"`
	}
	if json.Unmarshal(line, &p) != nil || p.Type != "control_response" {
		return ""
	}
	return p.Response.RequestID
}

// settle emits EventPermissionDone once per request.
func (c *Client) settle(st *keptState, id string, outcome PermissionEvent, seq int64, emit bool) {
	pe, ok := st.perms[id]
	if st.settled[id] {
		return
	}
	st.settled[id] = true
	if !ok || !emit {
		return
	}
	pe.Outcome, pe.Message = outcome.Outcome, outcome.Message
	st.out(Event{Kind: EventPermissionDone, Permission: &pe, Seq: seq})
}

// inLine handles a line written to a kept agent, by this host (live) or an
// earlier one (replayed): a user message is EventSent, and counted as sent
// when an earlier host sent it; a control_response settles its request; an
// earlier host's interrupt is noted.
func (c *Client) inLine(line []byte, seq int64, replayed, emit bool, note string, st *keptState) {
	var p struct {
		UUID      string `json:"uuid"`
		Type      string `json:"type"`
		RequestID string `json:"request_id"`
		Request   struct {
			Subtype string `json:"subtype"`
		} `json:"request"`
		Response struct {
			Subtype   string         `json:"subtype"`
			RequestID string         `json:"request_id"`
			Error     string         `json:"error"`
			Response  map[string]any `json:"response"`
		} `json:"response"`
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &p) != nil {
		return
	}
	if note != "" {
		c.goalNote(note, p.RequestID)
	}
	switch p.Type {
	case "control_response":
		out := PermissionEvent{Outcome: "error", Message: p.Response.Error}
		if p.Response.Subtype == "success" {
			out.Outcome, _ = p.Response.Response["behavior"].(string)
			out.Message, _ = p.Response.Response["message"].(string)
		}
		if note == noteTimeout {
			out.Outcome = "timeout"
		}
		c.settle(st, p.Response.RequestID, out, seq, emit)
	case "control_request":
		if p.Request.Subtype == "interrupt" {
			c.turnMu.Lock()
			c.interrupted, c.ownTurnDue = true, false
			c.turnMu.Unlock()
		}
	case "user":
		c.turnMu.Lock()
		if p.UUID != "" {
			if len(c.inputs) == commandWindow {
				c.inputs = c.inputs[1:]
			}
			c.inputs = append(c.inputs, commandInput{seq: seq, uuid: p.UUID})
		}
		steer := c.busy.Load()
		if replayed {
			c.sent++
			c.announced = c.sent
			c.interrupted = false
			c.busy.Store(true)
		} else {
			steer = c.open // a turn ran when the agent took it
		}
		c.turnMu.Unlock()
		if emit {
			st.out(Event{Kind: EventSent, Text: contentText(p.Message.Content), Steer: steer, Seq: seq})
		}
	}
}

// Detach leaves a kept agent (a keeper process, see transport.Keeper)
// running and ends this client: its pending callbacks are cancelled, their
// requests stay unanswered, and EventExited follows. An answer given at that
// moment may not reach the agent; its request then stays open too. A later
// client takes the agent over with Config.Process = transport.Reattach(...).
// Other processes cannot detach.
func (c *Client) Detach() error {
	d, ok := c.proc.(interface{ Detach() error })
	if !ok {
		return fmt.Errorf("client: %T cannot detach", c.proc)
	}
	if c.closed.Swap(true) {
		return nil
	}
	close(c.closing)
	c.detaching.Store(true)
	c.baseCancel()
	err := d.Detach()
	<-c.done
	return err
}

// ended runs when the process's output ended.
func (c *Client) ended() {
	werr := c.proc.Wait()
	c.waitOnce.Do(func() { c.waitErr = werr })
	c.failPending(fmt.Errorf("process ended"))
	c.baseCancel()
	c.turnMu.Lock()
	c.busy.Store(false)
	c.tasks, c.ownTurnDue = nil, false // the process took them with it
	c.turnMu.Unlock()
	ev := Event{Kind: EventExited, Err: c.exitErr()}
	if k, ok := c.proc.(interface{ AgentRuns() bool }); ok {
		ev.Detached = k.AgentRuns()
	}
	c.enqueue(ev)
	c.qmu.Lock()
	c.qeof = true
	c.qcond.Signal()
	c.qmu.Unlock()
	close(c.done)
}

// flush waits until OnEvent got every event enqueued before it.
func (c *Client) flush() {
	ch := make(chan struct{})
	c.enqueue(Event{Kind: eventBarrier, barrier: ch})
	select {
	case <-ch:
	case <-c.pumped:
	}
}

func (c *Client) enqueue(ev Event) {
	if ev.Time.IsZero() {
		ev.Time = time.Now()
	}
	if ev.Seq > 0 {
		ev.Keeper = c.keeperID
	}
	c.qmu.Lock()
	if c.qeof { // nothing follows EventExited
		c.qmu.Unlock()
		return
	}
	if c.kept && !c.priorSent && ev.Kind != EventStarted && ev.Kind != eventBarrier {
		ev.PriorCost, c.priorSent = c.priorCost, true
	}
	c.q = append(c.q, ev)
	c.qcond.Signal()
	c.qmu.Unlock()
}

// account updates the turn state for one line read from the CLI and returns
// its event. Only the read loop calls it.
func (c *Client) account(ev *claudecli.StreamEvent) Event {
	c.turnMu.Lock()
	defer c.turnMu.Unlock()
	if ev.Type == "user" && ev.IsReplay {
		c.awaitSent()
		// The CLI took a message: into the running turn when one is open,
		// else as the start of a new turn.
		steer := c.open
		if ev.UUID != "" {
			for i := len(c.inputs) - 1; i >= 0; i-- {
				if c.inputs[i].uuid == ev.UUID {
					c.inputs[i].accepted = true
					break
				}
			}
		}
		c.taken++
		c.open, c.echoing = true, true
		c.busy.Store(true)
		return Event{Kind: EventAccepted, Stream: ev, Text: userText(ev), Steer: steer}
	}
	if _, refused := ev.PromptRefusal(); refused && c.taken < c.sent {
		// A message the CLI is done with but never echoes: without counting
		// it, everything after would wait for that echo. Its turn, if it
		// has one, ends with a result like any other.
		c.awaitSent()
		c.taken++
		c.open, c.echoing = true, true
		c.busy.Store(true)
	}
	e := Event{Kind: EventStream, Stream: ev, epoch: c.results.Load(), taken: c.taken, echoing: c.echoing}
	if t := ev.Task(); t != nil {
		known := slices.IndexFunc(c.tasks, func(o claudecli.TaskEvent) bool { return o.TaskID == t.TaskID })
		switch {
		// Gone at its notification, not at a task_updated before it: the
		// notification is what announces the CLI's own turn, so the
		// session never looks idle in between.
		case t.Kind == "notification" && known >= 0:
			c.tasks = slices.Delete(c.tasks, known, known+1)
		case t.Kind == "started" && known < 0:
			c.tasks = append(c.tasks, *t)
		}
		if t.Kind == "notification" && t.ParentTaskID == "" && c.echoing && !c.open && !c.interrupted {
			// A task of the main agent's ended (a sub-agent's own command
			// does not count): the CLI tells the agent with a turn of its
			// own; until it starts
			// (system/init) nothing would show that it is coming, and a
			// message sent now is folded into it (verified on 2.1.352).
			c.ownTurnDue = true
			c.busy.Store(true)
		}
	}
	if ev.Type == "system" && ev.Subtype == "init" && c.echoing && !c.open && (c.taken >= c.sent || c.ownTurnDue) {
		// A turn with no message of ours: the CLI starts one by itself when
		// a background task ends (verified on 2.1.352). It is busy like any
		// other, and a message sent now is folded into it; one sent after
		// the task's notification (ownTurnDue) is too, so its echo is a
		// steer even though it was written before this init.
		c.open = true
		c.busy.Store(true)
	}
	if ev.IsResult() {
		c.open, c.ownTurnDue = false, false
		c.results.Add(1)
		// A message written but not yet taken starts the next turn.
		c.busy.Store(c.echoing && c.taken < c.sent)
	}
	return e
}

// awaitSent makes EventSent come before the CLI's answer to the message: the
// CLI can write that before Send has queued the event. (Send queues it right
// after the write and takes no other lock in between.) Callers hold turnMu.
func (c *Client) awaitSent() {
	for c.turnCond != nil && c.announced <= c.taken && c.taken < c.sent {
		c.turnCond.Wait()
	}
}

// userText is the text of a user line's message.
func userText(ev *claudecli.StreamEvent) string {
	var m struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(ev.Message, &m) != nil {
		return ""
	}
	var s string
	if json.Unmarshal(m.Content, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	_ = json.Unmarshal(m.Content, &blocks)
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// turnWaiter is a Query waiting for the stream events of its turn.
type turnWaiter struct {
	from int64 // results read when the Query started; older events are not its own
	seq  int64 // its message's number (Client.sent), once written; under waiterMu
	ch   chan turnLine
	gone chan struct{} // closed when the Query returns

	// Seen since the last result; under waiterMu.
	prompt  string
	echoed  bool                     // the CLI took a message with this prompt
	refusal *claudecli.PromptRefusal // a hook refused some message
}

// turnLine is one stream event for a Query. refused is set on the result
// when a hook refused the Query's own message.
type turnLine struct {
	ev      *claudecli.StreamEvent
	refused *claudecli.PromptRefusal
}

// see notes whether the Query's message was taken or refused, and on a result
// returns the refusal if it was the Query's. The CLI does not name the
// message it refused, and in a running turn the refusal can come before the
// echo of an earlier message; so it is the Query's when the turn ends with no
// echo of the prompt. Callers hold waiterMu.
func (w *turnWaiter) see(ev Event) *claudecli.PromptRefusal {
	if ev.Kind == EventAccepted {
		w.echoed = w.echoed || strings.TrimSpace(ev.Text) == strings.TrimSpace(w.prompt)
		return nil
	}
	if ev.Kind != EventStream {
		return nil
	}
	if r, ok := ev.Stream.PromptRefusal(); ok {
		w.refusal = &r
	}
	if !ev.Stream.IsResult() {
		return nil
	}
	refused := w.refusal
	if w.echoed {
		refused = nil
	}
	w.echoed, w.refusal = false, nil
	return refused
}

// pump hands queued events, in order, to OnEvent and to the waiting Query,
// and closes c.pumped once the read loop has ended and the queue is drained.
// Stream events that arrive while no Query waits go to OnEvent only.
func (c *Client) pump() {
	defer close(c.pumped)
	for {
		c.qmu.Lock()
		for len(c.q) == 0 && !c.qeof {
			c.qcond.Wait()
		}
		if len(c.q) == 0 {
			c.qmu.Unlock()
			return
		}
		ev := c.q[0]
		c.q[0] = Event{}
		c.q = c.q[1:]
		c.qmu.Unlock()
		if ev.Kind == eventBarrier {
			close(ev.barrier)
			continue
		}
		if c.cfg.OnEvent != nil {
			c.cfg.OnEvent(ev)
		}
		c.waiterMu.Lock()
		w := c.waiter
		var refused *claudecli.PromptRefusal
		if w != nil {
			refused = w.see(ev)
		}
		ok := w != nil && ev.Kind == EventStream && w.wants(ev)
		c.waiterMu.Unlock()
		if !ok {
			continue
		}
		select {
		case w.ch <- turnLine{ev: ev.Stream, refused: refused}:
		case <-w.gone:
		case <-c.closing:
		}
	}
}

// wants reports whether a stream event belongs to the waiting Query's turn.
// When the CLI echoes, that is everything read after the echo (or refusal) of
// the Query's own message, so a result the CLI printed before taking the
// message (the end of an earlier turn) is never taken for its answer. Without
// echoes it is everything read after the Query started. Callers hold waiterMu.
func (w *turnWaiter) wants(ev Event) bool {
	if ev.echoing {
		return w.seq > 0 && ev.taken >= w.seq
	}
	return ev.epoch >= w.from
}

// userMessage is the stdin envelope for a user turn.
type userMessage struct {
	UUID    string          `json:"uuid,omitempty"`
	Type    string          `json:"type"`
	Message userMessageBody `json:"message"`
}
type userMessageBody struct {
	Role    string `json:"role"`
	Content any    `json:"content"` // a string, or []inputBlock
}

func (c *Client) writeLine(v any) error { return c.writeLineNote(v, "") }

// writeLineNote writes v, with note journaled beside it when stdin is a
// keeper's (a note is never sent to the agent).
func (c *Client) writeLineNote(v any, note string) error {
	return c.writeCommand(context.Background(), "", v, note)
}

type commandWriter interface {
	LookupCommand(context.Context, string) (int64, error)
	WriteCommand(context.Context, string, []byte) (int, error)
}

func (c *Client) writeCommand(ctx context.Context, id string, v any, note string) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	b = append(b, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if w, ok := c.stdin.(commandWriter); ok && id != "" {
		_, err = w.WriteCommand(ctx, id, b)
	} else if nw, ok := c.stdin.(interface {
		WriteNote([]byte, string) (int, error)
	}); ok && note != "" {
		_, err = nw.WriteNote(b, note)
	} else {
		_, err = c.stdin.Write(b)
	}
	if err != nil {
		return fmt.Errorf("write stdin: %w", err)
	}
	return nil
}

// Query sends a user turn (as Send does) and blocks until the next result
// event, returning the accumulated Turn. onEvent, if non-nil, is called for
// every stream event of this turn (assistant deltas, system, result) as they
// arrive — the seam for live UI or heartbeats. Concurrent Query calls are
// serialized. If a turn started by Send is still running, the CLI may fold
// this prompt into it (see EventAccepted) and Query returns at that turn's
// result. The turn's events start at the CLI's echo of the prompt; lines the
// CLI wrote before it took the prompt go to Config.OnEvent only, except
// before the process's first echo (its first system/init may then be in
// Turn.Events). A result is never taken from a turn before the prompt's.
// Events that arrive between Query calls are not part of any Turn; see
// Config.OnEvent. If a UserPromptSubmit hook refuses the prompt, Query returns
// a *claudecli.RefusedError at that result; the session can be used on.
func (c *Client) Query(ctx context.Context, prompt string, onEvent func(claudecli.StreamEvent)) (*Turn, error) {
	c.queryMu.Lock()
	defer c.queryMu.Unlock()

	if c.closed.Load() {
		return nil, fmt.Errorf("client is closed")
	}

	w := &turnWaiter{ch: make(chan turnLine), gone: make(chan struct{}), prompt: prompt}
	c.waiterMu.Lock()
	w.from = c.results.Load()
	c.waiter = w
	c.waiterMu.Unlock()
	defer func() {
		c.waiterMu.Lock()
		c.waiter = nil
		c.waiterMu.Unlock()
		close(w.gone)
	}()

	err := c.send(ctx, prompt, func(seq int64) {
		c.waiterMu.Lock()
		w.seq = seq
		c.waiterMu.Unlock()
	})
	if err != nil {
		return nil, err
	}

	turn := &Turn{}
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-c.pumped:
			return nil, fmt.Errorf("claude process ended before result: %w", c.exitErr())
		case l := <-w.ch:
			ev := l.ev
			turn.Events = append(turn.Events, *ev)
			if onEvent != nil {
				onEvent(*ev)
			}
			if status, ok := ev.AuthFailure(); ok {
				// The CLI would retry a rejected key for minutes; end the turn
				// now. The session is unusable until the key is fixed: Close it.
				return turn, &claudecli.AuthError{Status: status, SessionID: ev.SessionID}
			}
			if ev.IsResult() {
				turn.Text = ev.Result
				turn.SessionID = ev.SessionID
				turn.TotalCostUSD = ev.Cost()
				turn.NumTurns = ev.NumTurns
				turn.IsError = ev.IsError
				if turn.Text == "" {
					turn.Text = assistantTextOf(turn.Events)
				}
				if l.refused != nil {
					return turn, &claudecli.RefusedError{PromptRefusal: *l.refused, SessionID: ev.SessionID}
				}
				return turn, nil
			}
		}
	}
}

func shutdownWait(d, fallback time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return fallback
}

// Close shuts the session down: closes stdin (signalling EOF), waits briefly
// for graceful exit, then kills the process group. Safe to call multiple times.
// A non-nil error reports a non-zero exit, with the tail of the CLI's stderr
// appended so the failure is diagnosable.
func (c *Client) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	close(c.closing)
	c.baseCancel()
	_ = c.stdin.Close()

	select {
	case <-c.done:
		// A non-zero exit of the local proxy (ssh dropped, docker exec killed)
		// can leave the remote claude running; sweep it. Clean exits removed
		// their own bookkeeping.
		if c.waitErr != nil {
			c.terminateRemote()
		}
		return c.exitErr()
	case <-time.After(shutdownWait(c.cfg.ExitWait, 5*time.Second)):
		var rw sync.WaitGroup
		rw.Add(1)
		go func() { defer rw.Done(); c.terminateRemote() }()
		c.proc.Stop(shutdownWait(c.cfg.TerminateGrace, 2*time.Second), c.done)
		<-c.done
		rw.Wait()
		return c.exitErr()
	}
}

// terminateTimeout bounds the best-effort remote cleanup in Close.
var terminateTimeout = 15 * time.Second

// terminateRemote stops the remote claude via the transport's Terminator, if it
// has one. Best-effort: bounded by terminateTimeout, errors only logged.
func (c *Client) terminateRemote() {
	term, ok := c.cfg.Transport.(transport.Terminator)
	if !ok || c.runID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), terminateTimeout)
	defer cancel()
	if err := term.Terminate(ctx, c.runID); err != nil {
		c.cfg.Logger.Warn("claude client: remote teardown failed", "run_id", c.runID, "err", err)
	}
}

// Wait blocks until the underlying process exits, returning its exit error.
func (c *Client) Wait() error {
	<-c.done
	return c.exitErr()
}

// exitErr reports how the session ended, attaching the CLI's stderr tail. Bare,
// cmd.Wait's error is just "exit status 1" — the process's own account of why it
// died is the whole diagnostic, and it is otherwise discarded.
func (c *Client) exitErr() error {
	c.waitOnce.Do(func() {}) // ensure waitErr is settled if readLoop set it
	if c.waitErr == nil {
		return c.unresolved
	}
	if c.unresolved != nil {
		return errors.Join(c.waitErr, c.unresolved)
	}
	if s := c.stderrTail.snippet(); s != "" {
		return fmt.Errorf("%w: %s", c.waitErr, s)
	}
	return c.waitErr
}

func assistantTextOf(events []claudecli.StreamEvent) string {
	var s string
	for i := range events {
		if events[i].IsSubagent() {
			continue // a sub-agent's words are not the turn's answer
		}
		if t := events[i].AssistantText(); t != "" {
			if s != "" {
				s += "\n"
			}
			s += t
		}
	}
	return s
}

// contentText is the text of a message content: a string, or the text
// blocks joined.
func contentText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &blocks)
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// KeeperID names the keeper serving dir: its pid and start time. Journal
// seqs are the keeper's own, so (KeeperID, Seq) names a line for good; a
// new keeper in the same directory starts its seqs over under a new id.
// Empty when dir holds no keeper.json.
func KeeperID(dir string) string {
	return keptdir.ID(dir)
}
