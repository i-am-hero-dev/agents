# providers/claude

The Claude provider: drives the `claude` CLI as a subprocess.

| Package | What it does |
|---|---|
| `runner` | One-shot runs: `Run`, `RunJSON`, `RunStream` (+ `ProgressFunc`), retries, plugins, preflight. |
| `client` | Interactive multi-turn session and the control protocol (permissions, hooks, agents, skills). |
| `claudehost` | `client.Session` behind `agent.Session`, for `host`. |
| `claudecli` | Output types and parsers; `CheckInvariants` for stream sanity. |
| `sessions` | Read-only view of local Claude Code transcripts. |
| `clitest` | Fake `claude` binaries for your own tests. |

## Feature coverage vs the Python SDK (claude-agent-sdk)

| Capability | Status |
|---|---|
| `query` / JSON / stream + cost/session/token metadata | yes |
| Interactive multi-turn client | yes |
| In-process tools (untyped + typed generics) | yes |
| `can_use_tool` permission callbacks | yes |
| Hook callbacks (PreToolUse decisions, blocking) | yes |
| Inline subagents + skills allowlist | yes |
| Partial / token streaming + interrupt with ack | yes |
| resume / continue / permission-mode / add-dir / settings | yes |
| External MCP servers | yes |

Every row has an integration test that asserts the behavior against the real
binary. **Go-native extras:** typed tools with schema inference, a single static
binary with no runtime, and `context.Context` cancellation throughout.
