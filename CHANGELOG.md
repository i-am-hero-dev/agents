# Changelog

All notable changes to this project are documented here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.0.16] - 2026-12-31

### Added
- `EventLog.Keep` gives every event to a hook before anybody can read it, so a caller can write it somewhere durable. `EventLog.KeepTime` is how long the log has spent keeping. The hook gets a context that ends with its patience (a minute by default and at most), which also covers the seq reservation. When it fails or does not return in that time the log shows nothing more and `Err` wraps `ErrNotKept`. Without a hook nothing changes.
- Codex: `Config.Keep` and `Config.KeepPatience`. A session whose events cannot be kept interrupts its turn and ends. While the hook holds up the daemon's output at most the message being read is taken from it, calls keep their connection, and a message whose turn ended meanwhile starts a new one.
- Codex: Stop and Close send no `thread/unsubscribe` when the session has no subscription, such as after an attach that was refused after its caller gave up.

## [0.0.15] - 2026-12-28

### Added
- Keeper: `Unattended` (`transport.Keeper`, `keeper.Config`, flag `-unattended`) ends the agent once no host was attached for that long. Without it, which stays the default, the agent of a host that never comes back runs on.

## [0.0.14] - 2026-12-27

### Fixed
- Claude: `Detach` no longer answers a permission request or hook that is still open. Before, the agent could get the error "session ended while the callback ran" in the moment before the connection closed; the request was then gone, and the next host could not show it.

## [0.0.13] - 2026-12-25

### Added
- Codex: `Config.MCPServers` gives one new thread its own HTTP MCP servers, with headers such as a bearer token. They are sent over the app-server socket only, so a token is in no config file, command line, event or saved rollout. `Trusted` runs a server's tools without an approval.

## [0.0.12] - 2026-12-25

### Added
- Keeper stdin write and EOF timeouts can be configured per process, including on reattachment. Claude clients can set the interrupt, exit and termination grace periods independently. Existing defaults are unchanged.

## [0.0.11] - 2026-12-23

### Fixed
- Claude and Pi sessions: the session lock is free as soon as it is dropped. Before, a program that the same process was starting at that moment could keep it a little longer, and the next start of the session failed as held elsewhere.
- Claude: `TakeOver` of a session that another process holds returns an error that matches `agent.ErrHeld`. A host that restarts then no longer treats the agent as gone.

## [0.0.10] - 2026-12-23

### Changed
- v0.0.1 to v0.0.9 are retracted: `go get` no longer picks them and warns where one is in use. The API is the same as in v0.0.9, so upgrading needs no code change.

## [0.0.9] - 2026-12-22

### Added
- `providers/pi`: the Pi coding agent (1.10.0) as an `agent.Session`, over its stdio RPC and always behind a keeper. Tools ask for approval through a small extension the provider loads; `docs/pi-rpc.md` has the protocol and what is not supported.
- Keeper: the `pi` tracker, which lists the extension dialogs that wait for an answer.

### Fixed
- Keeper: a command whose id is used again while an earlier call with that id is cancelled no longer loses its reply.
- Keeper: a reply that arrives just before the connection closes, or before the context of the caller ends, is no longer dropped at random and reported as `ErrUncertain`.

## [0.0.8] - 2026-12-22

### Fixed
- Claude: a message refused by a `UserPromptSubmit` hook no longer leaves the session busy and the next `Query` waiting until its context ends. If a hook refuses the prompt of the `Query` itself, `Query` returns a `*claudecli.RefusedError` with the hook's reason.

### Changed
- Release binaries of `cag` are built for macOS and Linux only. The Windows build failed, because the keeper needs Unix process groups and signals, and that stopped the whole v0.0.7 release from publishing binaries.

## [0.0.7] - 2026-12-22

### Added
- A session can have a goal: `Host.SetGoal` stores a numbered version and starts no agent and no turn. `Spec.Goal` and the new `goal` event tell which version the agent has and whether it came by the system prompt or as live guidance. Providers opt in with the optional `agent.Goals` interface and the capabilities `GoalAtLaunch` and `GoalLive`; for others `Host.SetGoal` returns `ErrUnsupported`. Codex sessions take no goal. A goal counts as applied once the agent has it, not when it is sent.
- Claude sessions support both. A launch or resume adds the goal to the configured system prompt; it needs claude 2.1.257 or later, because it passes `--system-prompt-snapshot off` (without it a resumed conversation keeps its first system prompt). A running agent gets a new goal with the next message that begins a turn, and again with the one after it if that message was blocked, interrupted or ended in an API error before the agent answered. In an `Opener`, pass `Spec.Goal` on as `client.SessionConfig.Goal`.

### Changed
- `claudehost` sessions register a `UserPromptSubmit` hook, which delivers the goal.

## [0.0.6] - 2026-12-21

### Added
- Set `PinUpstream` on a trusted `gateway.Route` or `transport.GatewayRoute` to resolve its upstream once at gateway startup. The route dials the first IP directly and keeps the hostname for TLS. This permits a private endpoint under `PublicOnly`. CONNECT and other routes retain their existing checks. Rebuild the gateway image to use this option.

## [0.0.5] - 2026-12-21

### Added
- The Codex provider supports headless app-server sessions.
- Use `Host.Attach` to persist a keeper ID before the first send. `SendCommand`, `InterruptCommand` and `CommandOutcome` support deduplication and receipt lookup across host restarts for the same keeper.

### Fixed
- Retry preserves an accepted recovery self-check when startup reports a failure.

## [0.0.4] - 2026-12-20

### Added
- A keeper can run Claude in a DockerSandbox using the Docker CLI. A new host can reattach and replay events after a crash. Shutdown preserves the agent, gateway and network. Stop and Remove clean them up.
- Engine.KeptContainers and Engine.RemoveKeptSandbox find and clean up orphaned containers by session ID.

### Changed
- Kept sessions reject mounts that expose the keeper directory. AppleSandbox reports keeping a session as unsupported.
- When no agent is attached and another holder owns the session lock, Stop and Remove now return an error instead of nil.

## [0.0.3] - 2026-12-20

### Added
- A keeper can keep a Claude agent running across host restarts. The host can reattach and replay journaled events. A service manager can launch the keeper.
- The host detects stalled turns and supports recovery after a lost turn. Kept sessions require explicit `Host.Retry` to resume a lost turn. Other sessions can resume automatically with a self-check.

### Fixed
- Provider conformance tests now check malformed input even when the provider lacks image support.

## [0.0.2] - 2026-12-19

First public release.

### Added
- `agent`: the provider-neutral core: `Session`, `Event`, `EventLog` (numbered, replayable), `Part`, `Approvals`, `Capabilities`.
- `host`: many long-lived sessions in one process: registry and resume across restarts, replay from a seq, approvals by id, model/mode changes, sub-agent tasks, spend caps, idle eviction, worktrees. `host/hosttest`: a fake session and the conformance suite every provider passes.
- `providers/claude`: the Claude Code provider: `runner` (one-shot), `client` (interactive sessions and the control protocol), `claudehost`, `claudecli`, `sessions`, `clitest`.
- `flow/graph` (execution graphs, durable runs), `flow/fleet` (worker pool over worktrees), `eval`, `recording`.
- `transport` (local, docker, ssh, Docker/Apple/sbx sandboxes), `gateway`, `tools`, `permissions`, `budget`, `mcp`, `workspace`, `signal`.
- `cmd/cag`, `cmd/cag-gateway`; `otel/` and `temporal/` as their own modules.

### Removed
- v0.0.1 is retracted: it was tagged before the history was squashed. Use v0.0.2.

### Upgrading from earlier pseudo-versions of this module
- Import paths: `claudecli`, `client`, `runner`, `sessions`, `clitest` → `providers/claude/<same>`; `host/claudehost` → `providers/claude/claudehost`; `graph`, `fleet` → `flow/<same>`. Removed: `graphweb`, `cag web`, `runserver`, `cmd/cag-runserver`, `transport.Remote`.
- Session types moved from `host` to `agent`; `host` keeps deprecated aliases (same types and error values). Errors of the moved types read `agent:` instead of `host:`.
- **`agent.Session` gained `Capabilities()`**: an implementation outside this module must add it, and return an error wrapping `agent.ErrUnsupported` for what it does not claim (`host/hosttest.Run` checks this).
- `transport.DefaultGatewayImage` is now `agents/gateway:dev`; set `GatewayImage` to keep an image built under another name.

[Unreleased]: https://github.com/i-am-hero-dev/agents/compare/v0.0.10...HEAD
[0.0.10]: https://github.com/i-am-hero-dev/agents/compare/v0.0.9...v0.0.10
[0.0.9]: https://github.com/i-am-hero-dev/agents/compare/v0.0.8...v0.0.9
[0.0.8]: https://github.com/i-am-hero-dev/agents/compare/v0.0.7...v0.0.8
[0.0.7]: https://github.com/i-am-hero-dev/agents/compare/v0.0.6...v0.0.7
[0.0.6]: https://github.com/i-am-hero-dev/agents/compare/v0.0.5...v0.0.6
[0.0.5]: https://github.com/i-am-hero-dev/agents/compare/v0.0.4...v0.0.5
[0.0.4]: https://github.com/i-am-hero-dev/agents/compare/v0.0.3...v0.0.4
[0.0.3]: https://github.com/i-am-hero-dev/agents/compare/v0.0.2...v0.0.3
[0.0.2]: https://github.com/i-am-hero-dev/agents/releases/tag/v0.0.2
