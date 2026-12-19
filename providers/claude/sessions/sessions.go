// Package sessions reads Claude Code's local transcripts
// (~/.claude/projects/<slug>/<session>.jsonl) and reports, per session, what
// the agent has been doing: title, branches, activity bursts, git/test
// "gates" and whether it is waiting on a tool.
//
// It is read-only: transcripts are opened, parsed and reduced to a few
// fields; message contents are not copied anywhere beyond the first prompt
// and the agent's last words held in the returned Session.
//
// A Reader caches each parsed file by mtime+size, so polling it re-reads only
// the transcripts that grew.
package sessions

import (
	"bufio"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// DefaultGap is the idle time that ends one activity burst.
const DefaultGap = 10 * time.Minute

// promptChars caps FirstPrompt.
const promptChars = 120

// Burst is a stretch of activity with no gap longer than Reader.Gap.
type Burst struct {
	Start, End time.Time
}

// Gate is a git commit, git push or test command the agent ran, paired with
// its result.
type Gate struct {
	Kind     string // GateCommit, GatePush or GateTest
	Label    string // the matched command, e.g. "go test"
	Branch   string // the branch the session was on when it ran
	At       time.Time
	Duration time.Duration // tool_use to tool_result
	OK       bool          // false when the tool_result has is_error
}

// Session is one Claude Code session reconstructed from its transcript and
// its subagents' transcripts.
type Session struct {
	ID        string // transcript file name without .jsonl
	Project   string // the ~/.claude/projects directory name (the cwd with / and . turned into -)
	Cwd       string
	Title     string // custom-title, else the latest ai-title
	Prompt    string // first user prompt, cut to 120 characters
	LastWords string // the agent's last text reply
	// Branches seen on transcript lines (never "HEAD") plus branches created or
	// pushed by Bash commands, in first-seen order. Subagents included.
	Branches []string
	// MidTool: the last assistant block was a tool_use with no tool_result yet.
	MidTool bool
	Start   time.Time
	Last    time.Time // last activity, subagents included
	Bursts  []Burst
	Gates   []Gate // main session and subagents, oldest first
	Path    string // the transcript file
}

// Reader reads transcripts under Root and caches parsed files.
type Reader struct {
	// Root is the projects directory; "" means ~/.claude/projects.
	Root string
	// Gap ends an activity burst; 0 means DefaultGap.
	Gap time.Duration

	mu     sync.Mutex
	cache  map[string]cached
	parses int // files actually parsed, for tests
}

type cached struct {
	mtime time.Time
	size  int64
	data  *fileData
}

// fileData is what one transcript file contributes. It is immutable once
// cached; List copies from it.
type fileData struct {
	cwd      string
	title    string // latest ai-title
	custom   string // latest custom-title
	prompt   string
	last     string
	midTool  bool
	times    []time.Time
	branches []string
	gates    []Gate
}

// List returns the sessions with activity at or after since (zero = all),
// newest first. A non-empty repo keeps only sessions whose cwd is repo or
// under it. Unreadable transcripts are skipped.
func (r *Reader) List(since time.Time, repo string) ([]Session, error) {
	root := r.Root
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		root = filepath.Join(home, ".claude", "projects")
	}
	gap := r.Gap
	if gap <= 0 {
		gap = DefaultGap
	}
	projects, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := map[string]bool{}
	var out []Session
	for _, p := range projects {
		if !p.IsDir() {
			continue
		}
		dir := filepath.Join(root, p.Name())
		files, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".jsonl") {
				continue
			}
			path := filepath.Join(dir, f.Name())
			seen[path] = true
			id := strings.TrimSuffix(f.Name(), ".jsonl")
			// Subagent files are folded into the parent, so they count as "seen".
			subs := r.subagentFiles(filepath.Join(dir, id, "subagents"), seen)
			if !r.touchedSince(path, subs, since) {
				continue
			}
			s, ok := r.build(path, id, p.Name(), subs, since, gap)
			if !ok || !underRepo(s.Cwd, repo) {
				continue
			}
			out = append(out, s)
		}
	}
	for path := range r.cache {
		if !seen[path] {
			delete(r.cache, path)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Last.After(out[j].Last) })
	return out, nil
}

// subagentFiles lists <session>/subagents/*.jsonl and marks them seen.
func (r *Reader) subagentFiles(dir string, seen map[string]bool) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".jsonl") {
			p := filepath.Join(dir, e.Name())
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// touchedSince is a cheap pre-filter: a file last written before since cannot
// hold newer activity, so it is not even parsed.
func (r *Reader) touchedSince(path string, subs []string, since time.Time) bool {
	if since.IsZero() {
		return true
	}
	for _, p := range append([]string{path}, subs...) {
		if st, err := os.Stat(p); err == nil && !st.ModTime().Before(since) {
			return true
		}
	}
	return false
}

// build assembles a Session from the main transcript and its subagents.
func (r *Reader) build(path, id, project string, subs []string, since time.Time, gap time.Duration) (Session, bool) {
	main, err := r.file(path, false)
	if err != nil {
		return Session{}, false
	}
	s := Session{
		ID: id, Project: project, Path: path,
		Cwd: main.cwd, Prompt: main.prompt, LastWords: main.last, MidTool: main.midTool,
	}
	s.Title = main.custom
	if s.Title == "" {
		s.Title = main.title
	}
	datas := []*fileData{main}
	for _, sp := range subs {
		if d, err := r.file(sp, true); err == nil {
			datas = append(datas, d)
		}
	}
	var times []time.Time
	seenBranch := map[string]bool{}
	for _, d := range datas {
		for _, t := range d.times {
			if !t.Before(since) {
				times = append(times, t)
			}
		}
		for _, b := range d.branches {
			if !seenBranch[b] {
				seenBranch[b] = true
				s.Branches = append(s.Branches, b)
			}
		}
		for _, g := range d.gates {
			if !g.At.Before(since) {
				s.Gates = append(s.Gates, g)
			}
		}
	}
	if len(times) == 0 {
		return Session{}, false
	}
	sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })
	s.Start, s.Last = times[0], times[len(times)-1]
	s.Bursts = bursts(times, gap)
	sort.SliceStable(s.Gates, func(i, j int) bool { return s.Gates[i].At.Before(s.Gates[j].At) })
	return s, true
}

// bursts groups sorted times; a gap longer than gap starts a new burst.
func bursts(times []time.Time, gap time.Duration) []Burst {
	var out []Burst
	cur := Burst{Start: times[0], End: times[0]}
	for _, t := range times[1:] {
		if t.Sub(cur.End) > gap {
			out = append(out, cur)
			cur = Burst{Start: t}
		}
		cur.End = t
	}
	return append(out, cur)
}

// file returns the parsed file, from cache when mtime and size are unchanged.
func (r *Reader) file(path string, subagent bool) (*fileData, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if c, ok := r.cache[path]; ok && c.mtime.Equal(st.ModTime()) && c.size == st.Size() {
		return c.data, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	d, err := parseFile(f, subagent)
	if err != nil {
		return nil, err
	}
	if r.cache == nil {
		r.cache = map[string]cached{}
	}
	r.cache[path] = cached{mtime: st.ModTime(), size: st.Size(), data: d}
	r.parses++
	return d, nil
}

type pendingGate struct {
	at     time.Time
	branch string
	kind   string
	label  string
}

// parseFile reduces one transcript. For a subagent file only branches,
// timestamps and gates are kept (its messages, cwd and title belong to the
// agent, not the session); for the main file isSidechain lines are skipped.
func parseFile(rd io.Reader, subagent bool) (*fileData, error) {
	d := &fileData{}
	pending := map[string]pendingGate{}
	seen := map[string]bool{}
	addBranch := func(b string) {
		if b != "" && !seen[b] {
			seen[b] = true
			d.branches = append(d.branches, b)
		}
	}
	br := bufio.NewReaderSize(rd, 1<<20)
	for {
		// ReadBytes has no line-length limit; transcript lines can be megabytes.
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			// A half-written last line fails to parse and is dropped.
			if e, ok := parseLine(line); ok {
				d.apply(e, subagent, pending, addBranch)
			}
		}
		if errors.Is(err, io.EOF) {
			return d, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

func (d *fileData) apply(e entry, subagent bool, pending map[string]pendingGate, addBranch func(string)) {
	switch e.Type {
	case "ai-title":
		if !subagent && e.Title != "" {
			d.title = e.Title
		}
		return
	case "custom-title":
		if !subagent && e.Title != "" {
			d.custom = e.Title
		}
		return
	case "user", "assistant":
	default:
		return
	}
	if e.Sidechain && !subagent {
		return
	}
	if e.Cwd != "" && !subagent {
		d.cwd = e.Cwd
	}
	if e.Time.IsZero() {
		return
	}
	d.times = append(d.times, e.Time)
	addBranch(e.Branch)
	if !subagent {
		d.messages(e)
	}
	for _, b := range e.Blocks {
		switch b.Kind {
		case "tool_use":
			for _, name := range branchesIn(b.Command) {
				addBranch(name)
			}
			if kind, label := classify(b.Command); kind != "" {
				pending[b.ID] = pendingGate{at: e.Time, branch: e.Branch, kind: kind, label: label}
			}
		case "tool_result":
			p, ok := pending[b.ToolUseID]
			if !ok {
				continue
			}
			delete(pending, b.ToolUseID)
			d.gates = append(d.gates, Gate{
				Kind: p.kind, Label: p.label, Branch: p.branch, At: p.at,
				Duration: e.Time.Sub(p.at), OK: !b.IsError,
			})
		}
	}
}

// messages tracks the title-ish fields of the main conversation.
func (d *fileData) messages(e entry) {
	if e.Type == "user" {
		d.midTool = false
		if d.prompt == "" && len(e.Texts) > 0 {
			d.prompt = cut(e.Texts[0], promptChars)
		}
		return
	}
	if len(e.Texts) > 0 {
		d.last = e.Texts[len(e.Texts)-1]
	}
	d.midTool = e.LastBlock == "tool_use"
}

func cut(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// underRepo reports whether cwd is repo or inside it; an empty repo matches
// everything. repo is also tried with symlinks resolved (/tmp vs /private/tmp).
func underRepo(cwd, repo string) bool {
	if repo == "" {
		return true
	}
	if cwd == "" {
		return false
	}
	cands := []string{filepath.Clean(repo)}
	if real, err := filepath.EvalSymlinks(repo); err == nil && real != cands[0] {
		cands = append(cands, real)
	}
	for _, c := range cands {
		if cwd == c || strings.HasPrefix(cwd, strings.TrimSuffix(c, "/")+"/") {
			return true
		}
	}
	return false
}

// Busy returns the IDs of sessions that look busy at now: the last assistant
// block is a tool_use and the transcript moved within window, or an agent
// command is running in the session's cwd. A running command is credited to
// the newest session of that cwd only, so an old session in the same
// directory does not show as busy.
func Busy(list []Session, running map[string][]Command, now time.Time, window time.Duration) map[string]bool {
	newest := map[string]Session{}
	for _, s := range list {
		if cur, ok := newest[s.Cwd]; !ok || s.Last.After(cur.Last) {
			newest[s.Cwd] = s
		}
	}
	busy := map[string]bool{}
	for _, s := range list {
		if s.MidTool && now.Sub(s.Last) < window {
			busy[s.ID] = true
		}
		if newest[s.Cwd].ID == s.ID && len(CommandsIn(s.Cwd, running)) > 0 {
			busy[s.ID] = true
		}
	}
	return busy
}
