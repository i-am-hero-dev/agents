# CLAUDE.md — agents (i-am-hero-dev)

A Go library that drives coding-agent CLIs as subprocesses, provider-neutral:
the `agent` core (Session, Event, Capabilities) and `host` know no provider;
Claude Code (`claude`) is the first provider under `providers/claude`, with
an interactive session client, in-process Go tools, permission/hook
callbacks and inline subagents. Orchestration (`flow/`, `eval/`) sits on top
and the core never imports it.

Module: `github.com/i-am-hero-dev/agents` · Go 1.27.

## What this is (and isn't)

- It is a **client around agent binaries**. For Claude it builds CLI argv,
  streams the prompt over stdin, and parses `--output-format json`/`stream-json`
  back into typed Go structs (same architecture as the Python
  `claude-agent-sdk`). A new provider implements `agent.Session`, passes
  `host/hosttest.Run`, and reports `agent.Capabilities` honestly.
- It does **not** reimplement the agent loop, context management, or model
  calls — those live inside the agent's CLI.
- It is **infrastructure-free**: no orchestration framework, no VCS auth, no
  third-party logger baked in. Those are the caller's job and attach via seams
  (a `ProgressFunc` callback, a stdlib `*slog.Logger`).

## Package map

| Package | Responsibility |
|---|---|
| `providers/claude/claudecli` | Output types + parsers: `ParseOutput`, `ParseStreamLine`, `ExtractTextFromStream`, typed content blocks, partial-stream deltas, `TaskEvent` (`StreamEvent.Task()`, `AgentID`: sub-agents and background tasks, `task.go`), `CheckInvariants` (tool_use/result pairing, one result, one session), `AuthFailure`/`AuthError` (401/403 `api_retry`). No deps. |
| `providers/claude/runner` | One-shot execution: `Run` (`--print`), `RunJSON`, `RunStream` (+ `ProgressFunc`), retries with `Resume`, plugins (`SpendCap`), `WithToolLockdown` (MCP-only tools: `--tools ""` + `--strict-mcp-config` + `mcp__<srv>__*`), `Effective(Input)`, `Preflight`/`WithPreflight`. Process-group teardown on cancel/timeout. A 401/403 `api_retry` ends `RunStream` (and `client.Query`) at once with `claudecli.AuthError`; `Run`/`RunJSON` get no such event, so cap the CLI's own retries with `WithAPIRetries(n)` (`CLAUDE_CODE_MAX_RETRIES`; 0 in tests/CI); `RunJSON` maps a 401/403 result to `AuthError`. `WithMinimal` (`--bare --strict-mcp-config --exclude-dynamic-system-prompt-sections`): ~1.8k-token prefix that the prompt cache reuses across launches; only Bash/Edit/Read, auth only by `ANTHROPIC_API_KEY`. |
| `providers/claude/client` | Interactive multi-turn session over bidirectional stream-json: `New`/`Query`/`Send`/`Interrupt`/`Close`, `SessionID`/`Resume`/`ForkSession`, plus the control protocol: `can_use_tool` callbacks, hooks, inline agents, skills allowlist, `OnAskUser`. `events.go`: `Config.OnEvent` gets every `Event` of the process's life (sent, stream lines, permission asked/settled, exited); `Send` is non-blocking; turn boundaries come from the CLI's echo of each message (`--replay-user-messages` → `EventAccepted`, `Steer` = folded into the running turn), and `Busy`/`Query` count by it (without echoes they fall back to write→result); a message a hook refused counts too, and a `Query` whose own prompt was refused returns `*claudecli.RefusedError`. `input.go`: `SendParts` (text, images, `@file` references; `MaxImageBytes`/`MaxImages`/`MaxMessageBytes`, `ImageTypes`; a refused part is an `*InputError`, nothing is sent). Sub-agents: `Tasks`/`Active`/`StopTask` (client.go `account` tracks `task_*` lines; `ownTurnDue` keeps `Busy` from a task's end to the CLI's own turn, not after an `Interrupt`); Session stop/idle use `Active`. `callbacks.go`: `ApprovalTimeout` (+`NoTimeout`) for CanUseTool/OnAskUser, a timeout is a deny, `PermissionContext.AgentID`; `control_cancel_request` cancels a callback. `session.go`: `Config.Process` + `Config.Committed`: take over a running kept agent (no start, no initialize; journal replayed for state, events only after Committed, `Event.Seq`; a replayed control request goes to the callbacks only if the keeper still lists it pending), `Client.Detach`. `Session` = a conversation across processes (start on demand, restart with `--resume` after a crash or `IdleTimeout`, `Release`/`Reacquire` hand-over, `History`); `SessionConfig.Keeper`/`Committed`: each process runs behind a keeper in its own numbered dir under `Keeper.Dir`, `Session.Detach` leaves it running, `TakeOver` (or the first start) of a later Session delivers every journal after the commit point, oldest first (a live keeper attached, a gone one read from its file via `transport.OpenJournal`); a transient attach failure deletes nothing; a journal is retired only once the commit moved to a newer keeper; a pending approval is announced again at attach, one answered before the attach comes as `Event.Settled` history; a lost controller connection (fenced, behind) takes the journals over again, never starts a second keeper while one runs, and emits nothing the Session already emitted; `Event.Keeper` (`KeeperID`) + `Seq` name a journal line, `Event.PriorCost` carries a taken-over process's committed cost. `goal.go`: the session's goal (`SessionConfig.Goal`, `SetGoal`): in the system prompt at every launch, as `UserPromptSubmit` hook context while the process runs (never into a turn already open); applied only when the CLI's output proves it (initialize answered; the message echoed, then answered), else pending and offered again; a kept process's offers are read from notes in its journal. `lock.go`: per-session lock file next to the transcript (`LockSession`, `HeldError`, `ProjectDir`), flock on Unix. |
| `agent` | The provider-neutral core: the `Session` interface every provider implements, imports no provider. `capabilities.go`: `Capabilities` (method on `Session`) = what a provider/transport can do; orchestration reads these flags, never a provider's name; a false flag = the call returns `ErrUnsupported`. `event.go`: the neutral `Event` (JSON round-trip; kinds sent/accepted/text/tool_use/tool_result/turn_end/approval/approval_done/started/stopped/exited/other, `Raw` = the provider's line). `eventlog.go`: `EventLog` numbers events (`Seq`), keeps the newest by count and size, `Since`/`Follow(ctx, afterSeq)` replay then stream live; a cursor older than the log is a `*GapError` (`ErrGap`); a follower that falls behind gets its channel closed; `eventkeep.go`: `Keep(hook, patience, lost)` shows an event only once the hook took it, and ends the log with `ErrNotKept` when it keeps failing (Codex: `Config.Keep`, the session then interrupts and ends); `ResumeAt` keeps seqs unique across a host restart, `Reserve` records them in the registry (`<id>.seq`, per 1000) before they are handed out, so a crash reuses none. `input.go`: `Part` (text, `Image`, file reference; JSON), `InputError`/`ErrInvalidInput`, `Host.SendParts`. `session.go`: the `Session` interface a host drives (Send, SendParts, Events, Interrupt, SetModel/SetPermissionMode/Compact, Tasks/StopTask, Approve/Pending, Stop, Release/Reacquire, State, Close); sub-agents: `EventTask` + `Task`, `Event.Agent`, `Approval.AgentID`, busy while a task runs (no eviction), `Host.StopTask`, `Info.Tasks`; `Host.SetModel`/`SetPermissionMode` also record the change in the Spec, `State` (idle/live/busy/released/held/failed/closed), `Decision`, `ErrUnknownApproval`, `ErrHeld`. `goal.go`: optional `Goals` interface (`SetGoal`/`Goal`), `GoalState` = desired version + the one the agent has and how (`GoalBySystemPrompt`/`GoalByGuidance`), `EventGoal`. `approvals.go`: `Approvals` (Wait with an `opened` hook that publishes the approval, Answer, List). |
| `host` | Many long-lived sessions for a chat host, provider-neutral; the session types are in `agent`, `host/agent.go` keeps deprecated aliases. `Info.Capabilities`. `host.go`: `Host` = many sessions by id from an `Opener(Spec)` (`Spec` is plain JSON: id, workdir, model, permission mode, transport, options), `MaxLive` cap (stops the least recently active non-busy session, else `ErrTooManyLive`), `IdleAfter` eviction, `Shutdown` stops every agent in parallel and keeps the sessions; with `Config.Registry` (`registry.go`: one `<id>.json` `Record` per session, temp+rename writes, `Load` reports a corrupt file and goes on) `New` reopens every recorded session (`Spec.Existing` → resume, event seqs continue via `ResumeAt`), `LoadErrors` lists what failed. The watcher's applied mark moves only over events it observed: `Commit` fails when the watcher stopped below the seq, a log gap sets `Recovery.Incomplete` (a lost turn then goes to intervention, cleared at the next turn start). A watcher per session saves the record when an approval opens/settles, a turn ends or the agent exits (so a crash keeps it); approvals pending at shutdown/crash are closed on the next start as `cancelled` with `RestartReason` (never allowed). `Spec.Existing` is set by the watcher on `EventAccepted`. Shutdown and Remove take a session's `opMu` (no start after them); a removed entry writes no record. Costs come from `Session.SpentUSD` (not from the lossy event log) plus what the registry kept (`Info.SpentUSD`, `Record.SpentUSD`) and feed `Config.Budget` (`budget.Tracker`); eviction never stops a session while an operation runs on it (per-entry `opMu`); `Spec.MaxCostUSD` / `SetMaxCost` and an exceeded Budget refuse new turns with `*SpendCapError` (`ErrSpendCap`), never stop a running one. `claudehost` turns the CLI's process-cumulative `total_cost_usd` into the turn's own cost per process (`client.Event.Proc`) and adds tokens; its Stop waits for the process's `EventExited`. `recovery.go`: a turn whose process is lost (an exit not on purpose, or a host restart mid-turn) is resumed with a self-check message (`Config.RecoveryMessage`, default `agent.RecoveryMessage` naming the tool call in flight) up to `MaxRecoveries` per turn, else `failed`; a turn that waited on a person (approval, user `Interrupt`) goes to `intervention` (`EventIntervention`), the old approval closed, `Retry` resumes (Attempts reset to 1; a failed start puts the hold back) and the agent asks again under a new id; a resume that cannot start for a definite reason sets `Failed`, one cut short by Shutdown/`ErrTooManyLive` leaves the saved decision for the next host; if the decision cannot be saved nothing is resumed (`Failed` in memory); a turn waits on a person while any approval is open (`Recovery.Blockers`; a cancelled sub-agent approval holds nothing); only the exact self-check text continues the turn, a person's message starts a new one; a deliberate stop (Release/Close/idle/Stop) ending no turn clears `Active`, a Host.Shutdown keeps it; a person's Send lifts the hold only once the session took it; a kept session (`Capabilities.Keep`) is never resumed automatically: a lost or doubtful turn (an exit, a take-over that finds no agent or fails unless held, at runtime or at `New`) goes to `intervention` and a person calls `Retry`, which takes the agent over first and only lifts the hold if one runs, else sends the self-check; kept sessions ignore events at or before `Spec.Committed` (not approvals) and another keeper's exit; a person's new turn resets Blockers/InFlight/UserStop/SelfCheck/Incomplete; the outstanding self-check text is `Recovery.SelfCheck`, saved with `Attempts` (its acceptance after a restart continues the turn); only an approval event counts as person-blocked (a question is one in claudehost; a secret-wait must be reported as an approval); a person's Send lifts the hold and saves; the state (`agent.Recovery`) is in `Record.Recovery`, saved before any resume; a kept agent whose connection only ended (`Event.Detached`) is taken over again, nothing retried; `StallAfter` gives one `EventStalled` per quiet spell of a live turn (heartbeats and task progress do not count). `goal.go`: `Host.SetGoal` saves the desired goal before it returns and starts nothing; `Spec.Goal` in a record or `Info` is read from the session. `worktree.go`: `Spec.Worktree` → Create checks out a git worktree on a new branch as the WorkDir (`Config.WorktreeDir`, default `<repo>-sessions`); Remove deletes it only when it holds no changes and no commits of its own, else `*WorktreeKeptError`. `ErrUnsupported`/`UnsupportedError`: a transport cannot do what the host needs; `claudehost.Open` refuses a transport without Resume (`AllowNoResume`) and locks next to the transcript by default (`NoLock`). `providers/claude/claudehost`: `Open(Config)` adapts `client.Session` (owns CanUseTool, ApprovalTimeout default NoTimeout, approval id = control request id; `Convert` maps client events). Kept agents (`Capabilities.Keep`, `agent.Keeper` = TakeOver/Detach): Shutdown detaches instead of stopping, `New` takes each kept session over (its `Record.Kept` keeps Pending open, they come again from the journal), `Commit(id, seq)` (waits, up to `CommitWait`, until the watcher applied that event to the Recovery; `CommitContext` bounds the wait by a context)  stores that event's `agent.Source` (keeper id, journal seq, part) in `Spec.Committed`, the watermark moving only after the save and only forward by host log seq (`Spec.CommittedAt`), across keepers; `Spec.Counted` (from `claudehost.Session.SpentMark`, saved with SpentUSD) keeps a replayed turn's cost from being counted twice; kept approvals come from the journal with a Source (`Approvals.Open` registers them before they are published); `claudehost.CommittedFrom` turns it into `SessionConfig.Committed`; a consumer dedups by Source (S4/S6 in `claudehost/keeper_test.go`: a subprocess host killed mid-turn and crashed at each commit boundary). `host/hosttest`: in-memory fake `Session` and `Run(t, open)`, the conformance suite every provider must pass (claudehost runs it on the real claude + fakeapi). |
| `keeper` | A process that outlives its controller: starts an agent CLI with pipes, journals every stdout line and every command with a gapless seq (`journal.jsonl`, quota, partial last line, capped `stderr.log`), serves one controller at a time over a 0700 unix socket (`Attach`/`Conn`, `Run`/`Main`). Attach = epoch fence of the old controller + snapshot (pending control requests via `Tracker`, carried-out command ids) + replay after a seq, nothing lost or doubled; commands carry ids (a resend gets the same outcome, `dup`), `ErrUncertain` when the answer was lost; stdin written by one goroutine so a non-reading agent blocks only its writes. `exit.json` + linger after exit. Protocol in `doc.go`. |
| `permissions` | Ordered Allow/Deny/Ask rule `Policy` for `can_use_tool` (`Policy.CanUseTool()`), Claude Code pattern syntax, shell-aware matching for `Bash` and `Monitor` (Allow/Ask: plain-word whitelist; Deny: normalized segments, wrappers stripped). Fuzzed. Known limit: Deny is lexical, it does not see `eval`/`sh -c "$x"`. |
| `tools` | Expose Go functions to the agent as MCP tools, in-process: `Serve`, `Register[In,Out]`, `Registry.ServeMCP`. The server requires a random bearer token. |
| `gateway` | The one way out of a sandbox network: CONNECT egress to a host:port allow-list (anchored, dot-boundary wildcards; fuzzed) + `/r/<name>/` reverse-proxy routes that inject a secret header, so keys never enter the sandbox. `forward.go`: plain TCP forwards (`Forward`, `ServeForwards`) to services the host names, e.g. test databases. Port of iamhero `cmd/egress-proxy`. |
| `mcp` | Writes `--mcp-config` files (`HTTPServer`/`StdioServer`/`WriteConfig`). |
| `providers/pi` | The Pi coding agent as an `agent.Session` over its stdio RPC (`docs/pi-rpc.md`), always behind a keeper. `events.go`: every event is made from a journal line (`apply`), live and replayed alike; `run.go`: one agent process, its reader, take-over and start; `rpc.go`: commands and their responses; `approve.ts`: the embedded extension that asks before a tool runs and fails closed. One owner per session (flock in the keeper base directory). `scenarios_test.go` runs on a fake Pi (this test binary) and, with `-tags integration`, on the real one with a scripted local model. |
| `internal/keptdir` | The numbered keeper directories of one session (list, retire after a commit, next), shared by `providers/claude/client` and `providers/pi`. |
| `transport` | How the binary is launched: `Local` (default), `DockerExec`, `DockerRun`, `SSH`, `Keeper` (`keeper.go`: the agent runs under a detached keeper process that outlives the host; `Reattach(dir, after)` → `*KeeperProcess`, a `LineSource` whose lines carry the journal seq; `Detach`; wraps `*exec.Cmd` transports and a session-scoped `DockerSandbox` via the Docker CLI). Builds the `*exec.Cmd`; runner/client own piping + teardown. `Terminator` (`teardown.go`) stops the remote claude via `CommandOpts.RunID`/`CAG_RUN_ID`; `Preflight` (`preflight.go`) checks binary, version, auth. `Sandbox` (`sandbox.go`): backend-neutral isolation spec (workspace bind/clone, ro/rw mounts, network none/allow/open, limits, secret names) with hardened defaults via `Normalize`. `Capabilities` (`capabilities.go`): per transport `Resume` (a later process finds the conversation) and `TranscriptDir` (where transcripts land on this machine, for the lock): Local/DockerExec/SSH resume, DockerRun not, Docker/Apple sandbox only with a writable `SessionMount` (its host dir), Sbx reports nothing. `Process`/`Starter` (`process.go`): runner/client start every transport through `transport.Start`. `Engine` (`engine.go`): stdlib Docker Engine API client over the unix socket (images, networks, container lifecycle, multiplexed attach). `DockerSandbox` (`sandbox_docker.go`): a fresh hardened container per run (ro root, tmpfs /tmp+$HOME, cap-drop ALL, no-new-privileges, init, caps, non-root); NetNone/NetOpen, or NetAllow/Routes via an internal network + `cmd/cag-gateway` container (`gateway/Dockerfile`); `Up`/`Down`. `MCPRoutes` (`mcp.go`): explicit HTTP MCP servers as gateway routes holding the token + an `--mcp-config` JSON pointing at them (Apple rewrites the gateway name to its IP in args); `SbxMCP`: the same for sbx via secret placeholders in `${CAG_MCP_<NAME>}` headers; sandboxes always add `--strict-mcp-config` for claude (MCP deny-by-default). `KnowledgeMounts`/`ProjectSlug` (`knowledge.go`): carry ~/.claude's CLAUDE.md, this project's memory, skills, agents and commands into a sandbox read-only (never credentials, settings, MCP or plugins); `SessionMount` mounts this workspace's `projects/<slug>` read-write from a caller's host dir so `Resume` survives a fresh box per run. `AppleSandbox` (`sandbox_apple.go`): the same over Apple `container` (`container run`; NetAllow = internal network + gateway by IP, and the agent starts as root only to keep a single /32 route to the gateway, then `setpriv` drops to the user with no caps; `Up` probes gateway egress; `Forwards` adds TCP pipes through the gateway, given to the agent as `SANDBOX_FWD_<NAME>`, `forward.go`). `SbxSandbox` (`sandbox_sbx.go`): an sbx microVM per sandbox name from a generated kit spec; network and secrets enforced by sbx itself (`--deny-network`, kit allow-list plus denies for every global allow not ours, `secret set-custom`); `Up` verifies verdicts with `sbx policy check`. Image: `sandbox/Dockerfile.sbx`. |
| `providers/claude/sessions` | Read-only view of local Claude Code transcripts (`~/.claude/projects/<slug>/*.jsonl`): `History`/`ReadHistory`/`TranscriptPath` (`history.go`: one session's conversation as typed `Message`s, fuzzed), `Reader.List(since, repo)` → `Session` (title, branches incl. ones created/pushed by Bash, first prompt, last words, `MidTool`, activity bursts, gates = commit/push/test tool_use→tool_result pairs); subagent transcripts folded in, `isSidechain` skipped in the main file, half-written last line tolerated; per-file cache by mtime+size. `RunningCommands`/`Scanner`/`CommandsIn`/`Busy`: agent commands running now by cwd (macOS lsof+ps, Linux /proc+ps, exec injectable). Fuzzed line parser. |
| `workspace` | Project/session dirs, `CLAUDE.md` placement, git worktrees, `RunGit`, `Status` (`status.go`: unpushed/uncommitted/behind + merge conflict paths via `git merge-tree --write-tree`, no checkout; `MergeChecked=false` on git < 2.38). |
| `signal` | Marker-agnostic outcome detection. |
| `flow/graph` | Typed execution graphs (`Graph[S]`): nodes, conditional edges/loops, parallel fan-out, `Group` stages, `Interrupt`/`Resume`, `InterruptReview`, `EmitArtifact`, `Watch` (presentation-only observer links, not in the topo hash), `Agent` nodes over runner, per-node `Report`, `Mermaid()`, `Topology()`. Observers in `events.go` (optional interfaces by type assertion). **Durable runs:** `checkpoint.go` (`CheckpointStore`, `FileStore`, `MemStore`, `Record`), `durable.go` (`WithCheckpointStore`, `Recover`, `Fork`, `IdempotencyKey`, `AllowTopologyChange`), `group.go`, `artifact.go`, `review.go`. **Subgraphs:** `subgraph.go` (`AddSubgraph`: Compile inlines a `Graph[S]` as `name/node` nodes plus a group; edges to/from the name are rewired). **Pause between nodes:** `pause.go` (`PauseSignal`, `WithPauseSignal`, `FilePause`, `MemPause`, `ErrPaused`; Recover clears and continues, also with a rebuilt binary — `debugbin_test.go` builds `testdata/debugbin` buggy and `-tags fixed`). |
| `eval` | Agent evals: trajectory matching, ROUGE/judge (+`JudgeSamples`, rubrics), budgets, pass rate / `PassAtK`, user simulation, JSON eval sets, `RunT`. Metrics come from stream lines or recordings. |
| `recording` | JSONL run recordings (`runner.WithRecorder`) + `ReplayTransport` for offline replay. One file is replay fixture, eval golden and `cag trace` input. |
| `providers/claude/clitest` | Fake `claude` binaries for tests (`FakeCLI`, `FromRecording`, step builders, argv/stdin capture). |
| `flow/fleet` | Worker pool over worktrees (dependency DAG, spend cap). |
| `budget` | Cross-run spend tracking. |
| `cmd/cag-gateway` | The gateway as a container entrypoint, configured by `GATEWAY_ADDR`/`GATEWAY_ALLOW`/`GATEWAY_ROUTES`. Image: `docker build -f gateway/Dockerfile -t agents/gateway:dev .` |
| `cmd/cag` | The CLI: `run`, `fleet`, `trace`, `runs`, `pause`, `sessions`, `attach` (takes a `client.Session` lock and runs `claude --resume`), `version`. |
| `otel/` (separate module) | OpenTelemetry adapters for `runner.Observer` and `graph.Observer`. |
| `temporal/` (separate module, Temporal SDK v1.50) | Graphs as Temporal workflows, one activity per node (`Register`, `Start`, `Wait`, `Answer`, `PendingQuestion`); built on `graph.Runnable.Step`. Integration tests need `temporal server start-dev`. |
| `examples/` | Runnable demos, incl. `pipeline`, `pizza` (durable `-store`/`-recover`), `pgstore` (Postgres `CheckpointStore`), `session-host` (the `host` package over HTTP + SSE with a bearer secret: create/list/send/events from seq/approve/release/model/mode; try it with curl). |
| `internal/trace` | HTML rendering for `cag trace`. |
| `internal/procgroup` | Cross-platform process-group setup/kill. |
| `internal/fakeapi` | Fake Anthropic Messages API (streaming + not) for tests that run the real `claude` with no model: `Start(t, Script)`, `Server.Env(home)`, `Request.Last/Has`. |
| `internal/keepertest` | Ends a keeper a test started and waits for its last file, so the test can remove the folder; `StartPrograms` keeps starting programs during a test (they hold copies of open files). |
| `internal/readmetest` | Parses every ```` ```go ```` fence of README.md; keep it green when editing the README. |

## Commands

```sh
go build ./...
go test ./...                      # unit tests — no claude needed (fake binaries)
go test ./... -cover               # per-package coverage
go vet ./... && gofmt -l .         # lint/format gate (gofmt must print nothing)

# Real integration tests — require `claude` on PATH + credentials. Cost money.
go test -tags integration ./...    # uses the cheap haiku model

scripts/fuzz.sh 10s                # every native Fuzz* target (CI runs it non-blocking)
scripts/licenses.sh                # third-party licences, all modules (CI and release run it)
go test ./internal/readmetest/     # README go snippets must parse

go run ./cmd/cag trace runs/ --open          # HTML trace of recordings
go run ./cmd/cag runs ./checkpoints [runID]  # durable graph runs / one run's log
go run ./cmd/cag pause ./checkpoints <runID> # pause a run before its next node
```

## Releases

A version tag is never pushed by hand: the Go module proxy keeps every
published version for good. The maintainers tag `main` with a script that
first checks the changelog entry, CI, and the tree and commits for secrets and
private names. Samples in tests and comments are invented: `acme`,
`example.com`, `/work/app`.

## Quality bar

- **Code coverage must stay > 90%** (statements, across the substantive
  packages; `internal/procgroup` syscall glue and `examples` main funcs are
  exempt). When a change drops it below 90%, add tests in the same change.
- Every behavioral claim about the CLI must have an **integration test that
  asserts the behavior** (the effect), not just that data was transmitted.

## Conventions

- **No external runtime deps** beyond the MCP go-sdk (used only by `tools`).
  testify is test-only.
- Unit tests must not require `claude`: they drive **fake binaries** (shell
  scripts emitting canned JSON / speaking stream-json). Anything needing the
  real binary goes behind `//go:build integration` and `t.Skip`s if `claude` is
  absent.
  Acceptance tests a task names by a plain `go test -run X ./pkg/` command
  (`client/*_acceptance_test.go`) run the **real claude binary against a fake
  Anthropic API** (`internal/fakeapi`: an httptest Messages API whose script
  plays the model, plus a fresh HOME). No build tag, no key, no request leaves
  the machine; they skip only if `claude` is not on PATH, and fail if claude
  never reached the fake (traffic went elsewhere). Gate the parent test, not
  only its subtests. Never pick a fixed port for a fake: this session's own
  API proxy may sit on it (`ANTHROPIC_BASE_URL`).
  Exception: the local `claudehost` keeper tests kill hosts, so they run a fake CLI on
  the same `fakeapi`; `go test -tags realclaude ./providers/claude/claudehost/`
  runs them on the real one (do it when the CLI or that fake changes).
- A test that starts a keeper process sets `Unattended: keepertest.Unattended`
  and calls `keepertest.Kill` in `t.Cleanup`: a killed test run has no cleanup.
  A test that stops or kills the keeper itself also needs a process outside it
  that ends both (`armReaper` in `internal/keepertest`), started before the test
  waits for the keeper: the agent may run although that wait fails. The agent
  writes its own pid to a file first, so its group is found after it ended too.
- Keep infrastructure out of the SDK. New infra hooks = new seams (callbacks,
  interfaces, config), never a hard dependency.
- Cost is read via `StreamEvent.Cost()` — current CLI emits `total_cost_usd`,
  older builds `cost_usd`. Never read the raw field directly.
- Functional options on `runner`; plain `Config` structs on `client`/`tools`.
- Graph observers extend `graph.Observer` through optional interfaces (type assertion), never by
  changing the base interface. Durable state `S` must round-trip through JSON.
- Fuzz every parser and every security-relevant matcher (`permissions`, `claudecli`, redaction).

## CLI-version caveats

- `can_use_tool` needs the CLI to emit `control_request{subtype:"can_use_tool"}`
  under `--permission-prompt-tool stdio`. Broken in CLI 2.1.6, fixed in 2.1.196
  (the version this SDK targets). On older CLIs the callback silently won't fire.
- Stream-json per-message `usage` is a mid-stream snapshot (output tokens are
  mostly absent); the `result` event's `usage` holds the run totals. Prefer it.
- A stream-json user message sent while a turn runs is folded into that turn
  at its next step (one result for both); a turn with no next step does not
  take it, and it starts a turn of its own. With `--replay-user-messages` the
  CLI echoes each message (`isReplay: true`) when it takes it (verified on
  2.1.352).
- The CLI waits for a `can_use_tool` answer without a limit; a control_response
  error becomes an error tool_result and the tool does not run; on interrupt it
  sends `control_cancel_request` for a pending approval (verified on 2.1.352).
- The CLI names a project folder after the real path (symlinks resolved), under
  `$CLAUDE_CONFIG_DIR/projects` when that is set, else `$HOME/.claude/projects`
  (`transport.LocalProjectsDir`; verified on 2.1.352).
- Control requests `set_model` {model} (aliases resolved) and
  `set_permission_mode` {mode} change a running process; an unknown mode is
  rejected with the valid list (acceptEdits, auto, bypassPermissions, default,
  dontAsk, plan). A user message `/compact` compacts (system status
  compacting → compact_boundary → a result with no text). Verified on 2.1.352.
- `@path` in a user message is expanded (the file goes to the model as a
  Read result) only in the message's last content block, and only if it is
  text: `client.SendParts` puts images first and all text in one last block
  (verified on 2.1.352).
- `total_cost_usd` on a result is the running total of the process, not the
  turn; the result's `usage` is the turn's (verified on 2.1.352).
- After an interrupted turn the CLI exits 1 on stdin EOF (an idle one exits
  0); `Session.stop` does not report that as an error (verified on 2.1.352).
- On `--resume` the CLI keeps the system prompt recorded with the
  conversation's first request and ignores other `--system-prompt` /
  `--append-system-prompt` text until a compaction, unless
  `--system-prompt-snapshot off` is passed (CLI 2.1.257+). Of several
  `--append-system-prompt` flags only the last counts (verified on 2.1.354).
- A `UserPromptSubmit` hook also fires for a message folded into a running
  turn, before its echo; it does not fire for `/compact`. Its
  `additionalContext` over 10,000 characters is cut to a preview (verified on
  2.1.354).
- A message a `UserPromptSubmit` hook refuses is never echoed. The CLI writes
  one `system`/`informational` line with `prompt_submit_outcome`
  (`blocked_by_hook`, or `stopped_by_hook` for `continue: false`), then an
  empty result; in a running turn there is no such result, the turn goes on,
  and the line can come before the echo of an earlier message (verified on
  2.1.354).
- `AskUserQuestion` reaches the host as `can_use_tool` (with
  `requires_user_interaction: true`); answer with `updatedInput` = input +
  `answers` keyed by question text (verified on 2.1.318).
- A sub-agent (Agent tool) runs in the background by default: its turn's
  result comes while it works; its lines carry `parent_tool_use_id` and
  `agent_id`; `system` `task_started`/`task_progress`/`task_updated`/
  `task_notification` report it; when it ends the CLI takes a turn by itself
  (`system/init` → reply → result, no user message). A message sent between
  its end and that turn is folded into it. `can_use_tool` from it carries
  `agent_id`. A sub-agent's Bash is a task too (`parent_task_id`), reported
  only once done. `interrupt` kills running sub-agents (no own turn after);
  `stop_task {task_id}` kills one (an own turn follows); stdin EOF waits for
  them all (verified on 2.1.352).
- The `skills` allowlist filters skills out of the model's **context**, not the
  installed-skills list reported in `system/init`.
