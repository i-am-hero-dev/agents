# flow

Orchestration on top of agent runs. The core packages never import it.

- `flow/graph`: typed execution graphs (below).
- `flow/fleet`: a worker pool over git worktrees with a dependency DAG and a
  spend cap (see the main README, "Fleet and worktrees").
- `temporal/` (its own module): graphs as Temporal workflows.

# flow/graph: execution graphs

`graph` composes runs and plain Go steps into any flow. Below: plan, code, review,
with a review/fix loop that exits when the reviewer approves or gives up after
three rounds. Full version: [`examples/pipeline`](../examples/pipeline).

```go
g := graph.New[State]("coding")
g.AddNode("plan", graph.Agent(planner, buildPlan, savePlan))
g.AddNode("code", graph.Agent(coder, buildCode, nil))
g.AddNode("review", graph.Agent(reviewer, buildReview, saveReview))
g.AddNode("fix", graph.Agent(coder, buildFix, countRound))
g.AddNode("docs", graph.Agent(writer, buildDocs, saveDocs))
g.AddEdge(graph.Start, "plan").AddEdge("plan", "code").AddEdge("code", "review").
    AddEdge("fix", "review").AddEdge("docs", graph.End)
g.AddConditionalEdge("review", func(s *State) string {
    switch {
    case s.Approved:
        return "docs"
    case s.Rounds >= 3:
        return graph.End
    }
    return "fix"
}, "docs", "fix", graph.End)

run, err := g.Compile(graph.WithMaxSteps(20)) // validates every edge up front
st, report, err := run.Run(ctx, State{Task: task})
```

`Compile` validates the graph (`ErrInvalidGraph`) and `MaxSteps` guards loops.
`report` holds per-node duration, cost and errors; `run.Mermaid()` draws the graph.
`WithClone` is required when the state holds reference types.

## Parallel fan-out and groups

`AddParallel` runs branches on copies of the state and merges them. `Group` labels
a set of nodes as a stage, which `Mermaid()` draws as a subgraph (and an
observer sees in `Topology()`):

```go
g.AddParallel("checks", []string{"lint", "unit", "vuln"}, mergeChecks)
g.Group("verify", "lint", "unit", "vuln", "checks")
g.GroupWith("ship", graph.GroupOpts{Label: "Ship it", Collapsed: true}, "docs", "publish")
```

## A router in front of workflows: subgraphs

Build each workflow as its own `Graph[S]` and embed it with `AddSubgraph`. The
name is used like a node name in edges: an edge to it enters the workflow, and
the route out of it is taken where the workflow reaches `End`. A classifier
node picks one with a conditional edge:

```go
coding := graph.New[Task]("Coding").AddNode("plan", plan).AddNode("impl", impl).
	AddEdge(graph.Start, "plan").AddEdge("plan", "impl").AddEdge("impl", graph.End)

g := graph.New[Task]("support").
	AddAgentNode("classify", classify). // sets s.Kind, s.Confidence
	AddSubgraph("coding", coding).
	AddSubgraph("research", research).
	AddNode("answer", answer).
	AddEdge(graph.Start, "classify").
	AddConditionalEdge("classify", func(s *Task) string { return s.Kind }, "coding", "research", "answer").
	AddEdge("coding", graph.End).AddEdge("research", graph.End).AddEdge("answer", graph.End)
```

`Compile` copies the workflow's nodes in as `coding/plan`, `coding/impl` and puts
them in a group named `coding`, labelled with the workflow's graph name. Durable runs checkpoint, pause and `Recover`
inside it like anywhere else, and a workflow can be embedded more than once or
inside another one (inner groups fold into the outer box). Each workflow shares
the parent's state type.

## Interrupt, resume and human review

A node can stop the graph to ask a question. `Run` returns `*graph.Interrupted[S]`
with a JSON-serializable checkpoint, and `Resume` continues from it:

```go
// in a node:
return graph.Interrupt("which output format?")

// in the caller:
var it *graph.Interrupted[State]
if errors.As(err, &it) {
    st, report, err = run.Resume(ctx, it.Checkpoint, "markdown") // graph.Answer(ctx) in the node
}
```

`graph.InterruptChoice(question, "coding", "research", "answer")` asks the same way
but names the answers it accepts: `Interrupted.Options` lists them, a durable log
keeps them for `Recover`, and a UI can offer a button per option instead of yes/no.
The answer is still a string, so the node checks it as before.

`graph.InterruptReview(question, items)` pauses on a list of items (files, images)
for a human to approve or comment on; the node reads the verdict with
`graph.ReviewAnswer(ctx)`. A node can also publish files it produced with
`graph.EmitArtifact(ctx, graph.Artifact{Name: "p03", Path: abs, Caption: "panel 3"})`;
observers get them (`ArtifactObserver`).

## Durable runs: crash, recover, fork

Give the graph a checkpoint store and every node commit is appended to a log
before the run moves on. State must survive a JSON round trip.

```go
store, _ := graph.FileStore("./checkpoints") // or graph.MemStore(), or your own (examples/pgstore)
run, _ := g.Compile(graph.WithCheckpointStore(store))

st, report, err := run.Run(ctx, State{Task: task}) // report.RunID names the run
```

After a crash, **recover** by run ID, in a fresh process. The run restarts at the
node that was in flight. If that node was an agent, its CLI session is resumed with
`--resume` and a "continue where you left off" prompt (`graph.WithRecoverPrompt`
sets your own), so tokens already spent are not wasted:

```go
st, report, err := run.Recover(ctx, runID)
```

A node that was in flight runs again from its top, so nodes with side effects must
be idempotent. `graph.IdempotencyKey(ctx)` is the same on the first attempt and on
the re-run, and different on each loop iteration; pass it to the external system:

```go
func charge(ctx context.Context, s *State) error {
    return payments.Charge(ctx, s.Amount, graph.IdempotencyKey(ctx))
}
```

**Fork** copies a run's history up to a commit, optionally edits the state, and
continues under a new run ID. That is rollback and what-if in one call, and the
original run is never rewritten (find the `Seq` with `cag runs <dir> <runID>`):

```go
st, report, err := run.Fork(ctx, "run-1", 12, "run-1-retry", func(s *State) { s.Rounds = 0 })
```

Recover and Fork refuse a graph that changed since the run started
(`graph.ErrTopologyChanged`) unless you compile with `graph.AllowTopologyChange()`.
A parallel node commits as a whole, so a crash inside a fan-out re-runs every
branch. `cag runs <dir>` lists runs as running, crashed, paused or done.

**Pause** a run from outside, between two nodes, to debug it. The node that is
running finishes and commits, then the run stops with `graph.ErrPaused` and a
`pause` record instead of failing. Fix the code, rebuild, and `Recover` continues
the same run with the new binary. The nodes before the pause do not run again,
and the node after it runs with the fix (a change to the graph's shape still
needs `AllowTopologyChange`):

```go
run, _ := g.Compile(graph.WithCheckpointStore(store),
    graph.WithPauseSignal(graph.FilePause{Dir: "./checkpoints"}))
// elsewhere: `cag pause ./checkpoints <runID>`, or graph.FilePause{...}.Request(runID)
_, _, err := run.Run(ctx, State{Task: task})
if errors.Is(err, graph.ErrPaused) {
    // inspect `cag runs ./checkpoints <runID>`, fix, rebuild, then: run.Recover(ctx, runID)
}
```

`graph.FilePause` works across processes on one machine; `graph.MemPause` is
the in-process one (a UI handler or a supervisor goroutine calls
`Request(runID)`). `graph.PauseSignal` is a two-method interface, so a pause can
also come from a database or a queue.
Examples: [`examples/pizza`](../examples/pizza) with `-store DIR` and
`-recover last`, and [`examples/pgstore`](../examples/pgstore), a Postgres
`CheckpointStore` over `database/sql`.

## Observers

`graph.WithObserver(obs)` takes a two-method `Observer`. It is probed with type
assertions for optional interfaces, so implement any subset: `RunObserver`,
`EdgeObserver`, `StateObserver` (state before/after each node), `ResumeObserver`,
`Gate` (block before a node: breakpoints), `AgentObserver`, `AgentInputObserver`
and `ArtifactObserver`. `StepInfo` carries `RunID` and `Attempt`, and
`run.Topology()` exposes the static graph for visualisers.

## Durable runs on Temporal

`temporal/` is a separate module (`go get github.com/i-am-hero-dev/agents/temporal`),
so the core takes no Temporal dependency. Each node runs as a Temporal activity and
the control loop is a workflow. A worker crash re-runs only the node in flight, and
an agent node continues its Claude session (`--resume`) instead of starting over.
Interrupts are the `answer` signal plus a `pending` query.

```go
r, _ := g.Compile()
w := worker.New(c, temporal.TaskQueue(r), worker.Options{})
temporal.Register(w, r, temporal.WithHeartbeat(30*time.Second, 10*time.Second))

run, _ := temporal.Start(ctx, c, r, State{}, temporal.StartOptions{ID: "job-1"})
final, res, err := temporal.Wait[State](ctx, run)
// graph.Interrupt pauses the workflow; temporal.Answer(ctx, c, "job-1", "yes") resumes it.
```

State must be JSON-serializable. `graph.IdempotencyKey` is `workflowID:node:step`.
Verified by integration tests against `temporal server start-dev`, including a
worker SIGKILLed mid-activity. Limits: no continue-as-new yet, and the cost of a
failed attempt is not in the report. The engine hook is `Runnable.Step`, which
executes one node and its route so an external engine can own the loop.
