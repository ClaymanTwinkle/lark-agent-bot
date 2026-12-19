package core

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// processStubPlatform records process messages next to the usual sends.
type processStubPlatform struct {
	stubPlatformEngine
	startErr  error
	appendErr error // every append fails
	// appendFailures is how many appends fail before they start working.
	appendFailures int

	pmu      sync.Mutex
	creates  int
	messages []*processStubMessage
}

func (p *processStubPlatform) StartProcessMessage(_ context.Context, _ any) (ProcessMessage, error) {
	p.pmu.Lock()
	defer p.pmu.Unlock()
	p.creates++
	if p.startErr != nil {
		return nil, p.startErr
	}
	m := &processStubMessage{appendErr: p.appendErr, appendFailures: p.appendFailures}
	p.messages = append(p.messages, m)
	return m, nil
}

func (p *processStubPlatform) createCount() int {
	p.pmu.Lock()
	defer p.pmu.Unlock()
	return p.creates
}

func (p *processStubPlatform) message(t *testing.T) *processStubMessage {
	t.Helper()
	p.pmu.Lock()
	defer p.pmu.Unlock()
	if len(p.messages) != 1 {
		t.Fatalf("process messages = %d, want 1", len(p.messages))
	}
	return p.messages[0]
}

type processStubMessage struct {
	appendErr      error
	appendFailures int

	mu       sync.Mutex
	steps    []ProcessStep
	appends  int // calls, failed ones included
	finished int
	failed   bool
}

func (m *processStubMessage) Append(_ context.Context, steps []ProcessStep) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.appends++
	if m.appendErr != nil {
		return m.appendErr
	}
	if m.appendFailures > 0 {
		m.appendFailures--
		return errors.New("unexpected EOF")
	}
	m.steps = append(m.steps, steps...)
	return nil
}

func (m *processStubMessage) Finish(_ context.Context, failed bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.finished++
	m.failed = failed
	return nil
}

// summary renders the steps as "kind:text" lines for compact assertions.
func (m *processStubMessage) summary() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, s := range m.steps {
		switch s.Kind {
		case ProcessStepParagraph:
			out = append(out, "p:"+s.Text)
		case ProcessStepToolCall:
			out = append(out, fmt.Sprintf("call:%s(%s)#%s", s.ToolName, s.ToolInput, s.ID))
		case ProcessStepToolResult:
			out = append(out, fmt.Sprintf("result:%s=%s#%s", s.ToolName, s.Text, s.ID))
		}
	}
	return out
}

func newProcessTestEngine(t *testing.T, p Platform, display DisplayCfg) *Engine {
	t.Helper()
	oldFlush, oldRetry := processFlushInterval, processRetryDelay
	processFlushInterval, processRetryDelay = 10*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { processFlushInterval, processRetryDelay = oldFlush, oldRetry })
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	e.SetDisplayConfig(display)
	return e
}

// runProcessTurn feeds events through processInteractiveEvents as one turn
// answering a user message.
func runProcessTurn(t *testing.T, e *Engine, p Platform, msgID string, events ...Event) {
	t.Helper()
	sessionKey := "test:" + t.Name()
	session := e.sessions.GetOrCreateActive(sessionKey)
	agentSession := newControllableSession("s-" + t.Name())
	state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "ctx"}
	e.interactiveStates[sessionKey] = state
	for _, ev := range events {
		agentSession.events <- ev
	}
	e.processInteractiveEvents(state, session, e.sessions, sessionKey, msgID, time.Now(), nil, nil, state.replyCtx, 0)
}

func equalLines(a, b []string) bool {
	return strings.Join(a, "\n") == strings.Join(b, "\n")
}

func TestProcessMessage_TurnWithToolsFillsMessageAndKeepsAnswerSeparate(t *testing.T) {
	p := &processStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := newProcessTestEngine(t, p, DisplayCfg{Mode: "quiet", ProcessMessage: true, ToolMessages: true, ThinkingMessages: true})

	runProcessTurn(t, e, p, "m1",
		Event{Type: EventThinking, Content: "Need to look at the repo."},
		Event{Type: EventText, Content: "Checking status."},
		Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "git status"},
		Event{Type: EventToolResult, ToolName: "Bash", ToolResult: "clean"},
		Event{Type: EventToolUse, ToolName: "Read", ToolInput: "main.go"},
		Event{Type: EventText, Content: "All good."},
		Event{Type: EventResult, Content: "All good.", Done: true},
	)

	m := p.message(t)
	want := []string{
		"p:Need to look at the repo.",
		"p:Checking status.",
		"call:Bash(git status)#t3",
		"result:Bash=clean#t3",
		"call:Read(main.go)#t4",
		"result:Read=No output#t4", // never got a result: settled when the turn ended
	}
	if got := m.summary(); !equalLines(got, want) {
		t.Fatalf("steps =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if m.finished != 1 || m.failed {
		t.Fatalf("finished=%d failed=%v, want one normal finish", m.finished, m.failed)
	}
	// Thinking and tool calls are not also sent as messages; the answer is.
	sent := p.getSent()
	if len(sent) != 1 || !strings.Contains(sent[0], "All good.") {
		t.Fatalf("sent = %#v, want only the answer", sent)
	}
	for _, s := range sent {
		if strings.Contains(s, "git status") || strings.Contains(s, "Need to look") {
			t.Fatalf("process leaked into a message: %q", s)
		}
	}
}

// A reply's process message appears as the turn starts, before the agent
// has sent anything: the user sees work begin while it still reads and
// thinks. A turn that only answers leaves it empty and done; the answer
// goes out as its own message.
func TestProcessMessage_ReplyGetsMessageAsTurnStarts(t *testing.T) {
	p := &processStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := newProcessTestEngine(t, p, DisplayCfg{Mode: "quiet", ProcessMessage: true})

	runProcessTurn(t, e, p, "m1",
		Event{Type: EventText, Content: "Hi."},
		Event{Type: EventResult, Content: "Hi.", Done: true},
	)

	m := p.message(t)
	if got := m.summary(); len(got) != 0 {
		t.Fatalf("steps = %#v, want none: the answer is not process", got)
	}
	if m.finished != 1 || m.failed {
		t.Fatalf("finished=%d failed=%v, want one normal finish", m.finished, m.failed)
	}
	if sent := p.getSent(); len(sent) != 1 || !strings.Contains(sent[0], "Hi.") {
		t.Fatalf("sent = %#v, want the answer", sent)
	}
}

func TestProcessWriter_BeginCreatesOnlyForEarlyReplies(t *testing.T) {
	for _, tc := range []struct {
		name           string
		start          string
		answersMessage bool
		want           int
	}{
		{name: "reply, default start", answersMessage: true, want: 1},
		{name: "reply, start message", start: ProcessStartMessage, answersMessage: true, want: 1},
		{name: "reply, start tool", start: ProcessStartTool, answersMessage: true, want: 0},
		{name: "held turn", answersMessage: false, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &processStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
			e := newProcessTestEngine(t, p, DisplayCfg{ProcessMessage: true, ProcessMessageStart: tc.start})
			w := e.newProcessWriter(p, "ctx", tc.answersMessage)
			w.Begin()
			if n := p.createCount(); n != tc.want {
				t.Fatalf("creates after Begin = %d, want %d", n, tc.want)
			}
			w.Finish(false)
		})
	}
}

func TestProcessMessage_StartToolAnswerOnlyTurnCreatesNothing(t *testing.T) {
	p := &processStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := newProcessTestEngine(t, p, DisplayCfg{Mode: "quiet", ProcessMessage: true, ProcessMessageStart: ProcessStartTool})

	runProcessTurn(t, e, p, "m1",
		Event{Type: EventText, Content: "Hi."},
		Event{Type: EventResult, Content: "Hi.", Done: true},
	)

	if n := p.createCount(); n != 0 {
		t.Fatalf("creates = %d, want 0", n)
	}
}

func TestProcessMessage_ThinkingOnlyTurnGetsMessageAtEnd(t *testing.T) {
	p := &processStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := newProcessTestEngine(t, p, DisplayCfg{Mode: "quiet", ProcessMessage: true})

	runProcessTurn(t, e, p, "m1",
		Event{Type: EventThinking, Content: "Simple question."},
		Event{Type: EventText, Content: "42."},
		Event{Type: EventResult, Content: "42.", Done: true},
	)

	m := p.message(t)
	if got := m.summary(); !equalLines(got, []string{"p:Simple question."}) {
		t.Fatalf("steps = %#v", got)
	}
	if m.finished != 1 {
		t.Fatalf("finished = %d, want 1", m.finished)
	}
}

// A message the user has already seen is not deleted when the turn goes
// silent: Feishu would leave a "recalled" notice in its place. The agent
// often goes silent because background work will answer later.
func TestProcessMessage_SilentTurnKeepsShownMessageAsDone(t *testing.T) {
	p := &processStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := newProcessTestEngine(t, p, DisplayCfg{Mode: "quiet", ProcessMessage: true})

	runProcessTurn(t, e, p, "m1",
		Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "uptime"},
		Event{Type: EventToolResult, ToolName: "Bash", ToolResult: "load 0.1"},
		Event{Type: EventText, Content: "NO_REPLY"},
		Event{Type: EventResult, Content: "NO_REPLY", Done: true},
	)

	m := p.message(t)
	if m.finished != 1 || m.failed {
		t.Fatalf("finished=%d failed=%v, want one normal finish", m.finished, m.failed)
	}
	if sent := p.getSent(); len(sent) != 0 {
		t.Fatalf("sent = %#v, want nothing", sent)
	}
}

func TestProcessMessage_StartToolSilentThinkingOnlyTurnCreatesNothing(t *testing.T) {
	p := &processStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := newProcessTestEngine(t, p, DisplayCfg{Mode: "quiet", ProcessMessage: true, ProcessMessageStart: ProcessStartTool})

	runProcessTurn(t, e, p, "m1",
		Event{Type: EventThinking, Content: "Not for me."},
		Event{Type: EventText, Content: "NO_REPLY"},
		Event{Type: EventResult, Content: "NO_REPLY", Done: true},
	)

	if n := p.createCount(); n != 0 {
		t.Fatalf("creates = %d, want 0", n)
	}
}

func TestProcessMessage_ScheduledTurnGetsMessageAtEnd(t *testing.T) {
	p := &processStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := newProcessTestEngine(t, p, DisplayCfg{Mode: "quiet", ProcessMessage: true})

	// Scheduled turns carry no message id.
	runProcessTurn(t, e, p, "",
		Event{Type: EventText, Content: "Checking load."},
		Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "uptime"},
		Event{Type: EventToolResult, ToolName: "Bash", ToolResult: "load 0.1"},
		Event{Type: EventText, Content: "Load is fine."},
		Event{Type: EventResult, Content: "Load is fine.", Done: true},
	)

	m := p.message(t)
	want := []string{"p:Checking load.", "call:Bash(uptime)#t2", "result:Bash=load 0.1#t2"}
	if got := m.summary(); !reflect.DeepEqual(got, want) {
		t.Fatalf("steps = %#v, want %#v", got, want)
	}
	if m.finished != 1 || m.failed {
		t.Fatalf("finished=%d failed=%v, want done once", m.finished, m.failed)
	}
	if sent := p.getSent(); len(sent) != 1 || !strings.Contains(sent[0], "Load is fine.") || strings.Contains(sent[0], "Checking load.") {
		t.Fatalf("sent = %#v, want only the answer", sent)
	}
}

func TestProcessMessage_SilentScheduledTurnLeavesNothing(t *testing.T) {
	p := &processStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := newProcessTestEngine(t, p, DisplayCfg{Mode: "quiet", ProcessMessage: true})

	runProcessTurn(t, e, p, "",
		Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "uptime"},
		Event{Type: EventToolResult, ToolName: "Bash", ToolResult: "load 0.1"},
		Event{Type: EventResult, Content: "NO_REPLY", Done: true},
	)

	// Not created at all: there is no message to recall later.
	if n := p.createCount(); n != 0 {
		t.Fatalf("creates = %d, want 0", n)
	}
	if sent := p.getSent(); len(sent) != 0 {
		t.Fatalf("sent = %#v, want nothing", sent)
	}
}

func TestProcessWriter_HeldCreatesOnlyWhenTurnEnds(t *testing.T) {
	p := &processStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := newProcessTestEngine(t, p, DisplayCfg{ProcessMessage: true})
	w := e.newProcessWriter(p, "ctx", false)

	if !w.ToolUse("Bash", "uptime") || !w.ToolResult("Bash", "ok", false) {
		t.Fatal("held writer refused tool events")
	}
	if n := p.createCount(); n != 0 {
		t.Fatalf("creates before the end = %d, want 0", n)
	}
	w.Finish(false)
	if got := p.message(t).summary(); len(got) != 2 {
		t.Fatalf("steps = %#v, want the call and its result", got)
	}
}

func TestProcessMessage_DisabledUsesUsualDisplay(t *testing.T) {
	p := &processStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := newProcessTestEngine(t, p, DisplayCfg{Mode: "full", ToolMessages: true, ToolMaxLen: 500})

	runProcessTurn(t, e, p, "m1",
		Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "uptime"},
		Event{Type: EventResult, Content: "ok", Done: true},
	)

	if n := p.createCount(); n != 0 {
		t.Fatalf("creates = %d, want 0", n)
	}
	if sent := strings.Join(p.getSent(), "\n"); !strings.Contains(sent, "uptime") {
		t.Fatalf("sent = %q, want the usual tool message", sent)
	}
}

func TestProcessMessage_UnavailablePlatformFallsBackAndIsNotAskedAgain(t *testing.T) {
	p := &processStubPlatform{
		stubPlatformEngine: stubPlatformEngine{n: "test"},
		startErr:           fmt.Errorf("no scope: %w", ErrProcessMessageUnavailable),
	}
	e := newProcessTestEngine(t, p, DisplayCfg{Mode: "full", ProcessMessage: true, ToolMessages: true, ToolMaxLen: 500})

	runProcessTurn(t, e, p, "m1",
		Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "uptime"},
		Event{Type: EventResult, Content: "ok", Done: true},
	)
	if sent := strings.Join(p.getSent(), "\n"); !strings.Contains(sent, "uptime") {
		t.Fatalf("sent = %q, want the usual tool message after the failed create", sent)
	}
	runProcessTurn(t, e, p, "m2",
		Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "date"},
		Event{Type: EventResult, Content: "ok", Done: true},
	)
	if n := p.createCount(); n != 1 {
		t.Fatalf("creates = %d, want 1 (not asked again)", n)
	}
}

func TestProcessMessage_OtherCreateErrorRetriesNextTurn(t *testing.T) {
	p := &processStubPlatform{
		stubPlatformEngine: stubPlatformEngine{n: "test"},
		startErr:           errors.New("busy"),
	}
	e := newProcessTestEngine(t, p, DisplayCfg{Mode: "quiet", ProcessMessage: true})

	runProcessTurn(t, e, p, "m1",
		Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "uptime"},
		Event{Type: EventResult, Content: "ok", Done: true},
	)
	runProcessTurn(t, e, p, "m2",
		Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "date"},
		Event{Type: EventResult, Content: "ok", Done: true},
	)
	if n := p.createCount(); n != 2 {
		t.Fatalf("creates = %d, want 2", n)
	}
}

// Appends that keep failing turn the writer off for the rest of the turn,
// but the message still ends with the turn's outcome: a network problem is
// not the turn failing.
func TestProcessWriter_AppendFailuresTurnWriterOffButKeepTurnOutcome(t *testing.T) {
	p := &processStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}, appendErr: errors.New("boom")}
	e := newProcessTestEngine(t, p, DisplayCfg{ProcessMessage: true})
	w := e.newProcessWriter(p, "ctx", true)

	if !w.ToolUse("Bash", "ls") {
		t.Fatal("first ToolUse = false, want true")
	}
	deadline := time.Now().Add(2 * time.Second)
	for w.ToolUse("Bash", "pwd") {
		if time.Now().After(deadline) {
			t.Fatal("writer still on after appends kept failing")
		}
		time.Sleep(5 * time.Millisecond)
	}
	w.Finish(false)
	m := p.message(t)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.finished != 1 || m.failed {
		t.Fatalf("finished=%d failed=%v, want one normal finish", m.finished, m.failed)
	}
	if m.appends != processAppendAttempts {
		t.Fatalf("appends = %d, want %d attempts", m.appends, processAppendAttempts)
	}
}

// One failed append (seen live: a dropped connection, Feishu's "request is
// processing, please retry") is sent again; nothing is lost and the turn
// keeps its process message.
func TestProcessWriter_FailedAppendIsRetried(t *testing.T) {
	p := &processStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}, appendFailures: 1}
	e := newProcessTestEngine(t, p, DisplayCfg{ProcessMessage: true})
	w := e.newProcessWriter(p, "ctx", true)

	if !w.ToolUse("Bash", "ls") {
		t.Fatal("first ToolUse = false, want true")
	}
	m := p.message(t)
	deadline := time.Now().Add(2 * time.Second)
	for {
		m.mu.Lock()
		n := m.appends
		m.mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("failed append was not sent again")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !w.ToolUse("Bash", "pwd") {
		t.Fatal("writer turned off after one failed append")
	}
	w.Finish(false)
	want := []string{"call:Bash(ls)#t1", "call:Bash(pwd)#t2", "result:Bash=No output#t1", "result:Bash=No output#t2"}
	if got := m.summary(); !equalLines(got, want) {
		t.Fatalf("steps =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if m.finished != 1 || m.failed {
		t.Fatalf("finished=%d failed=%v, want one normal finish", m.finished, m.failed)
	}
}

// Steps whose append is still failing when the turn ends are retried before
// the message ends, not dropped.
func TestProcessWriter_FinishRetriesPendingSteps(t *testing.T) {
	p := &processStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}, appendFailures: 1}
	e := newProcessTestEngine(t, p, DisplayCfg{ProcessMessage: true})
	w := e.newProcessWriter(p, "ctx", true)

	if !w.ToolUse("Bash", "ls") {
		t.Fatal("ToolUse = false, want true")
	}
	w.Finish(false) // the first flush can be this final one, and it fails
	m := p.message(t)
	if got := m.summary(); len(got) != 2 {
		t.Fatalf("steps = %#v, want the call and its settled result", got)
	}
	if m.finished != 1 || m.failed {
		t.Fatalf("finished=%d failed=%v, want one normal finish", m.finished, m.failed)
	}
}

func TestProcessMessage_ErrorEndsMessageAsFailed(t *testing.T) {
	p := &processStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := newProcessTestEngine(t, p, DisplayCfg{Mode: "quiet", ProcessMessage: true})

	runProcessTurn(t, e, p, "m1",
		Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "make"},
		Event{Type: EventError, Error: errors.New("agent crashed")},
	)

	m := p.message(t)
	if m.finished != 1 || !m.failed {
		t.Fatalf("finished=%d failed=%v, want failed finish", m.finished, m.failed)
	}
}

func TestProcessWriter_ToolResultsPairByName(t *testing.T) {
	p := &processStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := newProcessTestEngine(t, p, DisplayCfg{ProcessMessage: true})
	w := e.newProcessWriter(p, "ctx", true)

	w.ToolUse("Read", "a.go")
	w.ToolUse("Grep", "foo")
	w.ToolResult("Grep", "", true)
	w.ToolResult("Read", "package a", false)
	w.Finish(false)

	want := []string{
		"call:Read(a.go)#t1",
		"call:Grep(foo)#t2",
		"result:Grep=" + e.i18n.T(MsgProcessToolFailed) + "#t2",
		"result:Read=package a#t1",
	}
	if got := p.message(t).summary(); !equalLines(got, want) {
		t.Fatalf("steps =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestToolResultFailed(t *testing.T) {
	no, yes, zero, one := false, true, 0, 1
	cases := []struct {
		ev   Event
		want bool
	}{
		{Event{}, false},
		{Event{ToolSuccess: &no}, true},
		{Event{ToolSuccess: &yes, ToolStatus: "failed"}, false},
		{Event{ToolExitCode: &one}, true},
		{Event{ToolExitCode: &zero}, false},
		{Event{ToolStatus: "Failed"}, true},
		{Event{ToolStatus: "completed"}, false},
	}
	for i, c := range cases {
		if got := toolResultFailed(c.ev); got != c.want {
			t.Errorf("case %d: got %v, want %v", i, got, c.want)
		}
	}
}

// processPreviewPlatform also streams previews, like Feishu does.
type processPreviewPlatform struct {
	processStubPlatform
	previewMu sync.Mutex
	previews  []string // every preview open and update, in order
}

func (p *processPreviewPlatform) SendPreviewStart(_ context.Context, _ any, content string) (any, error) {
	p.previewMu.Lock()
	defer p.previewMu.Unlock()
	p.previews = append(p.previews, content)
	return "preview-1", nil
}

func (p *processPreviewPlatform) UpdateMessage(_ context.Context, _ any, content string) error {
	p.previewMu.Lock()
	defer p.previewMu.Unlock()
	p.previews = append(p.previews, content)
	return nil
}

func (p *processPreviewPlatform) getPreviews() []string {
	p.previewMu.Lock()
	defer p.previewMu.Unlock()
	return append([]string(nil), p.previews...)
}

func newProcessPreviewEngine(t *testing.T, processMessage bool) (*Engine, *processPreviewPlatform) {
	t.Helper()
	p := &processPreviewPlatform{processStubPlatform: processStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}}
	e := newProcessTestEngine(t, p, DisplayCfg{Mode: "quiet", ProcessMessage: processMessage})
	e.SetStreamPreviewCfg(StreamPreviewCfg{Enabled: true, IntervalMs: 0, MinDeltaChars: 1, MaxChars: 2000})
	return e, p
}

var narratedTurn = []Event{
	{Type: EventText, Content: "Checking the repository status first, then I will read the file."},
	{Type: EventToolUse, ToolName: "Bash", ToolInput: "git status"},
	{Type: EventToolResult, ToolName: "Bash", ToolResult: "clean"},
	{Type: EventText, Content: "The tree is clean and nothing is pending."},
	{Type: EventResult, Content: "The tree is clean and nothing is pending.", Done: true},
}

func TestProcessMessage_NarrationIsNotPreviewedNorRepeatedInAnswer(t *testing.T) {
	e, p := newProcessPreviewEngine(t, true)
	runProcessTurn(t, e, p, "m1", narratedTurn...)

	if previews := p.getPreviews(); len(previews) != 0 {
		t.Fatalf("previews = %#v, want none while the process message is in charge", previews)
	}
	sent := p.getSent()
	if len(sent) != 1 || !strings.Contains(sent[0], "The tree is clean") || strings.Contains(sent[0], "Checking the repository") {
		t.Fatalf("sent = %#v, want only the last segment as the answer", sent)
	}
	if got := p.message(t).summary(); len(got) == 0 || got[0] != "p:Checking the repository status first, then I will read the file." {
		t.Fatalf("steps = %#v, want the narration as the first paragraph", got)
	}
}

func TestProcessMessage_OffKeepsQuietPreviewOfWholeTurn(t *testing.T) {
	// Control for the test above: without process messages the same turn is
	// previewed and the answer carries all of its text.
	e, p := newProcessPreviewEngine(t, false)
	runProcessTurn(t, e, p, "m1", narratedTurn...)

	if previews := p.getPreviews(); len(previews) == 0 {
		t.Fatal("no preview, want the usual quiet-mode preview")
	}
	all := strings.Join(append(p.getPreviews(), p.getSent()...), "\n")
	if !strings.Contains(all, "Checking the repository") {
		t.Fatalf("output = %q, want the narration in the quiet card", all)
	}
}

func TestProcessMessage_AnswerOnlyTurnStillDeliversWholeAnswer(t *testing.T) {
	e, p := newProcessPreviewEngine(t, true)
	runProcessTurn(t, e, p, "m1",
		Event{Type: EventText, Content: "Part one. "},
		Event{Type: EventText, Content: "Part two."},
		Event{Type: EventResult, Content: "Part one. Part two.", Done: true},
	)

	all := strings.Join(append(p.getPreviews(), p.getSent()...), "\n")
	if !strings.Contains(all, "Part one. Part two.") {
		t.Fatalf("output = %q, want the whole answer delivered", all)
	}
	if got := p.message(t).summary(); len(got) != 0 {
		t.Fatalf("process steps = %#v, want none: it was all answer", got)
	}
}

func TestCmdQuiet_NotesProcessMessageOnlyWhileItIsUsed(t *testing.T) {
	const note = "only changes turns where the process message is unavailable"
	for _, tc := range []struct {
		name     string
		enabled  bool
		off      bool
		wantNote bool
	}{
		{name: "in use", enabled: true, wantNote: true},
		{name: "disabled", enabled: false},
		{name: "unavailable on platform", enabled: true, off: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &processStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
			e := newProcessTestEngine(t, p, DisplayCfg{Mode: "full", ProcessMessage: tc.enabled})
			if tc.off {
				e.processMessageOff.Store(Platform(p), true)
			}
			e.cmdQuiet(p, &Message{SessionKey: "test:user1", ReplyCtx: "ctx"}, nil)
			sent := p.getSent()
			if len(sent) != 1 {
				t.Fatalf("sent = %#v, want one reply", sent)
			}
			if got := strings.Contains(sent[0], note); got != tc.wantNote {
				t.Fatalf("reply = %q, note shown = %v, want %v", sent[0], got, tc.wantNote)
			}
		})
	}
}

func TestProcessMessage_AnswerOnlyInResultEventIsDelivered(t *testing.T) {
	// Some turns carry the answer only in the result event, with no text
	// event after the last tool call.
	for _, msgID := range []string{"m1", ""} {
		p := &processStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
		e := newProcessTestEngine(t, p, DisplayCfg{Mode: "quiet", ProcessMessage: true})
		runProcessTurn(t, e, p, msgID,
			Event{Type: EventText, Content: "Checking load."},
			Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "uptime"},
			Event{Type: EventToolResult, ToolName: "Bash", ToolResult: "load 0.1"},
			Event{Type: EventResult, Content: "Load is fine.", Done: true},
		)
		if sent := p.getSent(); len(sent) != 1 || !strings.Contains(sent[0], "Load is fine.") || strings.Contains(sent[0], "Checking load.") {
			t.Fatalf("msgID %q: sent = %#v, want only the answer", msgID, sent)
		}
	}
}

// A message sent while a turn runs is queued and handled in the same event
// loop once that turn ends; it must get a process message of its own rather
// than writing into the first turn's, which is already finished.
func TestProcessMessage_QueuedTurnGetsItsOwnMessage(t *testing.T) {
	p := &processStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	e := newProcessTestEngine(t, p, DisplayCfg{Mode: "quiet", ProcessMessage: true, ToolMessages: true, ThinkingMessages: true})
	sess := newQueuingSession("qs-" + t.Name())
	key := "test:" + t.Name()
	session := e.sessions.GetOrCreateActive(key)
	state := &interactiveState{
		agentSession: sess,
		platform:     p,
		replyCtx:     "ctx-turn1",
		pendingMessages: []queuedMessage{
			{platform: p, replyCtx: "ctx-turn2", content: "second", messageID: "m2"},
		},
	}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = state
	e.interactiveMu.Unlock()

	go func() {
		sess.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "uptime"}
		sess.events <- Event{Type: EventResult, Content: "answer1", Done: true}
		sess.sendMu.Lock()
		for len(sess.sendCalls) == 0 {
			sess.sendMu.Unlock()
			time.Sleep(5 * time.Millisecond)
			sess.sendMu.Lock()
		}
		sess.sendMu.Unlock()
		sess.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "date"}
		sess.events <- Event{Type: EventResult, Content: "answer2", Done: true}
	}()

	sendDone := make(chan error, 1)
	sendDone <- nil
	done := make(chan struct{})
	go func() {
		e.processInteractiveEvents(state, session, e.sessions, key, "m1", time.Now(), nil, sendDone, "ctx-turn1", 0)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("processInteractiveEvents did not complete in time")
	}

	p.pmu.Lock()
	msgs := append([]*processStubMessage(nil), p.messages...)
	p.pmu.Unlock()
	if len(msgs) != 2 {
		t.Fatalf("process messages = %d, want one per turn", len(msgs))
	}
	for i, input := range []string{"uptime", "date"} {
		got := strings.Join(msgs[i].summary(), "\n")
		if !strings.Contains(got, "call:Bash("+input+")") {
			t.Errorf("turn %d steps =\n%s\nwant the %s call", i+1, got, input)
		}
		if msgs[i].finished != 1 || msgs[i].failed {
			t.Errorf("turn %d finished=%d failed=%v, want one normal finish", i+1, msgs[i].finished, msgs[i].failed)
		}
	}
	for _, s := range p.getSent() {
		if strings.Contains(s, "date") && !strings.Contains(s, "answer") {
			t.Errorf("queued turn's tool call leaked into a message: %q", s)
		}
	}
}
