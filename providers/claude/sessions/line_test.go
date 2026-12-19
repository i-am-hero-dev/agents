package sessions

import (
	"reflect"
	"testing"
)

func TestParseLine(t *testing.T) {
	e, ok := parseLine([]byte(`{"type":"assistant","timestamp":"2026-11-01T10:00:00.5Z","cwd":"/c","gitBranch":"HEAD","isSidechain":true,"message":{"content":[{"type":"thinking","thinking":"x"},{"type":"text","text":" hi "},{"type":"text","text":"<system-reminder>x"},{"type":"tool_use","id":"i","name":"Bash","input":{"command":"ls"}},{"type":"tool_use","id":"j","name":"Read","input":{"file_path":"/x"}}]}}`))
	if !ok {
		t.Fatal("not parsed")
	}
	if e.Branch != "" || !e.Sidechain || e.Cwd != "/c" || e.Time.IsZero() {
		t.Errorf("entry = %+v", e)
	}
	if !reflect.DeepEqual(e.Texts, []string{"hi"}) {
		t.Errorf("texts = %v", e.Texts)
	}
	if len(e.Blocks) != 2 || e.Blocks[0].Command != "ls" || e.Blocks[1].Command != "" || e.LastBlock != "tool_use" {
		t.Errorf("blocks = %+v last=%q", e.Blocks, e.LastBlock)
	}
}

func TestParseLineEdgeCases(t *testing.T) {
	for _, bad := range []string{``, `{"type":"user","tim`, `[1,2]`, `not json`, `{"isSidechain":"yes"}`} {
		if _, ok := parseLine([]byte(bad)); ok {
			t.Errorf("%q parsed", bad)
		}
	}
	// content that is neither a string nor an array of blocks, and no message at all
	for _, odd := range []string{`{"type":"user","message":{"content":42}}`, `{"type":"user"}`, `{"type":"user","message":{}}`, `{"type":"x","unknown":{"a":1}}`} {
		if e, ok := parseLine([]byte(odd)); !ok || len(e.Texts) != 0 || len(e.Blocks) != 0 {
			t.Errorf("%q -> %+v %v", odd, e, ok)
		}
	}
	e, _ := parseLine([]byte(`{"type":"custom-title","customTitle":"T"}`))
	if e.Title != "T" {
		t.Errorf("custom title = %q", e.Title)
	}
	e, _ = parseLine([]byte(`{"type":"user","message":{"content":"  typed  "}}`))
	if !reflect.DeepEqual(e.Texts, []string{"typed"}) {
		t.Errorf("string content = %v", e.Texts)
	}
	e, _ = parseLine([]byte(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"x","is_error":true}]}}`))
	if len(e.Blocks) != 1 || !e.Blocks[0].IsError || e.Blocks[0].ToolUseID != "x" {
		t.Errorf("tool_result = %+v", e.Blocks)
	}
}

func TestBranchesIn(t *testing.T) {
	cases := map[string][]string{
		"git worktree add ../w -b feat/a main":            {"feat/a"},
		"git checkout -b fix-1":                           {"fix-1"},
		"git switch -c topic && git status":               {"topic"},
		"git push -u origin HEAD:refs/heads/ship":         {"ship"},
		"git push origin main":                            {"main"},
		"git push --force-with-lease origin work":         {"work"},
		"gh pr create --head my-pr --title 'x'":           {"my-pr"},
		"gh pr create --head=other":                       {"other"},
		"git checkout main":                               nil,
		"echo hello":                                      nil,
		"git push origin HEAD":                            nil,
		"git worktree add /tmp/w -b a; git push origin a": {"a", "a"},
		"git push origin $BRANCH":                         nil,
		"git checkout -b 'quoted'":                        nil,
	}
	for cmd, want := range cases {
		if got := branchesIn(cmd); !reflect.DeepEqual(got, want) {
			t.Errorf("branchesIn(%q) = %v, want %v", cmd, got, want)
		}
	}
}

func TestClassify(t *testing.T) {
	cases := map[string][2]string{
		"git commit -am x":               {GateCommit, "git commit"},
		"git -C /r commit -m x":          {GateCommit, "git commit"},
		"git push origin x":              {GatePush, "git push"},
		"cd d && go test ./... -count=1": {GateTest, "go test"},
		"npm run test":                   {GateTest, "npm run test"},
		"pytest -q":                      {GateTest, "pytest"},
		"cargo  test":                    {GateTest, "cargo test"},
		"make test":                      {GateTest, "make test"},
		"mise run test:one":              {GateTest, "mise run test:one"},
		"go build ./...":                 {"", ""},
		"git status":                     {"", ""},
	}
	for cmd, want := range cases {
		k, l := classify(cmd)
		if k != want[0] || l != want[1] {
			t.Errorf("classify(%q) = %q %q, want %v", cmd, k, l, want)
		}
	}
}

func TestCut(t *testing.T) {
	if cut("héllo", 3) != "hél" || cut("ab", 3) != "ab" {
		t.Error("cut")
	}
}

func FuzzParseLine(f *testing.F) {
	for _, s := range []string{
		`{"type":"user","timestamp":"2026-11-01T10:00:00Z","message":{"content":"hi"}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"a","name":"Bash","input":{"command":"git push origin x"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"a","is_error":true}]}}`,
		`{"type":"ai-title","aiTitle":"t"}`, `{"type":"assistant","timest`, ``, `null`, `[]`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		e, ok := parseLine(b)
		if !ok {
			return
		}
		// Whatever parses must also survive the accumulator and the command matchers.
		d := &fileData{}
		d.apply(e, false, map[string]pendingGate{}, func(string) {})
		d.apply(e, true, map[string]pendingGate{}, func(string) {})
		for _, bl := range e.Blocks {
			branchesIn(bl.Command)
			classify(bl.Command)
		}
	})
}

func FuzzAgentCommand(f *testing.F) {
	f.Add(`/bin/zsh -c source /h/.claude/shell-snapshots/s.sh && eval 'sleep 30' \< /dev/null && pwd -P >| /tmp/x`)
	f.Add(`eval 'a'"'"'b'\012c' < /dev/null`)
	f.Add(``)
	f.Fuzz(func(t *testing.T, s string) {
		agentCommand(s)
		parsePS([]byte(s), map[int]string{1: "/x"})
		parseLsof([]byte(s))
	})
}
