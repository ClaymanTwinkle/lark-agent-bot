package claudecode

import (
	"context"
	"reflect"
	"testing"

	"github.com/ClaymanTwinkle/lark-agent-bot/core"
)

func TestHandleSystem_BackgroundTasksChangedTracksRunningTasks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs := &claudeSession{events: make(chan core.Event, 8), ctx: ctx}
	cs.recoverUsageOnce.Do(func() {}) // no transcript to recover in this test

	// Captured from Claude Code 2.1.286: a background shell and a background
	// subagent running at once.
	cs.handleSystem(apiRetryLine(t, `{"type":"system","subtype":"background_tasks_changed","tasks":[{"task_id":"bi72jvolr","task_type":"local_bash","description":"Background sleep and echo"},{"task_id":"aa572e2107103e1b1","task_type":"local_agent","description":"Run sleep 20 then report pong"}],"uuid":"u1","session_id":"sid"}`))

	want := []core.BackgroundTask{
		{ID: "bi72jvolr", Type: "local_bash", Description: "Background sleep and echo"},
		{ID: "aa572e2107103e1b1", Type: "local_agent", Description: "Run sleep 20 then report pong"},
	}
	if got := cs.BackgroundTasks(); !reflect.DeepEqual(got, want) {
		t.Fatalf("BackgroundTasks() = %+v, want %+v", got, want)
	}
	// The content-less event still goes out: it wakes the engine to look
	// at the new list.
	if ev := <-cs.events; ev.Type != core.EventText || ev.Content != "" || ev.SessionID != "sid" {
		t.Fatalf("event = %+v, want the content-less session event", ev)
	}

	cs.handleSystem(apiRetryLine(t, `{"type":"system","subtype":"background_tasks_changed","tasks":[],"uuid":"u2","session_id":"sid"}`))
	if got := cs.BackgroundTasks(); got != nil {
		t.Fatalf("BackgroundTasks() after the last task finished = %+v, want none", got)
	}
}

func TestHandleSystem_OtherSystemMessagesKeepBackgroundTasks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs := &claudeSession{events: make(chan core.Event, 8), ctx: ctx}
	cs.recoverUsageOnce.Do(func() {})

	cs.handleSystem(apiRetryLine(t, `{"type":"system","subtype":"background_tasks_changed","tasks":[{"task_id":"t1","task_type":"local_agent","description":"survey"}],"session_id":"sid"}`))
	// task_started for a shell a subagent runs itself; not a main-session task.
	cs.handleSystem(apiRetryLine(t, `{"type":"system","subtype":"task_started","task_id":"bsacvjii5","owned_by_subagent":true,"is_backgrounded":false,"task_type":"local_bash","session_id":"sid"}`))

	if got := cs.BackgroundTasks(); len(got) != 1 || got[0].ID != "t1" {
		t.Fatalf("BackgroundTasks() = %+v, want only t1", got)
	}
}

func TestFinishReadLoop_ClearsBackgroundTasks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs := &claudeSession{events: make(chan core.Event, 8), ctx: ctx, done: make(chan struct{})}
	cs.setBackgroundTasks([]core.BackgroundTask{{ID: "t1"}})

	waitErr := make(chan error, 1)
	waitErr <- nil
	cs.finishReadLoop(waitErr, nil)

	if got := cs.BackgroundTasks(); got != nil {
		t.Fatalf("BackgroundTasks() after the process exited = %+v, want none", got)
	}
}

// Regression test for subagent events leaking into the main session stream:
// Claude Code emits assistant/user lines for running subagents (including
// background subagents after the main turn ended) tagged with parent_tool_use_id.
// Emitting them onto cs.events caused the unsolicited reader to mistake a
// background subagent's tool call for a main-session turn, locking the session
// and making /stop time out because no main turn was running to emit a result.
func TestSubagentEventsIgnored(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs := &claudeSession{events: make(chan core.Event, 16), ctx: ctx}
	cs.alive.Store(true)
	cs.recoverUsageOnce.Do(func() {})
	cs.activeModel.Store("claude-opus-main")
	cs.lastUsage = &core.ContextUsage{UsedTokens: 150000, TotalTokens: 150000, ContextWindow: 200000}
	cs.usageSource = "event"

	// Subagent assistant (thinking, tool_use, text, and smaller subagent usage).
	cs.handleReadLoopLine(`{"type":"assistant","parent_tool_use_id":"toolu_agent_1","message":{"model":"claude-haiku-sub","usage":{"input_tokens":100,"cache_read_input_tokens":500,"cache_creation_input_tokens":0,"output_tokens":10},"content":[{"type":"thinking","thinking":"sub thought"},{"type":"tool_use","id":"toolu_sub_read","name":"Read","input":{"file_path":"a.go"}},{"type":"text","text":"subagent text"}]}}`)
	// Subagent user (tool_result and Stop hook feedback).
	cs.handleReadLoopLine(`{"type":"user","parent_tool_use_id":"toolu_agent_1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_sub_read","is_error":false,"content":"file body"},{"type":"text","text":"Stop hook feedback: sub"}]}}`)
	// Subagent api_retry / system model update.
	cs.handleReadLoopLine(`{"type":"system","subtype":"api_retry","parent_tool_use_id":"toolu_agent_1","model":"claude-haiku-sub","attempt":1,"max_retries":3,"retry_delay_ms":1000,"error":"rate_limit"}`)
	// Subagent result (defensive: subagents normally don't emit top-level results).
	cs.handleReadLoopLine(`{"type":"result","parent_tool_use_id":"toolu_agent_1","subtype":"success","result":"sub done"}`)

	select {
	case ev := <-cs.events:
		t.Fatalf("subagent stream line emitted main-session event: %+v", ev)
	default:
	}

	if got := cs.GetContextUsage(); got == nil || got.UsedTokens != 150000 {
		t.Fatalf("main context usage overwritten by subagent: got %+v, want UsedTokens=150000", got)
	}
	if got := cs.GetModel(); got != "claude-opus-main" {
		t.Fatalf("main activeModel overwritten by subagent: got %q, want claude-opus-main", got)
	}

	// Main-session events (parent_tool_use_id null or omitted) must still pass through.
	cs.handleReadLoopLine(`{"type":"assistant","parent_tool_use_id":null,"message":{"content":[{"type":"text","text":"main reply"}]}}`)
	select {
	case ev := <-cs.events:
		if ev.Type != core.EventText || ev.Content != "main reply" {
			t.Fatalf("main event = %+v, want EventText(\"main reply\")", ev)
		}
	default:
		t.Fatal("main-session assistant event with parent_tool_use_id=null was dropped")
	}
}

// A subagent backgrounds a shell and ends its run while the shell still
// goes; the list keeps the shell, tied to the subagent by parent_task_id,
// and a run of the subagent woken again has a new run_id. Captured from
// Claude Code 2.1.339.
func TestHandleSystem_BackgroundTasksCarryRunAndParent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs := &claudeSession{events: make(chan core.Event, 8), ctx: ctx}
	cs.recoverUsageOnce.Do(func() {})

	cs.handleSystem(apiRetryLine(t, `{"type":"system","subtype":"background_tasks_changed","tasks":[{"task_id":"a2fcbcc1ac8e5db31","run_id":"0mxunfm10-06749fa0","task_type":"local_agent","subagent_type":"general-purpose","description":"Run background sleep command","start_time":1797698772036,"accepts_messages":true},{"task_id":"bjrz6ftok","run_id":"0mxunfnme-7f661a33","task_type":"local_bash","description":"Sleep 30s then echo","start_time":1797698774102,"parent_task_id":"a2fcbcc1ac8e5db31"}],"session_id":"sid"}`))

	want := []core.BackgroundTask{
		{ID: "a2fcbcc1ac8e5db31", Type: "local_agent", Description: "Run background sleep command", RunID: "0mxunfm10-06749fa0"},
		{ID: "bjrz6ftok", Type: "local_bash", Description: "Sleep 30s then echo", RunID: "0mxunfnme-7f661a33", ParentID: "a2fcbcc1ac8e5db31"},
	}
	if got := cs.BackgroundTasks(); !reflect.DeepEqual(got, want) {
		t.Fatalf("BackgroundTasks() = %+v, want %+v", got, want)
	}
}

// Regression: after the process died with a background subagent running,
// the resumed process reports the subagent stopped and emits an empty result
// for that notification before it takes the prompt it was sent. That result
// ended the prompt's turn at once (0 input tokens), and the real answer came
// as a turn the agent started on its own. Captured from Claude Code 2.1.339.
func TestHandleResult_IgnoresModellessNotificationResult(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs := &claudeSession{events: make(chan core.Event, 8), ctx: ctx}
	cs.recoverUsageOnce.Do(func() {})

	cs.handleResult(apiRetryLine(t, `{"type":"result","subtype":"success","is_error":false,"duration_api_ms":0,"num_turns":0,"stop_reason":null,"result":"","origin":{"kind":"task-notification"},"session_id":"sid","usage":{"input_tokens":0,"output_tokens":0}}`))
	select {
	case ev := <-cs.events:
		t.Fatalf("got %+v, want no event for a notification the model did not run on", ev)
	default:
	}

	// A notification the model acted on is a real turn of its own.
	cs.handleResult(apiRetryLine(t, `{"type":"result","subtype":"success","is_error":false,"num_turns":1,"stop_reason":"end_turn","result":"DONE2","origin":{"kind":"task-notification","producer":"session-task","runId":"0mxunc3lk-aa3d193d"},"session_id":"sid","usage":{"input_tokens":3,"output_tokens":5}}`))
	select {
	case ev := <-cs.events:
		if ev.Type != core.EventResult || !ev.Done || ev.Content != "DONE2" {
			t.Fatalf("event = %+v, want the finished turn DONE2", ev)
		}
	default:
		t.Fatal("expected the result of a notification the model acted on")
	}
}
