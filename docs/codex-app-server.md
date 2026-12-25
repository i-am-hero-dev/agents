# Headless Codex app-server lifecycle

Target CLI: `codex-cli 0.179.0`. Install and version-check the binary
before bringing up the service. Use its
[versioned protocol documentation](https://github.com/openai/codex/blob/rust-v0.179.0/codex-rs/app-server/README.md)
for RPC types and reconnect semantics.

## Service and ownership

Run `codex app-server --listen unix://PATH` as a foreground process
under a runner-managed service. Give it a dedicated service identity and
a persistent, private `CODEX_HOME`. Provision credentials for that
identity through deployment configuration. The app-server process and
its state directory belong to the service, so restarting the host
client leaves them available for reattachment. Use a private socket
directory and pass the allowed workspace as `cwd` when starting a
thread. Connect with WebSocket over Unix, initialize each connection,
and send the initialized notification before using thread RPCs.

The provider owns the Codex client subscription and the routing of
approval requests to the current host controller. Correlate the approval
with the daemon instance, thread, turn, and server request ID. Pass
through only an explicit decision supported by the request. If transport
delivery is uncertain, reconcile against the requests the daemon
replays and resolution events before accepting another decision.
An old approval cannot authorize execution after daemon loss.

## Thread lifecycle and continuity

Persist the thread ID after start. An empty thread can lack a rollout.
Once a turn has started, initialize a replacement connection and
`thread/resume` the saved ID. Use the returned thread and turn state and
the subsequent unfinished-item snapshots to reconcile live notifications.
Report the disconnected interval as a history gap because this replay is
best effort. A daemon restart can load stored history but requires
separate recovery for interrupted work.

Use `thread/unsubscribe` to release the client's subscription. Reserve
interruption for an explicit turn cancellation. A successful
unsubscribe acknowledges the subscription change. It gives no receipt
that an active turn was preserved or the thread was unloaded.

## MCP servers of one thread

`thread/start` takes config overrides, so a thread can have an MCP server
that is not in `CODEX_HOME` (`Config.MCPServers`). With 0.179.0 its headers
stay in the memory of the app-server: they were in no event, file of the
Codex home or command line, also after a `thread/resume`. A client that
reconnects does not send them again.

Before a call Codex asks with `mcpServer/elicitation/request`, which the
provider refuses, so the tool does not run. `Trusted` sets
`default_tools_approval_mode = "approve"` for that server.

## Real-binary observations

On macOS, 0.179.0 bound a Unix socket with an isolated Codex home and
no TUI. A WebSocket client initialized and created a thread. Before its
first turn, a new connection's `thread/resume` returned
`no rollout found`. After `turn/start` returned `inProgress`, a second
connection resumed the same thread and observed it as active. Both
subscriptions independently returned `unsubscribed` when released.
The probe used no live model credentials.

Acceptance still requires disconnecting the original client during
inference and during a pending approval, observing the resumed events
and approval, and verifying one decision advances the turn.
