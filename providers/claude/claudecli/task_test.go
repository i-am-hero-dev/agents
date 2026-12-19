package claudecli

import "testing"

// Lines as CLI 2.1.352 wrote them (shortened).
const (
	taskStarted  = `{"type":"system","subtype":"task_started","task_id":"a4f8","run_id":"r1","tool_use_id":"toolu_1","description":"probe","subagent_type":"general-purpose","is_backgrounded":true,"spawn_depth":1,"task_type":"local_agent","prompt":"SUBTASK"}`
	taskProgress = `{"type":"system","subtype":"task_progress","task_id":"a4f8","tool_use_id":"toolu_1","description":"Running write sub","usage":{"total_tokens":16,"tool_uses":1,"duration_ms":13},"last_tool_name":"Bash"}`
	taskUpdated  = `{"type":"system","subtype":"task_updated","task_id":"a4f8","patch":{"status":"killed","end_time":1}}`
	taskNotified = `{"type":"system","subtype":"task_notification","task_id":"a4f8","tool_use_id":"toolu_1","status":"completed","output_file":"/tmp/x.output","summary":"SUB DONE"}`
	bashNotified = `{"type":"system","subtype":"task_notification","task_id":"b1","owned_by_subagent":true,"parent_task_id":"a4f8","tool_use_id":"toolu_2","status":"completed","summary":"work"}`
	subLine      = `{"type":"assistant","message":{"content":[{"text":"SUB DONE","type":"text"}]},"parent_tool_use_id":"toolu_1","agent_id":"a4f8"}`
)

func TestTaskEvent(t *testing.T) {
	st := ParseStreamLine([]byte(taskStarted)).Task()
	if st == nil || st.Kind != "started" || st.TaskID != "a4f8" || st.ToolUseID != "toolu_1" || !st.Background || st.Depth != 1 ||
		st.SubagentType != "general-purpose" || st.TaskType != "local_agent" || st.Prompt != "SUBTASK" || st.Ended() {
		t.Fatalf("started = %+v", st)
	}
	pr := ParseStreamLine([]byte(taskProgress)).Task()
	if pr.Kind != "progress" || pr.TotalTokens != 16 || pr.ToolUses != 1 || pr.DurationMS != 13 || pr.LastToolName != "Bash" || pr.Ended() {
		t.Fatalf("progress = %+v", pr)
	}
	up := ParseStreamLine([]byte(taskUpdated)).Task()
	if up.Kind != "updated" || up.Status != "killed" || !up.Ended() {
		t.Fatalf("updated = %+v", up)
	}
	if run := (&TaskEvent{Kind: "updated", Status: "running"}); run.Ended() {
		t.Fatal("running counts as ended")
	}
	no := ParseStreamLine([]byte(taskNotified)).Task()
	if no.Kind != "notification" || no.Status != "completed" || no.Summary != "SUB DONE" || no.OutputFile != "/tmp/x.output" || !no.Ended() {
		t.Fatalf("notification = %+v", no)
	}
	if b := ParseStreamLine([]byte(bashNotified)).Task(); b.ParentTaskID != "a4f8" || !b.Ended() {
		t.Fatalf("sub-agent's command = %+v", b)
	}
	for _, l := range []string{subLine, `{"type":"system","subtype":"init"}`, `{"type":"system","subtype":"task_started"}`, `{"type":"system","subtype":"task_started","task_id":5}`} {
		if ParseStreamLine([]byte(l)).Task() != nil {
			t.Fatalf("not a task: %s", l)
		}
	}
	sub := ParseStreamLine([]byte(subLine))
	if sub.AgentID != "a4f8" || !sub.IsSubagent() {
		t.Fatalf("sub-agent line: %+v", sub)
	}
}

func FuzzTaskEvent(f *testing.F) {
	for _, s := range []string{taskStarted, taskProgress, taskUpdated, taskNotified, subLine, `{"type":"system","subtype":"task_updated","task_id":"x","patch":null}`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, line []byte) {
		ev := ParseStreamLine(line)
		if ev == nil {
			return
		}
		task := ev.Task()
		if task == nil {
			return
		}
		if task.TaskID == "" || ev.Type != "system" {
			t.Fatalf("task from %q: %+v", line, task)
		}
		_ = task.Ended()
	})
}
