package claudehost

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/host"
	"github.com/i-am-hero-dev/agents/internal/fakeapi"
	"github.com/i-am-hero-dev/agents/internal/keepertest"
	"github.com/i-am-hero-dev/agents/keeper"
	"github.com/i-am-hero-dev/agents/providers/claude/client"
	"github.com/i-am-hero-dev/agents/transport"
)

// The test binary is also the keeper (AGENTS_TEST_KEEPER), the host that the
// tests kill (AGENTS_TEST_HOST) and, under the name "claude", the agent.
func TestMain(m *testing.M) {
	switch {
	case filepath.Base(os.Args[0]) == "claude": // first: it inherits the keeper's environment
		os.Exit(runFakeClaude(os.Args[1:]))
	case os.Getenv("AGENTS_TEST_KEEPER") == "1":
		os.Exit(keeper.Main(os.Args[1:], os.Stderr))
	case os.Getenv("AGENTS_TEST_HOST") != "":
		os.Exit(childHost())
	}
	os.Exit(m.Run())
}

// hostSetup is what a host process (the child, or the test after it) needs.
type hostSetup struct {
	Docker     *transport.DockerSandbox
	ID         string
	configure  func(*hostSetup, string)
	beforeKill func()

	Registry  string `json:"registry"`
	KeeperDir string `json:"keeper_dir"`
	Claude    string `json:"claude"` // the agent's program (not in Docker)
	// Unattended is the keeper's (0: keepertest.Unattended).
	Unattended time.Duration `json:"unattended,omitempty"`
	WorkDir    string        `json:"workdir"`
	Env        []string      `json:"env"`
	Consumer   string        `json:"consumer"` // file the consumer appends events to
	// The child crashes (os.Exit, nothing cleaned up) at event number
	// CrashAt: "before" it writes it, "write" after writing it and before
	// Commit, "commit" after Commit. Empty: it runs until killed.
	CrashAt   int    `json:"crash_at"`
	CrashWhen string `json:"crash_when"`
	// CrashKind, when set, crashes at the first event of that kind instead
	// of at event number CrashAt.
	CrashKind   agent.EventKind `json:"crash_kind,omitempty"`
	LoseBoth    bool            `json:"lose_both,omitempty"`
	BeforeAck   bool            `json:"before_ack,omitempty"`
	InterruptID string          `json:"interrupt_id,omitempty"`
	CommandID   string          `json:"command_id,omitempty"`
	Prompt      string          `json:"prompt"`
	// Mode is the permission mode (default bypassPermissions).
	Mode string `json:"mode,omitempty"`
	// Approving: the model asks for a Bash call that the host must allow.
	Approving bool `json:"approving,omitempty"`
	kill      bool // the test SIGKILLs the host (not sent to the child)

	// WaitSaved: before crashing, wait until the registry holds the turn's
	// cost (the watcher saved it ahead of the consumer's commit).
	WaitSaved bool `json:"wait_saved,omitempty"`
}

func (hs hostSetup) open(t testing.TB) *host.Host {
	reg, err := host.OpenRegistry(hs.Registry)
	if err != nil {
		t.Fatal(err)
	}
	h, err := host.New(host.Config{Registry: reg, Open: hs.opener()})
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range h.LoadErrors() {
		t.Fatal(err)
	}
	return h
}

func (hs hostSetup) opener() host.Opener {
	exe, _ := os.Executable()
	return func(spec host.Spec) (host.Session, error) {
		var tr transport.Transport = transport.Local{Binary: hs.Claude}
		if hs.Docker != nil {
			tr = *hs.Docker
		}
		session, err := Open(Config{SessionConfig: client.SessionConfig{
			Config: client.Config{
				Transport: tr, Model: "haiku", WorkDir: hs.WorkDir, Env: hs.Env,
				PermissionMode: hs.mode(),
			},
			ID: spec.ID, Existing: spec.Existing,
			Keeper: &transport.Keeper{
				KeeperArgv: []string{exe}, Env: []string{"AGENTS_TEST_KEEPER=1"},
				Dir: hs.KeeperDir, Tracker: "claude", Linger: 2 * time.Second, Unattended: cmp.Or(hs.Unattended, keepertest.Unattended),
			},
			Committed: CommittedFrom(spec.Committed),
		}, Counted: spec.Counted})
		if err == nil && hs.InterruptID != "" && os.Getenv("AGENTS_TEST_HOST") != "" {
			return &crashOnInterrupt{session, hs.Registry}, nil
		}
		return session, err
	}
}

// Crash after the provider has written, before the host sees its reply.
type crashOnInterrupt struct {
	*Session
	registry string
}

func (s *crashOnInterrupt) InterruptCommand(ctx context.Context, id, pin string) (agent.Outcome, error) {
	reg, err := host.OpenRegistry(s.registry)
	if err != nil {
		return agent.Outcome{}, err
	}
	records, errs := reg.Load()
	if len(errs) != 0 || len(records) != 1 || records[0].Recovery == nil || !records[0].Recovery.UserStop {
		return agent.Outcome{}, errors.New("stop not persisted before interrupt")
	}
	out, err := s.Session.InterruptCommand(ctx, id, pin)
	if err == nil && out.State == agent.Delivered {
		os.Exit(3)
	}
	return out, err
}

func (hs hostSetup) mode() string {
	if hs.Mode != "" {
		return hs.Mode
	}
	return "bypassPermissions"
}

// consumed is one line of the consumer file.
type consumed struct {
	Source *agent.Source   `json:"source"`
	Kind   agent.EventKind `json:"kind"`
	Text   string          `json:"text,omitempty"`
}

// consume follows session id from host seq after, writing every event to
// the consumer file and committing it, the way a hub does. It returns at
// the turn end or when ctx ends; crash makes it exit the process at a set
// point.
func consume(ctx context.Context, h *host.Host, id string, after int64, file string, crash func(n int, kind agent.EventKind, when string)) error {
	f, err := os.OpenFile(file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	s, err := h.Get(id)
	if err != nil {
		return err
	}
	if after < 0 {
		after = oldest(s.Log()) // from the oldest event this host has
	}
	ch, err := s.Events(ctx, after)
	if err != nil {
		return err
	}
	n := 0
	for e := range ch {
		n++
		crash(n, e.Kind, "before")
		b, _ := json.Marshal(consumed{Source: e.Source, Kind: e.Kind, Text: e.Text})
		if _, err := f.Write(append(b, '\n')); err != nil {
			return err
		}
		if err := f.Sync(); err != nil {
			return err
		}
		crash(n, e.Kind, "write")
		if err := h.Commit(id, e.Seq); err != nil {
			return err
		}
		crash(n, e.Kind, "commit")
		if e.Kind == agent.EventTurnEnd {
			return nil
		}
	}
	return ctx.Err()
}

// childHost is a host that starts the session, sends the prompt and
// consumes until it crashes or is killed.
func childHost() int {
	keepertest.ExitWithParent()
	var hs hostSetup
	if err := json.Unmarshal([]byte(os.Getenv("AGENTS_TEST_HOST")), &hs); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	t := &exitTB{}
	h := hs.open(t)
	ctx := context.Background()
	s, err := h.Create(host.Spec{ID: hs.ID})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	info := struct{ ID string }{s.ID()}
	if hs.LoseBoth {
		pin, err := h.Attach(ctx, info.ID)
		if err != nil || pin == "" {
			t.Fatal("attach", err)
		}
		in, err := keeper.ReadInfo(filepath.Join(hs.KeeperDir, "1"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(hs.Consumer, []byte(pin), 0600); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Kill(in.AgentPID, syscall.SIGSTOP); err != nil {
			t.Fatal(err)
		}
		_, err = h.SendCommand(ctx, info.ID, host.Command{ID: hs.CommandID, Keeper: pin, Text: blockedPrompt()})
		t.Fatal("first write returned before host kill", err)
	}
	if hs.CommandID != "" && !hs.BeforeAck {
		pin, attachErr := h.Attach(ctx, info.ID)
		if attachErr != nil || pin == "" {
			t.Fatal("attach", attachErr)
		}
		_, err = h.SendCommand(ctx, info.ID, host.Command{ID: hs.CommandID, Keeper: pin, Text: hs.Prompt})
	} else {
		err = h.Send(ctx, info.ID, hs.Prompt)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	crash := func(n int, kind agent.EventKind, when string) {
		if kind == agent.EventToolUse && when == "commit" {
			if hs.BeforeAck {
				// The write exceeds the pipe capacity. While the agent is stopped
				// the keeper can journal it but cannot acknowledge it.
				in, err := keeper.ReadInfo(filepath.Join(hs.KeeperDir, "1"))
				if err != nil {
					t.Fatal(err)
				}
				if err := syscall.Kill(in.AgentPID, syscall.SIGSTOP); err != nil {
					t.Fatal(err)
				}
				_, err = h.SendCommand(ctx, info.ID, host.Command{ID: hs.CommandID, Text: blockedPrompt()})
				t.Fatal("unexpected completion before host kill", err)
			}
			if hs.InterruptID != "" {
				out, err := h.InterruptCommand(ctx, info.ID, hs.InterruptID)
				if err != nil || out.State != agent.Delivered {
					t.Fatal("interrupt", out, err)
				}
				os.Exit(3)
			}
		}
		hit := n == hs.CrashAt
		if hs.CrashKind != "" {
			hit = kind == hs.CrashKind
		}
		if hit && when == hs.CrashWhen {
			if hs.WaitSaved {
				waitSpent(hs.Registry)
			}
			os.Exit(3) // a crash: no Shutdown, no detach
		}
	}
	if err := consume(ctx, h, info.ID, 0, hs.Consumer, crash); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	time.Sleep(time.Hour) // the test kills it
	return 0
}

// exitTB is the bit of testing.TB that hostSetup.open needs, in the child.
type exitTB struct{ testing.TB }

func (exitTB) Fatal(args ...any) { fmt.Fprintln(os.Stderr, args...); os.Exit(2) }

// slowModel answers a prompt with a Bash call that takes a while, then
// text; so a turn is still running when the host dies.
func slowModel(r fakeapi.Request) fakeapi.Reply {
	for _, m := range r.Messages {
		if len(m.ToolResults) > 0 {
			return fakeapi.Text("DONE: the command finished")
		}
	}
	return fakeapi.Tool("Bash", map[string]any{"command": "sleep 2; echo slept", "description": "wait"})
}

func readConsumed(t *testing.T, file string) []consumed {
	t.Helper()
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []consumed
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<24)
	for sc.Scan() {
		var c consumed
		if err := json.Unmarshal(sc.Bytes(), &c); err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

func srcKey(s *agent.Source) string {
	if s == nil {
		return ""
	}
	return s.Keeper + "/" + strconv.FormatInt(s.Seq, 10) + "/" + strconv.Itoa(s.Part)
}

// keptRun starts a child host on a fresh setup and returns it with the
// setup, once the child has exited (crash) or, when kill is set, once it
// consumed the tool call and was killed.
func keptRun(t *testing.T, crashAt int, when string, kill bool) hostSetup {
	return keptRunWith(t, crashAt, "", when, kill, false)
}

func keptRunWith(t *testing.T, crashAt int, crashKind agent.EventKind, when string, kill, approving bool) hostSetup {
	return keptRunOpt(t, func(hs *hostSetup) {
		hs.CrashAt, hs.CrashKind, hs.CrashWhen, hs.Approving = crashAt, crashKind, when, approving
		hs.kill = kill
	})
}

func keptRunOpt(t *testing.T, set func(*hostSetup)) hostSetup {
	t.Helper()
	var hs hostSetup
	set(&hs)
	home := t.TempDir()
	model := slowModel
	if hs.Approving {
		model = approvalModel
	}
	srv := fakeapi.Start(t, model)
	t.Cleanup(func() {
		if !hs.LoseBoth && len(srv.Requests()) == 0 {
			t.Error("claude never reached the fake API")
		}
	})
	base, err := os.MkdirTemp("/tmp", "kh") // a unix socket path is short on macOS
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	hs.Registry, hs.KeeperDir = filepath.Join(base, "reg"), filepath.Join(base, "k")
	hs.WorkDir, hs.Env, hs.Consumer = t.TempDir(), srv.Env(home), filepath.Join(base, "consumer.jsonl")
	if hs.configure != nil {
		hs.configure(&hs, srv.URL)
	} else {
		hs.Claude = keptClaude(t, base)
	}
	hs.Prompt = "Run the slow command."
	if hs.Approving {
		hs.Mode, hs.Prompt = "default", "Create the file."
	}
	t.Cleanup(func() { // the agent outlives its hosts by design; not this test
		dirs, _ := filepath.Glob(filepath.Join(hs.KeeperDir, "*"))
		for _, d := range dirs {
			keepertest.Kill(t, d)
		}
	})
	b, _ := json.Marshal(hs)
	exe, _ := os.Executable()
	cmd := exec.Command(exe, "-test.run=^$")
	cmd.Env = append(os.Environ(), "AGENTS_TEST_HOST="+string(b), "HOME="+home)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	deadline := time.After(2 * time.Minute)
	if hs.kill {
		// Killed mid-turn: once the consumer has the tool call, while the
		// command runs.
	poll:
		for {
			select {
			case err := <-waited:
				t.Fatalf("the host exited before it was killed: %v\n%s", err, stderr.String())
			case <-deadline:
				t.Fatalf("no tool call consumed\n%s", stderr.String())
			case <-time.After(20 * time.Millisecond):
			}
			if _, err := os.Stat(hs.Consumer); err != nil {
				continue
			}
			if hs.LoseBoth {
				if blockedInput(t, hs) {
					break poll
				}
				continue
			}
			for _, c := range readConsumed(t, hs.Consumer) {
				if c.Kind == agent.EventToolUse {
					if hs.BeforeAck && !blockedInput(t, hs) {
						continue
					}
					break poll
				}
			}
		}
		if hs.BeforeAck {
			in, err := keeper.ReadInfo(filepath.Join(hs.KeeperDir, "1"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := syscall.Kill(in.AgentPID, syscall.SIGCONT); err != nil {
					t.Error(err)
				}
			}()
		}
		if hs.beforeKill != nil {
			hs.beforeKill()
		}
		_ = cmd.Process.Kill()
		<-waited
	} else {
		select {
		case err := <-waited:
			if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 3 {
				t.Fatalf("the host did not crash where asked: %v\n%s", err, stderr.String())
			}
		case <-deadline:
			t.Fatalf("the host never crashed\n%s", stderr.String())
		}
	}
	return hs
}

// finish is the next host: it takes the agent over, consumes the rest of
// the turn, and checks the consumer saw every event of the journal once,
// in order (repeats of uncommitted events dropped by Source), against a
// third host that replays the whole journal.
func finish(t *testing.T, hs hostSetup) {
	t.Helper()
	committed := committedOf(t, hs.Registry)
	h := hs.open(t)
	infos := h.List()
	if len(infos) != 1 {
		t.Fatalf("sessions %+v", infos)
	}
	id := infos[0].Spec.ID
	if st := infos[0].State; st != agent.StateLive && st != agent.StateBusy {
		t.Fatalf("not taken over: %s", st)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if hs.Approving {
		// S5: the approval the agent asked for while no host was attached
		// is pending here, by its request id; allowing it lets the turn go on.
		s, err := h.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		pend := s.Pending()
		if len(pend) != 1 || pend[0].Tool != "Bash" || pend[0].ID == "" {
			t.Fatalf("pending after the take-over: %+v", pend)
		}
		if err := s.Approve(ctx, pend[0].ID, agent.Decision{Allow: true}); err != nil {
			t.Fatal(err)
		}
	}
	if err := consume(ctx, h, id, -1, hs.Consumer, func(int, agent.EventKind, string) {}); err != nil {
		t.Fatal(err)
	}
	if err := h.Shutdown(ctx); err != nil { // detaches: the agent runs on
		t.Fatal(err)
	}
	// Frozen now: the turns this host saw and what it counted. The CLI can
	// take a turn of its own after the first (it does when the Bash call
	// ends as a task), so the host may have counted more than the one turn
	// consume waited for; the reference must cover the same turns.
	spent := h.List()[0].SpentUSD
	turns := 0
	if s, err := h.Get(id); err == nil {
		evs, _ := s.Log().Since(oldest(s.Log()))
		for _, e := range evs {
			if e.Kind == agent.EventTurnEnd {
				turns++
			}
		}
	}
	turns = max(turns, 1)

	// The reference: a host with no commit point replays everything.
	ref := hs
	ref.Registry = hs.Registry + "-ref"
	copyRegistry(t, hs.Registry, ref.Registry)
	h3 := ref.open(t)
	defer h3.Shutdown(context.Background())
	evs := waitTurnEnds(t, h3, id, turns)
	var want []string
	var cost float64
	first := true // the consumer followed up to the first turn end only
	for _, e := range evs {
		if e.Source != nil && first {
			want = append(want, srcKey(e.Source))
		}
		if e.Kind == agent.EventTurnEnd {
			first = false
			if e.Turn != nil {
				cost += e.Turn.CostUSD
			}
		}
	}
	// Each turn's cost is counted once, whatever the crash.
	if cost <= 0 || spent < cost-1e-9 || spent > cost+1e-9 {
		t.Fatalf("spent %v, the turn cost %v", spent, cost)
	}

	seen := map[string]bool{}
	var got []string
	approvals := 0
	for _, c := range readConsumed(t, hs.Consumer) {
		if c.Source == nil {
			if c.Kind == agent.EventApproval || c.Kind == agent.EventApprovalDone {
				t.Fatalf("an approval event without a Source: %+v", c)
			}
			continue // the host's own events (started, stopped)
		}
		if c.Kind == agent.EventApproval && !seen[srcKey(c.Source)] {
			approvals++
		}
		k := srcKey(c.Source)
		if seen[k] {
			// Delivered before the crash and not committed: a repeat. A
			// committed event is never sent again, except the rest of the
			// committed line (CommittedFrom replays from it).
			if committed != nil && c.Source.Keeper == committed.Keeper && c.Source.Seq < committed.Seq {
				t.Fatalf("committed event %s delivered again (commit point %s)", k, srcKey(committed))
			}
			continue
		}
		seen[k] = true
		got = append(got, k)
	}
	if hs.Approving && approvals != 1 {
		t.Fatalf("the approval reached the consumer %d times", approvals)
	}
	if hs.Approving {
		if _, err := os.Stat(filepath.Join(hs.WorkDir, "approved.txt")); err != nil {
			t.Fatalf("the approved command did not run: %v", err)
		}
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("consumer saw\n%v\nthe journal has\n%v", got, want)
	}
}

func waitTurnEnd(t *testing.T, h *host.Host, id string) []agent.Event {
	return waitTurnEnds(t, h, id, 1)
}

// waitTurnEnds replays the session until its n-th turn end.
func waitTurnEnds(t *testing.T, h *host.Host, id string, n int) []agent.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	s, err := h.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	ch, err := s.Events(ctx, oldest(s.Log()))
	if err != nil {
		t.Fatal(err)
	}
	var out []agent.Event
	for e := range ch {
		out = append(out, e)
		if e.Kind == agent.EventTurnEnd {
			if n--; n == 0 {
				return out
			}
		}
	}
	t.Fatalf("no turn end in the replay: %v", ctx.Err())
	return nil
}

// copyRegistry copies the records without the commit point.
func copyRegistry(t *testing.T, from, to string) {
	t.Helper()
	if err := os.MkdirAll(to, 0o700); err != nil {
		t.Fatal(err)
	}
	ents, err := os.ReadDir(from)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(from, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var rec host.Record
		if err := json.Unmarshal(b, &rec); err != nil {
			t.Fatal(err)
		}
		rec.Spec.Committed, rec.Spec.Counted, rec.SpentUSD = nil, nil, 0
		b, _ = json.Marshal(rec)
		if err := os.WriteFile(filepath.Join(to, e.Name()), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func blockedPrompt() string { return strings.Repeat("x", 512*1024) }

func blockedInput(t *testing.T, hs hostSetup) bool {
	t.Helper()
	records, err := keeper.ReadJournal(filepath.Join(hs.KeeperDir, "1"))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range records {
		if r.ID != "caller:"+hs.CommandID {
			continue
		}
		if r.Kind == keeper.KindDone {
			t.Fatal("write completed before kill")
		}
		if r.Kind == keeper.KindIn {
			found = true
		}
	}
	return found
}

func TestKeeper_CommandAfterHostKill(t *testing.T) {
	for _, before := range []bool{false, true} {
		t.Run(fmt.Sprintf("before_ack_%t", before), func(t *testing.T) { checkCommandAfterKill(t, before) })
	}
}

func checkCommandAfterKill(t *testing.T, before bool) {
	hs := keptRunOpt(t, func(s *hostSetup) {
		s.kill = true
		s.CommandID = "message-1"
		s.BeforeAck = before
	})
	h := hs.open(t)
	defer h.Shutdown(context.Background())
	sessions := h.List()
	if len(sessions) != 1 {
		t.Fatalf("sessions: %v", sessions)
	}
	id := sessions[0].Spec.ID
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	prompt := hs.Prompt
	if before {
		prompt = blockedPrompt()
	}
	prior, err := h.CommandOutcome(ctx, id, hs.CommandID)
	if !before && prior.State != agent.Accepted {
		t.Fatalf("missing accepted echo after replay: %+v", prior)
	}
	if err != nil || prior.Seq == 0 || prior.Keeper == "" {
		t.Fatalf("lookup: %+v %v", prior, err)
	}
	if unseen, err := h.CommandOutcome(ctx, id, "other"); err != nil || unseen.State != agent.NotSeen || unseen.Keeper != prior.Keeper {
		t.Fatalf("unseen: %+v %v", unseen, err)
	}
	if _, err := h.SendCommand(ctx, id, host.Command{ID: "other", Keeper: "replaced", Text: "unexpected"}); !errors.Is(err, agent.ErrKeeperChanged) {
		t.Fatalf("replacement: %v", err)
	}
	out, err := h.SendCommand(ctx, id, host.Command{ID: hs.CommandID, Text: prompt, Keeper: prior.Keeper})
	if err != nil || !out.Duplicate || out.Keeper == "" || (out.State != agent.Delivered && out.State != agent.Accepted) {
		t.Fatalf("duplicate: %+v %v", out, err)
	}
	dirs, err := filepath.Glob(filepath.Join(hs.KeeperDir, "*", "journal.jsonl"))
	if err != nil || len(dirs) != 1 {
		t.Fatalf("expected one keeper journal, got %v (%v)", dirs, err)
	}
	records, err := keeper.ReadJournal(filepath.Dir(dirs[0]))
	if err != nil {
		t.Fatal(err)
	}
	var seq int64
	delivered := 0
	for _, r := range records {
		if r.Kind == keeper.KindIn && strings.Contains(r.Line, prompt) {
			if r.ID != "caller:"+hs.CommandID {
				t.Fatalf("unexpected journal ID %q", r.ID)
			}
			if seq != 0 {
				t.Fatal("prompt written twice")
			}
			seq = r.Seq
		}
		if r.Kind == keeper.KindDone && seq != 0 && r.Ref == seq && r.Code == "" {
			delivered++
		}
	}
	if !before {
		rich, err := h.SendCommand(ctx, id, host.Command{ID: "parts", Keeper: prior.Keeper, Parts: []agent.Part{{Text: "hello"}}})
		if err != nil || rich.Seq == 0 || rich.Duplicate {
			t.Fatalf("parts: %+v %v", rich, err)
		}
		again, err := h.SendCommand(ctx, id, host.Command{ID: "parts", Keeper: prior.Keeper, Parts: []agent.Part{{Text: "hello"}}})
		if err != nil || rich.Seq != again.Seq || !again.Duplicate {
			t.Fatalf("parts retry: %+v %v", again, err)
		}
	}
	if delivered != 1 {
		t.Fatalf("successful stdin writes = %d, want 1", delivered)
	}
}

func TestKeeper_FirstCommandLosesHostAndKeeper(t *testing.T) {
	hs := keptRunOpt(t, func(s *hostSetup) { s.kill = true; s.BeforeAck = true; s.LoseBoth = true; s.CommandID = "first" })
	pin, err := os.ReadFile(hs.Consumer)
	if err != nil || len(pin) == 0 {
		t.Fatalf("persisted identity: %v", err)
	}
	dir := filepath.Join(hs.KeeperDir, "1")
	// The host died before the first ACK. Let the write complete, then
	// lose the keeper too, as if the entire machine had gone away.
	deadline := time.Now().Add(10 * time.Second)
	for {
		records, err := keeper.ReadJournal(dir)
		if err != nil {
			t.Fatal(err)
		}
		if hasDelivery(records, hs.CommandID) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first write never reached the agent")
		}
		time.Sleep(10 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, err := keeper.Attach(ctx, dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = conn.Signal(ctx, "stop", keeper.SigKill); err != nil {
		t.Fatal(err)
	}
	for conn.Err() == nil && ctx.Err() == nil {
		time.Sleep(10 * time.Millisecond)
	}
	if ctx.Err() != nil {
		t.Fatal(ctx.Err())
	}
	_ = conn.Close()
	// Archive the old journal so a replacement has no command history.
	if err := os.Rename(dir, dir+".lost"); err != nil {
		t.Fatal(err)
	}
	h := hs.open(t)
	defer h.Shutdown(context.Background())
	id := h.List()[0].Spec.ID
	cmd := host.Command{ID: hs.CommandID, Keeper: string(pin), Text: blockedPrompt()}
	check := func() {
		t.Helper()
		out, err := h.SendCommand(ctx, id, cmd)
		if !errors.Is(err, agent.ErrKeeperChanged) || out.State != agent.Uncertain {
			t.Fatalf("retry: %+v %v", out, err)
		}
	}
	check()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("retry launched a replacement")
	}
	replacement, err := h.Attach(ctx, id)
	if err != nil || replacement == cmd.Keeper {
		t.Fatalf("new keeper: %q %v", replacement, err)
	}
	check()
	records, err := keeper.ReadJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range records {
		if r.ID == "caller:"+hs.CommandID {
			t.Fatal("replacement wrote the command again")
		}
	}
}

func hasDelivery(records []keeper.Record, id string) bool {
	for _, r := range records {
		if r.Kind == keeper.KindDone && r.ID == "caller:"+id && r.Code == "" {
			return true
		}
	}
	return false
}

func TestKeeper_InterruptCommandAfterCrash(t *testing.T) {
	hs := keptRunOpt(t, func(s *hostSetup) { s.InterruptID = "stop-1" })
	h := hs.open(t)
	defer h.Shutdown(context.Background())
	id := h.List()[0].Spec.ID
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	prior, err := h.CommandOutcome(ctx, id, hs.InterruptID)
	if err != nil || prior.State != agent.Delivered {
		t.Fatalf("lookup: %+v %v", prior, err)
	}
	out, err := h.InterruptCommand(ctx, id, hs.InterruptID, prior.Keeper)
	if err != nil || !out.Duplicate || out.Seq != prior.Seq {
		t.Fatalf("repeat: %+v %v", out, err)
	}
	records, err := keeper.ReadJournal(filepath.Join(hs.KeeperDir, "1"))
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, r := range records {
		if r.Kind == keeper.KindIn && strings.Contains(r.Line, `"subtype":"interrupt"`) {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("interrupts = %d", count)
	}
}

// S4: the host is killed (SIGKILL) during a turn; the next host takes the
// agent over and every event reaches the consumer once, in order.
func TestKeeper_HostKilledMidTurn(t *testing.T) {
	finish(t, keptRun(t, 0, "", true))
}

// The host is killed and no other one comes: the keeper ends the agent, then
// itself. The test does what a killed test run cannot, so it kills nothing.
func TestKeeper_HostGoneForGood(t *testing.T) {
	hs := keptRunOpt(t, func(hs *hostSetup) { hs.kill, hs.Unattended = true, 3*time.Second })
	dir := filepath.Join(hs.KeeperDir, "1")
	in, err := keeper.ReadInfo(dir)
	if err != nil {
		t.Fatal(err)
	}
	alive := func(pid int) bool { return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }
	for deadline := time.Now().Add(20 * time.Second); alive(in.KeeperPID) || alive(in.AgentPID); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("still running: keeper %t, agent %t", alive(in.KeeperPID), alive(in.AgentPID))
		}
	}
	if e, err := keeper.ReadExit(dir); err != nil || e.Reason != "unattended" {
		t.Fatalf("exit: %+v %v", e, err)
	}
}

// S6: the host crashes at each acknowledgement boundary of an event: before
// the consumer stored it, after it stored it but before the commit, and
// after the commit. Nothing is lost, nothing is seen twice.
func TestKeeper_CrashAtEachBoundary(t *testing.T) {
	for _, when := range []string{"before", "write", "commit"} {
		for _, at := range []int{2, 4} {
			t.Run(fmt.Sprintf("%s-%d", when, at), func(t *testing.T) {
				t.Parallel()
				finish(t, keptRun(t, at, when, false))
			})
		}
	}
}

// oldest is the cursor before the oldest event in l (a host's log goes on
// from the seqs of the host before it).
func oldest(l *agent.EventLog) int64 {
	var gap *agent.GapError
	if _, err := l.Since(0); errors.As(err, &gap) {
		return gap.Oldest - 1
	}
	return 0
}

// committedOf is the commit point the crashed host left in its registry.
func committedOf(t *testing.T, dir string) *agent.Source {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var rec host.Record
		if err := json.Unmarshal(b, &rec); err != nil {
			t.Fatal(err)
		}
		return rec.Spec.Committed
	}
	return nil
}

// approvalModel asks for a Bash call that needs the user's permission.
func approvalModel(r fakeapi.Request) fakeapi.Reply {
	for _, m := range r.Messages {
		if len(m.ToolResults) > 0 {
			return fakeapi.Text("DONE: created")
		}
	}
	return fakeapi.Tool("Bash", map[string]any{"command": "touch approved.txt", "description": "create the file"})
}

// S5 at the host: the agent asks for a permission and the host crashes
// with that approval delivered (committed, or stored but not committed).
// The next host has it pending under its request id; allowing it there runs
// the tool and finishes the turn, and the consumer saw the approval once.
func TestKeeper_ApprovalAcrossHostCrash(t *testing.T) {
	for _, when := range []string{"write", "commit"} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			finish(t, keptRunWith(t, 0, agent.EventApproval, when, false, true))
		})
	}
}

// waitSpent waits until a record in dir holds a cost.
func waitSpent(dir string) {
	for i := 0; i < 500; i++ {
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			b, _ := os.ReadFile(filepath.Join(dir, e.Name()))
			var rec host.Record
			if json.Unmarshal(b, &rec) == nil && rec.SpentUSD > 0 {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The watcher saved the turn's cost, the host crashed before the consumer
// committed the turn's end: the next host replays that result and does
// not count it again.
func TestKeeper_CostSavedBeforeCommit(t *testing.T) {
	finish(t, keptRunCost(t))
}

func keptRunCost(t *testing.T) hostSetup {
	return keptRunOpt(t, func(hs *hostSetup) {
		hs.CrashKind, hs.CrashWhen, hs.WaitSaved = agent.EventTurnEnd, "write", true
	})
}
