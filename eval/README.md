# eval: agent evals

`eval` scores agents the way you would test any other code:

```go
eval.RunT(t, set, eval.RunnerAgent(r, build), eval.Criteria{
    TrajectoryThreshold: eval.Threshold(1.0),   // expected tools: Exact / InOrder / AnyOrder
    ResponseMatch:       eval.Threshold(0.3),   // ROUGE-L against the reference
    Judge:               eval.ClaudeJudge(judgeRunner, eval.JudgeSamples(3)), // median of 3
    MaxCostUSD:          0.50,
})
```

- **Trajectory:** `Exact`, `InOrder`, `AnyOrder`, `IgnoreArgs`, `ArgsSubset`.
- **Response:** ROUGE-1 and ROUGE-L, `Contains` and regex checks.
- **Judge:** `ClaudeJudge` with `JudgeSamples(n)` for a median over n runs, and
  **rubrics** (`Case.Rubrics`), each graded yes/no with a per-rubric breakdown.
- **Flaky agents:** `WithRepeats(n)` with `PassRate(f)` / `Criteria.MinPassRate`
  for pass-rate verdicts (`4/5` in the report), and `PassAtK`.
- **User simulation:** `UserSim`, `ScriptedUser`, `LLMUser`, `Conversation`, and
  `Session` / `ClientSession` for multi-turn evals.
- **Budgets and metrics:** cost, tool calls, duration; tokens, inferences, model
  vs tool time. JSON eval sets, `RunT` for `go test`.
- **Goldens:** `CaseFromRecording` turns a real run into a case, and
  `FromRecordingDir` evaluates a whole graph run, one recording per node.
