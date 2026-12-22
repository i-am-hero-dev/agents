# Pi over its stdio RPC

Target CLI: `pi` **1.10.0** (npm `@earendil-works/pi-coding-agent`, Node
22.19 or later). Pi's own reference ships in that package: `docs/rpc.md`,
`rpc-commands.md`, `json.md`, `rpc-extension-ui.md`. This page records what
a provider needs from it, and where the binary behaves differently.

Unless a line says "not checked", it was observed on the real 1.10.0 binary
on macOS, with a scripted OpenAI-compatible model on 127.0.0.1 and a config
directory that held only that model. No real model was used.

## Process and framing

`pi --mode rpc` is one child process per session. Commands go in on stdin;
responses, events and dialogs come out on stdout; diagnostics go to stderr.

- One JSON object per line, split on LF only. U+2028 and U+2029 pass
  through inside strings.
- Pi writes nothing until it is asked. `get_state` is the readiness check:
  it answered 0.25 s after start with the session ID and file.
- Read stdout all the time; per Pi's docs an unread pipe stalls the agent
  (not checked).

| To end it | Result |
|---|---|
| Close stdin, idle | exit 0 |
| Close stdin during a reply or an open dialog | exit 0 at once; the reply is cut and saved as `aborted`, the tool does not run |
| SIGTERM | exit 143, also during a tool; the tool's child process is gone |
| SIGKILL | the tool's child process stays alive |

Pi's docs say that closing stdin waits for pending work. It did not wait
for a reply. Whoever holds stdin therefore keeps the turn alive.

## Commands and responses

A command may carry a string `id`; its response repeats it:

```json
{"id":"p1","type":"prompt","message":"hello"}
{"id":"p1","type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}
```

- Match by `id`. Events can come between a command and its response.
- A malformed line gets a response with `"command":"parse"` and no `id`.
  An unknown command gets `success: false` with its `id`.
- **IDs do not deduplicate.** The same prompt with the same `id` ran twice.
  Resending safely has to be solved on the client's side of the pipe.
- User messages in the event stream carry no command `id`.
- `success: true` for a prompt means accepted, not finished.

| Need | Command | Observed |
|---|---|---|
| Send | `prompt` with `streamingBehavior: "steer"` | `started` when idle, `queued` when running, so the caller need not know which. Without the field, a prompt during a run is refused |
| Steer | `steer` | delivered at the next turn boundary of the same run. Sent to an idle session it is only queued, until the next prompt |
| Images | `prompt.images` (base64) | reached the model |
| Interrupt | `abort` | the response comes after `agent_settled` with `aborted: true` |
| Model | `set_model` with `provider` and `modelId` | used from the next prompt; an unknown model is an error |
| Compact | `compact` | works; on a short session it fails with "Nothing to compact" |

A message queued by `steer` survives `abort`: Pi goes idle and delivers it
with the next prompt. Send `clear_queue` to drop it.

## Events of a turn

```
agent_start
  turn_start
    message_start / message_end                    system (first run), user
    message_start / message_update... / message_end   assistant
    tool_execution_start / _update / _end          matched by toolCallId
    message_start / message_end                    toolResult
  turn_end                                         repeats per model call
agent_end                                          willRetry
agent_settled                                      aborted
```

- **`agent_settled` ends the turn, not `agent_end`.** A provider error 500
  gave four `agent_end` events over 14 s of automatic retries, then one
  `agent_settled`.
- Failure is in the last assistant message: `stopReason` is `error` with
  `errorMessage` (`401: ...`), or `aborted`. `agent_settled` does not say it.
  A 401 is not retried.
- In `message_update`, a `text_delta` holds only the new text, but `text_end`
  repeats the whole block, and `message_end` has it once more. Take the text
  from one of them.
- `message_end` has the final message, with its model, token usage and cost.

## Approvals

**Pi has no approvals of its own.** Started plainly, it ran a shell command
without asking. There is no permission mode to set.

An extension can add them. Pi calls its `tool_call` handler before each
tool the model calls; the handler can open a dialog and block the call:

```ts
export default function (pi) {
  pi.on("tool_call", async (event, ctx) => {
    const ok = await ctx.ui.confirm("approve:" + event.toolCallId,
      JSON.stringify({ tool: event.toolName, input: event.input }));
    if (!ok) return { block: true, reason: "denied by the operator" };
  });
}
```

```json
{"type":"extension_ui_request","id":"<uuid>","method":"confirm","title":"approve:call_3","message":"{...}"}
{"type":"extension_ui_response","id":"<uuid>","confirmed":true}
```

- The tool did not run before the answer. Allowed, it ran. Denied, the
  model got the reason as an error result.
- Two parallel tool calls ask one after the other. Neither runs until both
  are answered.
- An answer gets no response record. One with an unknown or already used
  `id` is ignored without a word, so the client must track open dialogs.
- **`abort` does not close a dialog.** It got no response while the dialog
  was open, and ended at once when the dialog was answered. After an
  `abort` even `confirmed: true` did not run the tool. Send `abort`, then
  answer every open dialog with `cancelled: true`.
- It fails closed. A missing or broken extension file stops Pi at start
  (exit 1), and a handler that throws blocks the tool.
- The RPC `bash` command bypasses the handler. A provider must not expose
  it as if it were covered.

`confirm` answers only yes or no. An `input` dialog returns a string, so it
can carry a reason or a replaced tool input; the provider uses that
(`providers/pi/approve.ts`). Changing `event.input` in the handler changes
what the tool runs.

Other extensions can open dialogs too, so the provider has to recognise its
own, for example by the title prefix above.

## Resume

A session is a JSONL file under `--session-dir`. It is on disk from the
first prompt; before that, `get_state` names a file that does not exist.

| Start with | Observed |
|---|---|
| `--session-id ID` | opens that session, or creates it with this ID. The caller can choose the ID before the first start |
| `--session ID` | opens it; an unknown ID is exit 1 |
| `--session PATH` | opens it; **a missing file silently starts a new session with a new ID** |

- After a start that should resume, compare `sessionId` and `messageCount`
  from `get_state` with what is expected: `--session-id` also creates.
- Pi replays nothing on resume. The model gets the full history.
- `--append-system-prompt` given on resume reached the model.
- After SIGKILL during an open dialog the session was idle, the tool had
  not run and the dialog was not repeated. The model was told
  "No result provided" for that call.
- After SIGKILL during a reply, the partial reply is lost and the user
  message is kept. A torn last line in the file did not prevent opening it.
- **Nothing locks the file.** Two processes opened one session, and the
  second did not see what the first added. One owner at a time is up to
  the caller.

`--session-id` looks the session up in the current directory's sessions, so
the working directory has to stay the same (from `pi --help`, not checked).

## Behind the keeper

Pi was run under `transport.Keeper` from this repository. The client was
killed with SIGKILL while a dialog was open. Pi kept running, a new client
reattached and read the journal from the start, answered the same dialog
`id`, and the tool ran.

Pi cannot list its open dialogs, so they have to come from the journal. A
keeper run with the `pi` tracker lists them in its snapshot: it adds an
`extension_ui_request` for `select`, `confirm`, `input` and `editor`, and
removes it on an `extension_ui_response` with the same `id`. A dialog with a
`timeout` closes inside Pi without a record; the approval extension must not
set one.

## What providers/pi claims

| Capability | Claimed | Why |
|---|---|---|
| Resume, Release | yes | session file; the provider holds a lock, one owner at a time |
| Images | yes | `prompt.images`; the model must accept them too |
| FileRefs | no | RPC takes no `@file` arguments (from Pi's docs) |
| Steer | yes | same run, next turn boundary |
| SetModel, Compact | yes | |
| SetPermissionMode | no | Pi has no modes |
| Approvals | yes, unless turned off | through the extension above |
| Tasks | no | the protocol has no background tasks |
| Cost | yes | per message; computed from the prices in Pi's model list |
| Keep | yes | the agent always runs behind a keeper |
| DurableCommandIDs | no | possible through the keeper, not implemented |
| GoalAtLaunch | no | possible with `--append-system-prompt`, not implemented |
| GoalLive | no | no command changes the system prompt of a running session |

`go test -tags integration -run TestReal ./providers/pi` runs the provider's
scenarios and the host conformance suite on the installed `pi`, with a
scripted local model.

## Not checked

- A real model, and Linux.
- Pi inside a container.
- `select` and `editor` dialogs, and dialogs with a `timeout`.
- MCP servers. The approval handler should see their tools as well, but
  this was not tried.
