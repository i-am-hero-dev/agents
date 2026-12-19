package sessions

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func at(clock string) time.Time {
	t, err := time.Parse(time.RFC3339, "2026-11-01T"+clock+"Z")
	if err != nil {
		panic(err)
	}
	return t
}

// copyTestdata copies testdata/projects into a temp dir so tests can touch mtimes and append.
func copyTestdata(t *testing.T) string {
	t.Helper()
	dst := t.TempDir()
	src := filepath.Join("testdata", "projects")
	err := filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if info.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

func byID(t *testing.T, list []Session, id string) Session {
	t.Helper()
	for _, s := range list {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("session %q not in %d results", id, len(list))
	return Session{}
}

func TestListSessionA(t *testing.T) {
	r := &Reader{Root: copyTestdata(t)}
	list, err := r.List(time.Time{}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != "sess-b" {
		t.Fatalf("want sess-b (newer) then sess-a, got %v", list)
	}
	a := byID(t, list, "sess-a")
	if a.Project != "-work-app" || a.Cwd != "/work/app" {
		t.Errorf("project/cwd = %q %q (subagent cwd must not leak in)", a.Project, a.Cwd)
	}
	if a.Title != "Flaky test fix" {
		t.Errorf("title = %q, want the latest ai-title", a.Title)
	}
	if a.Prompt != "Fix the flaky test" {
		t.Errorf("prompt = %q", a.Prompt)
	}
	if a.LastWords != "All done." {
		t.Errorf("last words = %q (sidechain and subagent text must not count)", a.LastWords)
	}
	if a.MidTool {
		t.Error("session a ends with text, not a tool_use")
	}
	wantBranches := []string{"main", "feat-x", "side-1", "sub-branch", "sub-pr"}
	if !reflect.DeepEqual(a.Branches, wantBranches) {
		t.Errorf("branches = %v, want %v (no HEAD, no sidechain branch)", a.Branches, wantBranches)
	}
	if !a.Start.Equal(at("10:00:00")) || !a.Last.Equal(at("10:30:10")) {
		t.Errorf("start/last = %v %v", a.Start, a.Last)
	}
	wantBursts := []Burst{{at("10:00:00"), at("10:05:31")}, {at("10:30:00"), at("10:30:10")}}
	if !reflect.DeepEqual(a.Bursts, wantBursts) {
		t.Errorf("bursts = %v, want %v", a.Bursts, wantBursts)
	}
	want := []Gate{
		{GateTest, "go test", "feat-x", at("10:00:10"), 30 * time.Second, false},
		{GateTest, "go test", "sub-branch", at("10:05:01"), 19 * time.Second, true},
	}
	if len(a.Gates) != 4 {
		t.Fatalf("gates = %+v", a.Gates)
	}
	if a.Gates[0] != want[0] {
		t.Errorf("gate0 = %+v, want %+v", a.Gates[0], want[0])
	}
	if a.Gates[1].Kind != GateCommit || !a.Gates[1].OK || a.Gates[1].Duration != 3*time.Second {
		t.Errorf("gate1 = %+v", a.Gates[1])
	}
	if a.Gates[2].Kind != GatePush || a.Gates[2].Duration != 5*time.Second {
		t.Errorf("gate2 = %+v", a.Gates[2])
	}
	// the subagent's gate is folded in, after the main ones it follows in time
	if a.Gates[3] != want[1] {
		t.Errorf("gate3 = %+v, want %+v", a.Gates[3], want[1])
	}
}

func TestListSessionB(t *testing.T) {
	r := &Reader{Root: copyTestdata(t)}
	list, _ := r.List(time.Time{}, "")
	b := byID(t, list, "sess-b")
	if b.Title != "Custom name" {
		t.Errorf("title = %q, custom-title must win over ai-title", b.Title)
	}
	if !b.MidTool {
		t.Error("last assistant block is a tool_use with no result: MidTool")
	}
	if b.LastWords != "Running" || b.Prompt != "Run the long thing" {
		t.Errorf("words/prompt = %q / %q", b.LastWords, b.Prompt)
	}
	if !b.Last.Equal(at("11:00:05")) || len(b.Bursts) != 1 {
		t.Errorf("last/bursts = %v %v (bad-timestamp and half-written lines are skipped)", b.Last, b.Bursts)
	}
	if len(b.Gates) != 0 {
		t.Errorf("an unanswered tool_use is not a gate: %+v", b.Gates)
	}
}

func TestListFilters(t *testing.T) {
	root := copyTestdata(t)
	r := &Reader{Root: root}
	list, _ := r.List(time.Time{}, "/work/app")
	if len(list) != 1 || list[0].ID != "sess-a" {
		t.Errorf("repo filter: %v", list)
	}
	if list, _ = r.List(time.Time{}, "/work/ap"); len(list) != 0 {
		t.Errorf("/work/ap must not match /work/app: %v", list)
	}
	if list, _ = r.List(time.Time{}, "/work/app/sub"); len(list) != 0 {
		t.Errorf("a repo below the session cwd does not match: %v", list)
	}
	// since: only sess-b has activity after 10:31, and sess-a's gates before it are not reported.
	list, _ = r.List(at("10:31:00"), "")
	if len(list) != 1 || list[0].ID != "sess-b" {
		t.Errorf("since filter: %v", list)
	}
	list, _ = r.List(at("10:20:00"), "/work/app")
	if len(list) != 1 || len(list[0].Bursts) != 1 || len(list[0].Gates) != 0 {
		t.Errorf("since inside a session keeps only its recent activity: %+v", list)
	}
}

func TestSinceSkipsOldFilesByMtime(t *testing.T) {
	root := copyTestdata(t)
	old := time.Now().Add(-48 * time.Hour)
	for _, p := range []string{"-work-app/sess-a.jsonl", "-work-app/sess-a/subagents/agent-1.jsonl"} {
		if err := os.Chtimes(filepath.Join(root, p), old, old); err != nil {
			t.Fatal(err)
		}
	}
	r := &Reader{Root: root}
	if _, err := r.List(time.Now().Add(-time.Hour), ""); err != nil {
		t.Fatal(err)
	}
	if r.parses != 1 {
		t.Errorf("parses = %d, want 1 (the untouched session is not parsed)", r.parses)
	}
}

func TestCacheReparsesOnlyChangedFiles(t *testing.T) {
	root := copyTestdata(t)
	r := &Reader{Root: root}
	if _, err := r.List(time.Time{}, ""); err != nil {
		t.Fatal(err)
	}
	if r.parses != 3 { // sess-a, its subagent, sess-b
		t.Fatalf("first pass parses = %d, want 3", r.parses)
	}
	if _, err := r.List(time.Time{}, ""); err != nil {
		t.Fatal(err)
	}
	if r.parses != 3 {
		t.Errorf("second pass re-parsed: %d", r.parses)
	}
	// The agent appends to sess-b: finishing the half-written line and one more.
	path := filepath.Join(root, "-work-other", "sess-b.jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`ype":"user","timestamp":"2026-11-01T11:05:00Z","cwd":"/work/other","message":{"content":[{"type":"tool_result","tool_use_id":"b1","content":"x"}]}}` + "\n")
	f.Close()
	// size changed; also nudge mtime so coarse clocks cannot hide the change
	later := time.Now().Add(time.Second)
	os.Chtimes(path, later, later)
	list, _ := r.List(time.Time{}, "")
	if r.parses != 4 {
		t.Errorf("parses = %d, want 4 (only sess-b re-read)", r.parses)
	}
	if b := byID(t, list, "sess-b"); b.MidTool || !b.Last.Equal(at("11:05:00")) {
		t.Errorf("sess-b after append: midTool=%v last=%v", b.MidTool, b.Last)
	}
	// a deleted transcript leaves the cache
	os.Remove(path)
	r.List(time.Time{}, "")
	if _, ok := r.cache[path]; ok {
		t.Error("deleted file still cached")
	}
}

func TestListErrorsAndDefaults(t *testing.T) {
	if _, err := (&Reader{Root: filepath.Join(t.TempDir(), "missing")}).List(time.Time{}, ""); err == nil {
		t.Error("missing root must error")
	}
	// Stray files and unreadable project dirs are ignored.
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "stray.jsonl"), []byte("{}"), 0o644)
	os.MkdirAll(filepath.Join(root, "p"), 0o755)
	os.WriteFile(filepath.Join(root, "p", "notes.txt"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(root, "p", "empty.jsonl"), nil, 0o644)
	list, err := (&Reader{Root: root}).List(time.Time{}, "")
	if err != nil || len(list) != 0 {
		t.Errorf("list = %v, err = %v", list, err)
	}
	// Default root comes from $HOME.
	home := t.TempDir()
	t.Setenv("HOME", home)
	os.MkdirAll(filepath.Join(home, ".claude", "projects"), 0o755)
	if _, err := (&Reader{}).List(time.Time{}, ""); err != nil {
		t.Errorf("default root: %v", err)
	}
}

func TestLongLine(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "p"), 0o755)
	big := strings.Repeat("x", 3<<20)
	body := `{"type":"user","timestamp":"2026-11-01T10:00:00Z","cwd":"/c","message":{"content":"` + big + `"}}` + "\n" +
		`{"type":"assistant","timestamp":"2026-11-01T10:00:01Z","cwd":"/c","message":{"content":[{"type":"text","text":"ok"}]}}` + "\n"
	os.WriteFile(filepath.Join(root, "p", "s.jsonl"), []byte(body), 0o644)
	list, _ := (&Reader{Root: root}).List(time.Time{}, "")
	if len(list) != 1 || list[0].LastWords != "ok" || len([]rune(list[0].Prompt)) != promptChars {
		t.Fatalf("long line session: %+v", list)
	}
}

func TestBurstsGapConfigurable(t *testing.T) {
	r := &Reader{Root: copyTestdata(t), Gap: 20 * time.Minute}
	list, _ := r.List(time.Time{}, "/work/app")
	if len(list[0].Bursts) != 2 {
		t.Errorf("a 20m gap still splits the 24m silence: %v", list[0].Bursts)
	}
	r = &Reader{Root: copyTestdata(t), Gap: time.Hour}
	list, _ = r.List(time.Time{}, "/work/app")
	if len(list[0].Bursts) != 1 {
		t.Errorf("a 1h gap merges: %v", list[0].Bursts)
	}
}

func TestBusy(t *testing.T) {
	now := at("12:00:00")
	list := []Session{
		{ID: "old", Cwd: "/w", Last: at("09:00:00")},
		{ID: "new", Cwd: "/w", Last: at("11:00:00")},
		{ID: "mid", Cwd: "/m", Last: at("11:59:30"), MidTool: true},
		{ID: "stale-mid", Cwd: "/s", Last: at("09:00:00"), MidTool: true},
	}
	running := map[string][]Command{"/w/sub": {{Command: "sleep 30"}}}
	got := Busy(list, running, now, 2*time.Minute)
	want := map[string]bool{"new": true, "mid": true}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("busy = %v, want %v", got, want)
	}
}

func TestUnderRepo(t *testing.T) {
	real, _ := filepath.EvalSymlinks(t.TempDir())
	link := filepath.Join(t.TempDir(), "link")
	os.Symlink(real, link)
	cases := []struct {
		cwd, repo string
		want      bool
	}{
		{"/a/b", "", true},
		{"", "/a", false},
		{"/a", "/a", true},
		{"/a/b", "/a/", true},
		{"/ab", "/a", false},
		{real + "/x", link, true}, // repo given through a symlink
	}
	for _, c := range cases {
		if got := underRepo(c.cwd, c.repo); got != c.want {
			t.Errorf("underRepo(%q,%q) = %v", c.cwd, c.repo, got)
		}
	}
}
