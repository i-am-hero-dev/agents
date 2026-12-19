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

## Real-binary observations

On macOS, 0.179.0 bound a Unix socket with an isolated Codex home and
no TUI. A WebSocket client initialized and created a thread. Before its
first turn, a new connection's `thread/resume` returned
`no rollout found`. After `turn/start` returned `inProgress`, a second
connection resumed the same thread and observed it as active. Both
subscriptions independently returned `unsubscribed` when released.
The probe used no live model credentials.

The Go provider exposes `Daemon` for the supervisor and `Open` for
each host client. Persist `Session.ThreadID()` alongside the host session
identity. On host replacement, restore it in `Config.ThreadID` and call
`Attach`. A missing rollout surfaces as `ErrNoRollout` without replacing
the thread ID. `Detach` ends the client connection, while `Stop`
interrupts any active turn and unsubscribes. The service supervisor
keeps the daemon running independently. Give one host controller
authority over a thread at a time.

Run the real-binary scenarios with:

```sh
go test -race -tags integration ./providers/codex ./host/hosttest
```

Both reconnect tests kill the first host process. One holds the model
response until the replacement host observes a busy turn and the gap.
The other waits for a command approval to be replayed, then checks
that a duplicate answer is rejected and the command's marker is written
once. The tests use a temporary Codex home and a local fake Responses
API, with no live model credentials.
