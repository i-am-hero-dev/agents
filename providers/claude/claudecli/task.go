package claudecli

import "encoding/json"

// TaskEvent is a system line about a background task of the session: a
// sub-agent started by the Agent tool, or a shell command the CLI moved to
// the background. Verified on CLI 2.1.352:
//
//   - A sub-agent runs in the background unless the Agent call says
//     run_in_background:false. The main turn then ends (result) while the
//     sub-agent works; its lines carry ParentToolUseID and AgentID.
//   - Lines: task_started, task_progress, task_updated (patch.status),
//     task_notification (status, summary, output_file).
//   - When a background sub-agent ends, the CLI starts a turn of the main
//     agent by itself (system/init, reply, result) with no user message.
//   - A sub-agent's Bash command is a task too (task_type local_bash,
//     ParentTaskID = the sub-agent); its task_started comes only when the
//     command is done, right before its task_notification.
type TaskEvent struct {
	// Kind is the line's subtype without "task_": started, progress,
	// updated or notification.
	Kind      string
	TaskID    string // the sub-agent's AgentID
	ToolUseID string // the tool call that started it (Agent, or Bash)
	// ParentTaskID is set on a task a sub-agent runs (its shell command):
	// the sub-agent's TaskID.
	ParentTaskID string
	// TaskType is e.g. "local_agent"; SubagentType the agent's type.
	TaskType     string
	SubagentType string
	Description  string
	Prompt       string // on started
	Background   bool   // on started
	Depth        int    // on started: 1 for a sub-agent of the main agent
	// Status: on updated the patch's status, on notification the outcome:
	// "completed", "killed", "stopped", "failed".
	Status       string
	Summary      string // on notification
	OutputFile   string // on notification
	LastToolName string // on progress
	TotalTokens  int    // on progress
	ToolUses     int    // on progress
	DurationMS   int64  // on progress
}

// Ended reports whether the task is over: a notification, or an update
// with a terminal status.
func (t *TaskEvent) Ended() bool {
	if t.Kind == "notification" {
		return true
	}
	switch t.Status {
	case "completed", "killed", "stopped", "failed", "error", "cancelled":
		return t.Kind == "updated"
	}
	return false
}

// Task returns the TaskEvent of a system task_* line, else nil.
func (e *StreamEvent) Task() *TaskEvent {
	if e.Type != "system" {
		return nil
	}
	var kind string
	switch e.Subtype {
	case "task_started":
		kind = "started"
	case "task_progress":
		kind = "progress"
	case "task_updated":
		kind = "updated"
	case "task_notification":
		kind = "notification"
	default:
		return nil
	}
	var w struct {
		TaskID       string `json:"task_id"`
		ToolUseID    string `json:"tool_use_id"`
		ParentTaskID string `json:"parent_task_id"`
		TaskType     string `json:"task_type"`
		SubagentType string `json:"subagent_type"`
		Description  string `json:"description"`
		Prompt       string `json:"prompt"`
		Background   bool   `json:"is_backgrounded"`
		Depth        int    `json:"spawn_depth"`
		Status       string `json:"status"`
		Patch        struct {
			Status string `json:"status"`
		} `json:"patch"`
		Summary      string `json:"summary"`
		OutputFile   string `json:"output_file"`
		LastToolName string `json:"last_tool_name"`
		Usage        struct {
			TotalTokens int   `json:"total_tokens"`
			ToolUses    int   `json:"tool_uses"`
			DurationMS  int64 `json:"duration_ms"`
		} `json:"usage"`
	}
	if json.Unmarshal(e.Raw, &w) != nil || w.TaskID == "" {
		return nil
	}
	t := &TaskEvent{Kind: kind, TaskID: w.TaskID, ToolUseID: w.ToolUseID, ParentTaskID: w.ParentTaskID, TaskType: w.TaskType,
		SubagentType: w.SubagentType, Description: w.Description, Prompt: w.Prompt,
		Background: w.Background, Depth: w.Depth, Status: w.Status, Summary: w.Summary,
		OutputFile: w.OutputFile, LastToolName: w.LastToolName,
		TotalTokens: w.Usage.TotalTokens, ToolUses: w.Usage.ToolUses, DurationMS: w.Usage.DurationMS}
	if t.Status == "" {
		t.Status = w.Patch.Status
	}
	return t
}
