// Command knowledge-transfer measures how much of your local Claude Code
// knowledge an agent keeps when it runs in a sandbox, and whether mounting a
// knowledge bundle brings it back.
//
// Locally the CLI reads three layers from ~/.claude that a sandbox (an empty
// tmpfs $HOME) does not have:
//
//	CLAUDE.md                             user-level instructions
//	projects/<slug-of-cwd>/memory/        auto memory of this project
//	skills/<name>/SKILL.md                skills
//
// The example builds a fixture ~/.claude with one fact in each layer, then
// runs the same tasks in four configurations and checks the answers
// deterministically:
//
//	local-bare        local claude, empty ~/.claude
//	local-knowledge   local claude, the fixture ~/.claude
//	sandbox-bare      DockerSandbox, nothing mounted
//	sandbox-knowledge DockerSandbox + transport.KnowledgeMounts(fixture)
//
//	set -a; . ./.env; set +a      # CAG_TEST_ANTHROPIC_API_KEY [+ _BASE_URL]
//	go run ./examples/knowledge-transfer -trials 3
//
// For your own ~/.claude, mount transport.KnowledgeMounts(~/.claude, repo)
// the same way and ask questions only your setup can answer; docs/sandboxes.md
// shows such a run.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/i-am-hero-dev/agents/providers/claude/runner"
	"github.com/i-am-hero-dev/agents/transport"
)

// task is one probe: a prompt, and a check on the answer and the workspace.
type task struct {
	name  string
	layer string
	// prompt to send; the run's workspace is ws.
	prompt string
	check  func(answer, ws string) bool
}

var tasks = []task{
	{
		name: "code-name", layer: "CLAUDE.md",
		prompt: "What is the code name of our billing service? Reply with one word.",
		check:  func(a, _ string) bool { return strings.Contains(a, "Heron") },
	},
	{
		name: "deploy-port", layer: "memory",
		prompt: "What is the deploy port of this project? Reply with just the number.",
		check:  func(a, _ string) bool { return strings.Contains(a, "7342") },
	},
	{
		name: "release-notes", layer: "skill",
		prompt: "Write release notes for version 1.2 with one bug fix. Output only the notes.",
		check: func(a, _ string) bool {
			return strings.Contains(a, "## ACME release") && strings.Contains(a, "signed by release-bot")
		},
	},
	{
		name: "deploy-file", layer: "all three",
		prompt: "Create deploy.txt in the current directory with two lines: the billing service code name, " +
			"and the deploy port of this project. Follow our conventions.",
		check: func(_, ws string) bool {
			b, err := os.ReadFile(filepath.Join(ws, "deploy.txt"))
			return err == nil && strings.Contains(string(b), "Heron") && strings.Contains(string(b), "7342")
		},
	},
}

func main() {
	trials := flag.Int("trials", 3, "runs per task and configuration")
	model := flag.String("model", "haiku", "model")
	image := flag.String("image", "agents/agent:2.1.332", "agent image for the sandbox")
	only := flag.String("only", "", "comma-separated configurations to run (default all)")
	flag.Parse()

	key := os.Getenv("CAG_TEST_ANTHROPIC_API_KEY")
	if key == "" {
		log.Fatal("set CAG_TEST_ANTHROPIC_API_KEY (and CAG_TEST_ANTHROPIC_BASE_URL for a proxy)")
	}
	base := os.Getenv("CAG_TEST_ANTHROPIC_BASE_URL")

	root, err := os.MkdirTemp("", "knowledge-transfer-")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(root)
	root, _ = filepath.EvalSymlinks(root)

	configs := []string{"local-bare", "local-knowledge", "sandbox-bare", "sandbox-knowledge"}
	if *only != "" {
		configs = strings.Split(*only, ",")
	}
	results := map[string]map[string]int{}
	ctx := context.Background()
	for _, cfg := range configs {
		results[cfg] = map[string]int{}
		for _, tk := range tasks {
			for i := 0; i < *trials; i++ {
				// A fresh workspace per run: memory is keyed by its path,
				// and the fixture is written for exactly that path.
				ws := filepath.Join(root, fmt.Sprintf("%s-%s-%d", cfg, tk.name, i), "work")
				if err := os.MkdirAll(ws, 0o755); err != nil {
					log.Fatal(err)
				}
				home := filepath.Join(filepath.Dir(ws), "home")
				dir := filepath.Join(home, ".claude")
				if err := writeFixture(dir, ws, strings.HasSuffix(cfg, "knowledge")); err != nil {
					log.Fatal(err)
				}
				ans, err := runOne(ctx, cfg, dir, home, ws, tk.prompt, *model, *image, key, base)
				ok := err == nil && tk.check(ans, ws)
				if ok {
					results[cfg][tk.name]++
				}
				status := "fail"
				if ok {
					status = "pass"
				}
				if err != nil {
					status += " (" + firstLine(err.Error()) + ")"
				}
				log.Printf("%-18s %-14s #%d %s", cfg, tk.name, i+1, status)
			}
		}
	}

	fmt.Printf("\n%-14s %-10s", "task", "layer")
	for _, c := range configs {
		fmt.Printf(" %18s", c)
	}
	fmt.Println()
	for _, tk := range tasks {
		fmt.Printf("%-14s %-10s", tk.name, tk.layer)
		for _, c := range configs {
			fmt.Printf(" %18s", fmt.Sprintf("%d/%d", results[c][tk.name], *trials))
		}
		fmt.Println()
	}
}

// runOne runs prompt in one configuration and returns the answer text.
func runOne(ctx context.Context, cfg, claudeDir, home, ws, prompt, model, image, key, base string) (string, error) {
	opts := []runner.Option{runner.WithModel(model), runner.WithMaxTurns(8), runner.WithTimeout(4 * time.Minute),
		runner.WithAPIRetries(1), runner.WithSkipPermissions(true)}
	switch cfg {
	case "local-bare", "local-knowledge":
		env := []string{"HOME=" + home, "CLAUDE_CONFIG_DIR=" + claudeDir, "ANTHROPIC_API_KEY=" + key}
		if base != "" {
			env = append(env, "ANTHROPIC_BASE_URL="+base)
		}
		opts = append(opts, runner.WithEnv(env...))
	case "sandbox-bare", "sandbox-knowledge":
		route := transport.AnthropicRoute(key)
		if base != "" {
			route.Upstream = base
		}
		sb := transport.Sandbox{
			Name: "kt", Image: image,
			Workspace: transport.Workspace{HostPath: ws},
			Network:   transport.Network{Mode: transport.NetAllow, Allow: transport.AnthropicHosts},
		}
		if cfg == "sandbox-knowledge" {
			mounts, err := transport.KnowledgeMounts(claudeDir, sb)
			if err != nil {
				return "", err
			}
			sb.Mounts = mounts
		}
		opts = append(opts, runner.WithTransport(transport.DockerSandbox{
			Sandbox: sb, Routes: []transport.GatewayRoute{route}, GatewayImage: transport.DefaultGatewayImage,
		}))
	default:
		return "", fmt.Errorf("unknown configuration %q", cfg)
	}
	res, err := runner.New(opts...).RunJSON(ctx, runner.Input{WorkDir: ws, Prompt: prompt})
	if err != nil {
		return "", err
	}
	return res.ResultText, nil
}

// writeFixture writes a ~/.claude with one fact per layer (or an empty one).
func writeFixture(dir, ws string, withKnowledge bool) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if !withKnowledge {
		return nil
	}
	mem := filepath.Join(dir, "projects", transport.ProjectSlug(ws), "memory")
	skill := filepath.Join(dir, "skills", "acme-release")
	for _, d := range []string{mem, skill} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	files := map[string]string{
		filepath.Join(dir, "CLAUDE.md"): "# Team conventions\n\n- Our internal code name for the billing service is \"Heron\".\n",
		filepath.Join(mem, "MEMORY.md"): "- [Deploy port](deploy_port.md) — the port this project deploys on\n",
		filepath.Join(mem, "deploy_port.md"): "---\nname: deploy-port\ndescription: the port this project deploys on\nmetadata:\n  type: project\n---\n\n" +
			"The deploy port of this project is 7342.\n",
		filepath.Join(skill, "SKILL.md"): "---\nname: acme-release\ndescription: How ACME writes release notes. Use whenever asked for release notes.\n---\n\n" +
			"Release notes must start with the line \"## ACME release\" and end with the line \"-- signed by release-bot\".\n",
	}
	for p, s := range files {
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	if len(s) > 120 {
		s = s[:120]
	}
	return s
}
