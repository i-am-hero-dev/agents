package transport

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
)

var slugUnsafe = regexp.MustCompile(`[^A-Za-z0-9-]`)

// ProjectSlug is the directory name the claude CLI uses for a project under
// ~/.claude/projects: the absolute path with every character other than a
// letter, digit or '-' replaced by '-' ("/Volumes/A/x" → "-Volumes-A-x").
func ProjectSlug(path string) string {
	return slugUnsafe.ReplaceAllString(path, "-")
}

// KnowledgeMounts carries the knowledge the CLI reads from a local ~/.claude
// into sandbox s, read-only, at the sandbox's $HOME/.claude:
//
//   - CLAUDE.md, the user-level instructions;
//   - projects/<slug>/memory, the auto memory of s's workspace. It is read
//     from the host checkout's slug and mounted under the slug of the
//     directory claude runs in inside the sandbox (the same path for a bind
//     workspace, /home/agent/work for a clone). A run whose Input.WorkDir is
//     a subdirectory has its own slug, as it does locally;
//   - skills, every entry (or only the names given), each mounted on its own
//     so that a symlinked skill is resolved to its real directory;
//   - agents and commands (custom subagents and slash commands).
//
// Missing layers are skipped. Nothing else is mounted: no credentials
// (.credentials.json, .claude.json), no settings.json (its hooks and MCP
// servers point at host paths and services), no plugins (their manifest
// holds host paths), no history. claudeDir is usually
// filepath.Join(os.UserHomeDir(), ".claude").
func KnowledgeMounts(claudeDir string, s Sandbox, skills ...string) ([]Mount, error) {
	home := filepath.Join(agentHome, ".claude")
	var ms []Mount
	// add mounts claudeDir/src at home/dst. Links are resolved: a bind mount
	// of a symlink would point at a path that does not exist inside.
	add := func(src, dst string, wantDir bool) error {
		real, err := filepath.EvalSymlinks(filepath.Join(claudeDir, src))
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		fi, err := os.Stat(real)
		if err != nil {
			return err
		}
		if fi.IsDir() != wantDir {
			return fmt.Errorf("knowledge: %s: unexpected file type", filepath.Join(claudeDir, src))
		}
		ms = append(ms, Mount{HostPath: real, Target: filepath.Join(home, dst)})
		return nil
	}
	if err := add("CLAUDE.md", "CLAUDE.md", false); err != nil {
		return nil, err
	}
	hostSlug := ProjectSlug(filepath.Clean(s.Workspace.HostPath))
	boxSlug := ProjectSlug(filepath.Clean(s.WorkDir()))
	if err := add(filepath.Join("projects", hostSlug, "memory"), filepath.Join("projects", boxSlug, "memory"), true); err != nil {
		return nil, err
	}
	if len(skills) == 0 {
		entries, err := os.ReadDir(filepath.Join(claudeDir, "skills"))
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		for _, e := range entries {
			skills = append(skills, e.Name())
		}
		sort.Strings(skills)
	}
	for _, name := range skills {
		if name == "" || name != filepath.Base(name) || name == "." || name == ".." {
			return nil, fmt.Errorf("knowledge: bad skill name %q", name)
		}
		p := filepath.Join("skills", name)
		real, err := filepath.EvalSymlinks(filepath.Join(claudeDir, p))
		if err != nil {
			continue // missing, or a dangling link: nothing to carry
		}
		if fi, err := os.Stat(real); err == nil && fi.IsDir() {
			ms = append(ms, Mount{HostPath: real, Target: filepath.Join(home, p)})
		}
	}
	for _, d := range []string{"agents", "commands"} {
		if err := add(d, d, true); err != nil {
			return nil, err
		}
	}
	return ms, nil
}

// SessionMount keeps the CLI's sessions of sandbox s across runs, so a later
// run with Input.Resume finds the conversation of an earlier one. Every run in
// a DockerSandbox or AppleSandbox gets a fresh box whose $HOME is a tmpfs, and
// the CLI writes a session to $HOME/.claude/projects/<slug>/<id>.jsonl, so
// without this mount the session dies with the box and --resume finds nothing.
//
// Only this workspace's session folder is mounted, read-write: hostDir/<slug>
// at $HOME/.claude/projects/<slug>, where <slug> is ProjectSlug of the
// directory claude runs in inside the box (s.WorkDir()). The folder is created
// (0700) if missing. Boxes never see the sessions of other workspaces, nor
// credentials, settings or anything else of a ~/.claude. A run whose
// Input.WorkDir is a subdirectory has its own slug and needs its own mount.
//
// hostDir is a directory the caller owns, e.g. a state dir of the service.
// Pointing it at the real ~/.claude/projects shares sessions with the local
// Claude Code — a deliberate choice, not a default. Add the Mount to
// s.Mounts; it can sit next to KnowledgeMounts (its read-only memory mount
// lands inside this one).
func SessionMount(hostDir string, s Sandbox) (Mount, error) {
	if !filepath.IsAbs(hostDir) {
		return Mount{}, fmt.Errorf("sessions: %q must be an absolute path", hostDir)
	}
	slug := ProjectSlug(filepath.Clean(s.WorkDir()))
	dir := filepath.Join(filepath.Clean(hostDir), slug)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Mount{}, fmt.Errorf("sessions: %w", err)
	}
	return Mount{HostPath: dir, Target: filepath.Join(agentHome, ".claude", "projects", slug), Writable: true}, nil
}
