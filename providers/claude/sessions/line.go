package sessions

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

// entry is one transcript line reduced to the fields this package uses.
// Everything else in the line (thinking, tool output, usage, ...) is dropped
// at parse time and never copied anywhere.
type entry struct {
	Type      string // "user", "assistant", "ai-title", "custom-title", or anything else
	Title     string // ai-title / custom-title lines
	Cwd       string
	Branch    string // gitBranch, "" when absent or "HEAD"
	Sidechain bool
	Time      time.Time // zero when the line has no usable timestamp
	Texts     []string  // typed text of a user/assistant line (no tool output)
	Blocks    []block   // tool_use / tool_result blocks
	// LastBlock is the type of the last content block ("" for a string
	// content or an empty one); it tells a tool_use from a text reply.
	LastBlock string
}

// block is a tool_use or tool_result content block.
type block struct {
	Kind      string // "tool_use" or "tool_result"
	ID        string // tool_use id
	Name      string // tool_use name
	Command   string // Bash input.command
	ToolUseID string // tool_result: the tool_use it answers
	IsError   bool
}

type rawLine struct {
	Type        string `json:"type"`
	AITitle     string `json:"aiTitle"`
	CustomTitle string `json:"customTitle"`
	Cwd         string `json:"cwd"`
	GitBranch   string `json:"gitBranch"`
	IsSidechain bool   `json:"isSidechain"`
	Timestamp   string `json:"timestamp"`
	Message     *struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type rawBlock struct {
	Type      string `json:"type"`
	Text      string `json:"text"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	ToolUseID string `json:"tool_use_id"`
	IsError   bool   `json:"is_error"`
	Input     struct {
		Command string `json:"command"`
	} `json:"input"`
}

// parseLine decodes one transcript line. It returns ok=false for anything
// that is not a JSON object, which covers a half-written last line. Unknown
// line types parse fine and are ignored by the caller.
func parseLine(b []byte) (entry, bool) {
	var r rawLine
	if err := json.Unmarshal(b, &r); err != nil {
		return entry{}, false
	}
	e := entry{Type: r.Type, Cwd: r.Cwd, Sidechain: r.IsSidechain}
	switch r.Type {
	case "ai-title":
		e.Title = r.AITitle
	case "custom-title":
		e.Title = r.CustomTitle
	}
	if r.GitBranch != "HEAD" {
		e.Branch = r.GitBranch
	}
	if t, err := time.Parse(time.RFC3339Nano, r.Timestamp); err == nil {
		e.Time = t
	}
	if r.Message == nil || len(r.Message.Content) == 0 {
		return e, true
	}
	// content is a plain string for a typed prompt, an array of blocks otherwise.
	var s string
	if json.Unmarshal(r.Message.Content, &s) == nil {
		if t := spoken(s); t != "" {
			e.Texts = append(e.Texts, t)
		}
		return e, true
	}
	var blocks []rawBlock
	if json.Unmarshal(r.Message.Content, &blocks) != nil {
		return e, true
	}
	for _, rb := range blocks {
		e.LastBlock = rb.Type
		switch rb.Type {
		case "text":
			if t := spoken(rb.Text); t != "" {
				e.Texts = append(e.Texts, t)
			}
		case "tool_use":
			b := block{Kind: "tool_use", ID: rb.ID, Name: rb.Name}
			if rb.Name == "Bash" {
				b.Command = rb.Input.Command
			}
			e.Blocks = append(e.Blocks, b)
		case "tool_result":
			e.Blocks = append(e.Blocks, block{Kind: "tool_result", ToolUseID: rb.ToolUseID, IsError: rb.IsError})
		}
	}
	return e, true
}

// spoken returns the text a person or the agent actually wrote: empty for
// blank text and for harness-injected text, which starts with "<"
// (system reminders, command wrappers).
func spoken(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "<") {
		return ""
	}
	return s
}

// Branches a Bash command creates or pushes. Agents open side worktrees and
// push branches they never check out in the session's cwd.
var branchInCommand = []*regexp.Regexp{
	// git worktree add ... -b X, git checkout/switch -b/-B/-c/-C X
	regexp.MustCompile(`git\s+(?:worktree\s+add|checkout|switch)\b[^\n;&|]*?\s-[bBcC]\s+([^\s;&|'"]+)`),
	// gh pr create --head X
	regexp.MustCompile(`gh\s+pr\s+create\b[^\n;&|]*?--head[= ]([^\s;&|'"]+)`),
	// git push [-u|-f|...] origin [HEAD:]X
	regexp.MustCompile(`git\s+push\s+(?:(?:-u|--set-upstream|-f|--force|--force-with-lease)\s+)*origin\s+(?:HEAD:)?([^\s;&|'"]+)`),
}

// validBranch rejects shell leftovers such as $BRANCH or `+"`x`"+` that a regex can capture.
var validBranch = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/@+-]*$`)

// branchesIn lists the branch names a shell command creates or pushes.
func branchesIn(command string) []string {
	var out []string
	for _, re := range branchInCommand {
		for _, m := range re.FindAllStringSubmatch(command, -1) {
			b := strings.TrimPrefix(m[1], "refs/heads/")
			if validBranch.MatchString(b) && b != "HEAD" {
				out = append(out, b)
			}
		}
	}
	return out
}

// Gate kinds.
const (
	GateCommit = "commit"
	GatePush   = "push"
	GateTest   = "test"
)

var (
	gitCommit = regexp.MustCompile(`\bgit(?:\s+-C\s+\S+)?\s+commit\b`)
	gitPush   = regexp.MustCompile(`\bgit(?:\s+-C\s+\S+)?\s+push\b`)
)

var testCommand = regexp.MustCompile(`\b(?:go\s+test|npm\s+(?:run\s+)?test|yarn\s+test|pnpm\s+(?:run\s+)?test|pytest|cargo\s+test|make\s+test|mise\s+(?:run\s+)?test\S*)\b`)

// classify says whether a Bash command is a gate: a commit, a push or a test run.
// The label is the matched command ("git commit", "go test").
func classify(command string) (kind, label string) {
	switch {
	case gitCommit.MatchString(command):
		return GateCommit, "git commit"
	case gitPush.MatchString(command):
		return GatePush, "git push"
	}
	if m := testCommand.FindString(command); m != "" {
		return GateTest, strings.Join(strings.Fields(m), " ")
	}
	return "", ""
}
