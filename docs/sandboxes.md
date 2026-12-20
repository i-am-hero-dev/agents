# Sandboxes

Run each agent in its own isolated box: it sees only its workspace and the
folders you list, reaches only the hosts you allow, and never holds your API
key. Several agents on one machine can work in parallel with their own
resources and dependencies without stepping on each other.

One backend-neutral spec, `transport.Sandbox`, and three backends:

| | `DockerSandbox` | `AppleSandbox` | `SbxSandbox` |
|---|---|---|---|
| Runtime | Docker Engine API (no docker CLI) | Apple `container` (macOS 26+) | sbx microVMs |
| Isolation boundary | container on the shared kernel of Docker's VM | one lightweight VM per container | one microVM per sandbox |
| Lifetime | fresh container per run | fresh container per run | one VM per sandbox name (per repo), reused |
| Allow-list + secrets | our gateway (`cmd/cag-gateway`) beside the agent | our gateway, agent pinned to one route to it | sbx's own policy engine and proxy |
| Needs | Docker | `container system start` | `sbx login`, a global `sbx policy init` |
| Reference image | `sandbox/Dockerfile` | `sandbox/Dockerfile` (imported into `container`) | `sandbox/Dockerfile.sbx` |

When to pick which:

- **Docker**: the default. Everyone has it, a run starts in 1–2 s, and you get
  every hardening knob (pids, no-new-privileges, read-only root, caps).
- **sbx**: the agent runs untrusted or risky code and you want a hypervisor
  boundary, or you want one warm VM per repo with its dependencies installed.
- **Apple container**: a VM per run on a Mac without Docker Desktop or an sbx
  account.

## The spec

```go
sb := transport.Sandbox{
	Name:  transport.NameFor("agent", "/path/to/repo"), // stable per repo
	Image: "agents/agent:2.1.332",
	Workspace: transport.Workspace{HostPath: "/path/to/repo"}, // Mode: WorkspaceClone for a private copy
	Mounts:    []transport.Mount{{HostPath: "/path/to/docs"}},  // read-only unless Writable
	Network: transport.Network{
		Mode:  transport.NetAllow, // NetNone (default), NetAllow, NetOpen
		Allow: transport.AnthropicHosts,
	},
	CPUs: 2, MemoryMB: 4096, PIDs: 1024, // the defaults
}
```

`Normalize` fills hardened defaults: non-root uid 1000, read-only root
filesystem, tmpfs `/tmp` and `$HOME`, all capabilities dropped, no network.
Mounts appear at their host path inside the sandbox. In clone mode the host
checkout is mounted read-only at `/run/sandbox/source` and the agent works on
a private `git clone`, so its changes leave only by `git push`.

## Docker

```go
r := runner.New(runner.WithTransport(transport.DockerSandbox{
	Sandbox:      sb,
	Routes:       []transport.GatewayRoute{transport.AnthropicRoute(os.Getenv("ANTHROPIC_API_KEY"))},
	GatewayImage: transport.DefaultGatewayImage,
}))
res, err := r.RunJSON(ctx, runner.Input{WorkDir: "/path/to/repo", Prompt: "Run the tests."})
```

Under `NetAllow` the agent sits on an internal Docker network with no route
out. Its only exit is the gateway container: HTTP CONNECT to the allow-list,
plus routes like `/r/anthropic/` that add the real key on the way out. The
agent gets `ANTHROPIC_BASE_URL` pointing at the gateway and a placeholder key.
`Up` creates the network and gateway (runs call it lazily), `Down` removes
them.

Images:

```sh
docker build -f gateway/Dockerfile -t agents/gateway:dev .
docker build -f sandbox/Dockerfile -t agents/agent:2.1.332 sandbox/
```

### Keeping a Docker session across host restarts

Set `client.SessionConfig.Keeper` and use a writable `SessionMount`.
Keep the journal directory outside the workspace and every bind mount.
The host needs the Docker CLI on PATH. The keeper attaches the CLI to a
container created with the regular sandbox limits and gateway policy.

Each kept session gets its own sandbox named `kept-<session-id>`.
Reuse the session ID, keeper directory, transcript mount and Docker daemon
on recovery. `Host.Shutdown` detaches. `Session.Stop` and `Host.Remove`
tear down the containers and network. If a keeper is gone, inspect the
containers with `engine.KeptContainers(ctx, sessionID)` and call
`engine.RemoveKeptSandbox(ctx, sessionID)` after checking ownership.
Apple containers do not support kept sessions.

## Apple container

Same spec and routes as Docker:

```go
t := transport.AppleSandbox{Sandbox: sb, Routes: routes, GatewayImage: transport.DefaultGatewayImage}
```

Apple's host-only network also puts the Mac itself on the network, so a plain
internal network would let the agent reach any host service listening on
`0.0.0.0`. To close that, the agent starts as root only long enough to cut its
routing table down to one route to the gateway, then `setpriv` drops it to uid
1000 with no capabilities. The image needs `ip` (iproute2) and `setpriv`, and
the run fails closed without them. `Up` probes the gateway's way out. If the
runtime has lost its network bridge (seen occasionally on `container` 1.7.1),
it says to run `container system stop && container system start`.

The runtime does not support a pids limit (`--ulimit nproc` is used instead),
no-new-privileges, a swap setting, or fractional CPUs.

## sbx

```go
t := transport.SbxSandbox{
	Sandbox: sb, // Image: "agents/agent-sbx:2.1.332"
	Secrets: []transport.SbxSecret{transport.AnthropicSbxSecret("api.anthropic.com", "ANTHROPIC_API_KEY")},
}
```

The spec becomes an sbx kit, and sbx enforces the network and secrets itself.
`NetNone` is `--deny-network '**'`. The key is registered with
`sbx secret set-custom` and swapped in by the sbx proxy, so the VM only ever
sees a placeholder. A sandbox's own allow-list cannot narrow a looser global
policy (for example `balanced` allows github.com and npm), so `Up` adds a deny
for every global allow that is not on your list. It then checks the verdicts
with `sbx policy check` and refuses to start if the policy would widen the
list. Hosts outside the list get "approval required", which only a person on
the host can grant (`sbx policy approval`).

```sh
sbx login
sbx policy init balanced     # once per machine; deny-all also works
docker build -f sandbox/Dockerfile.sbx -t agents/agent-sbx:2.1.332 sandbox/
```

## Carrying your knowledge in

Locally the CLI reads layers from `~/.claude` that a sandbox, with an empty
tmpfs `$HOME`, does not have. Only the project's own `CLAUDE.md` comes along
with the workspace.

| Layer | Where | Into the sandbox? |
|---|---|---|
| User instructions | `~/.claude/CLAUDE.md` | yes, read-only |
| Auto memory of this project | `~/.claude/projects/<slug>/memory/` | yes, read-only. The slug is the workspace path with non-alphanumerics turned into `-`, and the sandbox binds the workspace at its host path, so the slug matches inside |
| Skills, subagents, slash commands | `~/.claude/skills`, `agents`, `commands` | yes, read-only (all skills or the ones you name) |
| Settings | `~/.claude/settings.json` | no: hooks run host scripts, and env and permissions are the sandbox's job |
| MCP servers | `~/.claude.json`, `.mcp.json` | not copied. Give HTTP servers explicitly with `MCPRoutes`, see below |
| Plugins | `~/.claude/plugins` | no: the manifest holds host paths |
| Credentials, history | `.credentials.json`, `.claude.json`, `history.jsonl` | never |

```go
home, _ := os.UserHomeDir()
mounts, err := transport.KnowledgeMounts(filepath.Join(home, ".claude"), sb.Sandbox) // or name skills: ..., "go-review"
sb.Mounts = append(sb.Mounts, mounts...)
```

Each skill is mounted on its own and symlinks are resolved, because a link
would point at a path that does not exist inside the sandbox. In clone mode
the memory is read under the host checkout's slug and mounted under the slug
of `/home/agent/work`, where claude runs.

**Measured** with `examples/knowledge-transfer`, which uses a fixture
`~/.claude` with one fact per layer and deterministic checks. Haiku, 3 runs
per cell, through the cerber proxy, 2026-11-28:

| Task (layer) | local, bare | local, knowledge | sandbox, bare | sandbox + `KnowledgeMounts` |
|---|---|---|---|---|
| code name (CLAUDE.md) | 0/3 | 3/3 | 0/3 | 3/3 |
| deploy port (memory) | 0/3 | 3/3 | 0/3 | 3/3 |
| release notes (skill) | 0/3 | 3/3 | 0/3 | 3/3 |
| write deploy.txt (all three) | 0/3 | 3/3 | 0/3 | 3/3 |

With a real `~/.claude` and this repo as the workspace, the bare sandbox
answered UNKNOWN to "what number did I ask you to remember", to "may you
create a git branch on your own" and to "your Go review skill". With the
mounts it answered `7`, `NO` (citing the user CLAUDE.md) and `go-review`.

```sh
set -a; . ./.env; set +a     # CAG_TEST_ANTHROPIC_API_KEY [+ CAG_TEST_ANTHROPIC_BASE_URL]
go run ./examples/knowledge-transfer -trials 3
```

## Keeping a conversation across runs

In `DockerSandbox` and `AppleSandbox` every run is a fresh box, and its
`$HOME` is a tmpfs. The CLI writes the session to
`$HOME/.claude/projects/<slug>/<id>.jsonl`, so the session dies with the box.
The next `runner.RunStream` with `Input.Resume` fails with
`No conversation found with session ID`. The workspace on the host does stay.

There are three ways to keep a conversation. Pick by how often messages come:

| Shape of the work | Use | Box lifetime |
|---|---|---|
| A live flow: many turns in a row, one process | `client.Client` over the sandbox | one box from `New` until `Close`; all `Query` calls share it |
| Rare messages, minutes or hours apart (a task chat, one `claude -p --resume` per message) | `runner` + `transport.SessionMount` | a fresh box per message, nothing idles; the session lives in a host folder |
| A warm environment with installed dependencies, reused per repo | `SbxSandbox` | one VM per sandbox name; `$HOME` survives between runs |

A graph that runs `Agent` nodes through `runner` gets a box per node, so it
is the second row. Each node sees the files the previous node left in the
workspace, but its conversation comes back only through `Resume` +
`SessionMount`.

```go
m, err := transport.SessionMount("/var/lib/myservice/sessions", sb.Sandbox)
sb.Mounts = append(sb.Mounts, m)

first, _ := runner.New(runner.WithTransport(sb)).RunStream(ctx, runner.Input{WorkDir: ws, Prompt: "..."}, nil)
// later, in another box:
next, _ := runner.New(runner.WithTransport(sb)).RunStream(ctx, runner.Input{WorkDir: ws, Prompt: "...", Resume: first.SessionID}, nil)
```

`SessionMount` mounts read-write only `<hostDir>/<slug>`, at
`$HOME/.claude/projects/<slug>`. The slug is the slug of the directory claude
runs in inside the box. The mount creates the folder with mode 0700. A box sees only its own workspace's sessions,
never other workspaces' sessions and never credentials or settings. Use a
state directory of your service as `hostDir`. Pointing it at the real
`~/.claude/projects` shares sessions with your local Claude Code. Do that only
on purpose. A run whose `Input.WorkDir` is a subdirectory has its own slug
and needs its own mount. The mount fits next to `KnowledgeMounts`: the
read-only memory mount sits inside it.

The integration test `TestIntegrationSandboxResumeAcrossRuns` (runner) checks
both sides. Without the mount, the resume fails with the CLI's
no-conversation error. With the mount, the second box answers with a code
word told only to the first box.

## MCP servers

MCP in a sandbox is **deny-by-default**. Every sandbox backend runs claude
with `--strict-mcp-config`, so a `.mcp.json` in the workspace is not loaded
and your local servers do not come along. Only **HTTP** servers you list
explicitly are available. Their credentials stay in the gateway, the same
way as the Anthropic key:

```go
routes, mcpConfig, err := transport.MCPRoutes(transport.MCPServer{
	Name: "iamhero", URL: "https://iamhero.dev/mcp", Value: "Bearer " + os.Getenv("IAMHERO_TOKEN"),
})
sb := transport.DockerSandbox{Sandbox: spec, Routes: append(routes, transport.AnthropicRoute(key)), GatewayImage: transport.DefaultGatewayImage}
r := runner.New(runner.WithTransport(sb), runner.WithToolLockdown("iamhero"))
res, err := r.RunJSON(ctx, runner.Input{WorkDir: repo, Prompt: p, MCPConfigPath: mcpConfig}) // a JSON string works too
```

`AppleSandbox` takes the same routes. Its agent has no DNS, so the backend
points `http://gateway:3128` in the arguments at the gateway's IP. For
`SbxSandbox` there is no gateway, so the sbx proxy swaps the credential in:

```go
secrets, allow, mcpConfig, err := transport.SbxMCP(transport.SbxMCPServer{
	Name: "iamhero", URL: "https://iamhero.dev/mcp", ValueEnv: "IAMHERO_AUTH", // host var holding "Bearer <token>"
})
sb := transport.SbxSandbox{Sandbox: spec, Secrets: append(secrets, anthropicSecret)}
sb.Sandbox.Network.Allow = append(sb.Sandbox.Network.Allow, allow...)
```

Here the agent's header is `${CAG_MCP_IAMHERO}`. The CLI expands it from the
VM environment, where it holds only a placeholder, and the sbx proxy replaces
the placeholder on requests to that host.

With the gateway, the agent's config points each server at
`http://gateway:3128/r/mcp-<name>/` and holds no token. The gateway adds the header on the way out and streams
replies (SSE) unbuffered. Keys are passed only explicitly: nothing is read
from `~/.claude.json` or `.credentials.json`. Stdio servers (local binaries)
and OAuth servers are not supported.

A real remote HTTP MCP server (67 tools) connects through each of Docker,
Apple container and sbx. With a wrong token it reports `failed` on all
three. A further integration test with a local HTTP MCP server verifies:

- With the route, the tool answers through the gateway.
- Without the route, the agent has no MCP server at all.
- A workspace `.mcp.json` is ignored.
- The token is in neither the sandbox's env nor its files.

With `--strict-mcp-config` removed the same test fails, because the
workspace `.mcp.json` gets loaded.

## Failing fast on a bad key

A rejected key makes the CLI retry for minutes. `RunStream` and `client.Query`
stop at the first 401/403 retry with `claudecli.AuthError`. For `Run`/`RunJSON`
(which get no retry events) cap the CLI's own retries in tests and CI:

```go
r := runner.New(runner.WithTransport(t), runner.WithAPIRetries(0))
```

## Verified

Integration tests run against the real runtimes and assert the effect:

- An unmounted host folder is invisible.
- A read-only mount and the root filesystem reject writes.
- `NetNone` reaches nothing.
- The allow-list holds, including `--noproxy '*'`, direct-IP and host-service
  bypass attempts.
- The key is in neither the env nor the files.
- Cancel removes the box.
- With `SessionMount`, a run in a new box resumes the session of an earlier
  one; without it, the resume fails.

Each test was also run with its protection removed, to confirm that it fails.
End-to-end, the real `claude` answers from inside every backend:
`go test -tags integration ./transport ./providers/claude/runner`.
