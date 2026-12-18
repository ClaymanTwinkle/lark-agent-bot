package core

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ProcessMessageSender is an optional platform capability: showing a turn's
// process (thinking, the agent's words between tool calls, tool calls and
// their results) as one native message that grows while the turn runs and
// folds up when it ends. The turn's answer is still sent the usual way.
//
// Feishu implements it with its message_cot API.
type ProcessMessageSender interface {
	// StartProcessMessage creates an empty process message for the turn that
	// replyCtx answers. An error wrapping ErrProcessMessageUnavailable means
	// the platform cannot make one at all (the app lacks the permission, the
	// API is gone) and the engine stops trying on that platform.
	StartProcessMessage(ctx context.Context, replyCtx any) (ProcessMessage, error)
}

// ProcessMessage is one turn's process message. Its methods are called one
// at a time.
type ProcessMessage interface {
	// Append adds steps in order.
	Append(ctx context.Context, steps []ProcessStep) error
	// Finish ends the message; failed marks a turn that did not end normally.
	Finish(ctx context.Context, failed bool) error
	// Delete removes the message: the turn ended without a reply (NO_REPLY),
	// so nothing of it should stay in the chat.
	Delete(ctx context.Context) error
}

// ErrProcessMessageUnavailable marks a platform that cannot make process
// messages.
var ErrProcessMessageUnavailable = errors.New("process message unavailable")

// ProcessStepKind says what a ProcessStep is.
type ProcessStepKind int

const (
	ProcessStepParagraph  ProcessStepKind = iota // thinking, or what the agent said before a tool call
	ProcessStepToolCall                          // a tool call started
	ProcessStepToolResult                        // a tool call ended
)

// ProcessStep is one entry of a process message.
type ProcessStep struct {
	Kind ProcessStepKind
	// ID identifies the step: a ToolResult carries its ToolCall's ID.
	ID string
	// Text is the paragraph, or the tool's output (never empty for a result).
	Text      string
	ToolName  string // ToolCall and ToolResult
	ToolInput string // ToolCall: human-readable summary of the input
	Failed    bool   // ToolResult: the tool reported failure
}

// Size limits for what goes into a process message. It is a summary of the
// turn, so long output is cut.
const (
	processParagraphMaxRunes = 2000
	processToolInputMaxRunes = 300
	processToolOutputMax     = 1500
)

var (
	// processFlushInterval is how long steps are gathered before they are
	// sent together. A var so tests can shorten it.
	processFlushInterval = 500 * time.Millisecond
	// processCallTimeout bounds each platform call.
	processCallTimeout = 10 * time.Second
	// processFinishWait is how long the engine waits for the message to end
	// before it sends the turn's answer.
	processFinishWait = 5 * time.Second
)

// processWriter feeds one turn's events into a process message. The engine
// calls it from its event loop. Appends run on the writer's own goroutine,
// so a slow API does not hold the loop up; only the create call is made
// inline, once.
//
// The message is created at the turn's first tool call, or when a turn that
// only thought ends with a reply; until then steps wait in memory. A turn
// that only answers gets no message, and one that ends silent (NO_REPLY)
// has its message deleted. A held writer (turns no user message started,
// such as scheduled ones) keeps every step in memory and creates the message
// only when the turn ends with a reply, so a silent turn leaves nothing in
// the chat, not even a recalled message. If the platform cannot make one, or a call
// fails, the writer turns off and reports false from then on: the engine
// then shows the rest of the turn the usual way.
type processWriter struct {
	e        *Engine
	platform Platform
	replyCtx any
	i18n     *I18n
	held     bool // create the message only when the turn ends

	mu      sync.Mutex
	state   processState
	msg     ProcessMessage
	pending []ProcessStep
	words   strings.Builder // agent text since the last process event: process only if one follows
	open    []processOpenTool
	nextID  int
	used    bool // the turn put at least one step into the writer

	wake     chan struct{}
	finished chan struct{} // closed when run has ended the message
	closing  sync.Once
	ending   processEnd // set when the turn ended
}

type processState int

const (
	processIdle   processState = iota // nothing created yet
	processActive                     // message created, run goroutine going
	processOff                        // not used (any more) for this turn
)

// processEnd is how a turn asked its message to end.
type processEnd int

const (
	processEndNone processEnd = iota
	processEndDone
	processEndFailed
	processEndDelete
)

type processOpenTool struct {
	id   string
	name string
}

// processMessageAvailable reports whether turns on p show their process in a
// process message.
func (e *Engine) processMessageAvailable(p Platform) bool {
	if !e.display.ProcessMessage || p == nil {
		return false
	}
	if _, ok := p.(ProcessMessageSender); !ok {
		return false
	}
	_, off := e.processMessageOff.Load(p)
	return !off
}

// newProcessWriter returns the turn's process writer, or nil when it shows
// its process the usual way. A turn answering a user message fills its
// message live; any other turn (scheduled, or started by the agent itself)
// is held: see processWriter.
func (e *Engine) newProcessWriter(p Platform, replyCtx any, answersMessage bool) *processWriter {
	if !e.processMessageAvailable(p) {
		return nil
	}
	return &processWriter{e: e, platform: p, replyCtx: replyCtx, i18n: e.i18n, held: !answersMessage}
}

// Used reports whether the writer took any of this turn's process, so the
// usual displays did not show it. Safe on nil.
func (w *processWriter) Used() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.used
}

// Holding reports whether the process message is in charge of this turn's
// progress, so agent text should not be previewed as it streams. Safe on nil.
func (w *processWriter) Holding() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state != processOff
}

// Text records agent text. It becomes a paragraph of the process only when a
// thinking or tool event follows; the words a turn ends with are its answer.
func (w *processWriter) Text(content string) {
	if w == nil || content == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.state == processOff {
		return
	}
	w.words.WriteString(content)
}

// Thinking adds a thinking paragraph. False: show it the usual way.
func (w *processWriter) Thinking(text string) bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.state == processOff {
		return false
	}
	w.takeWordsLocked()
	if text = strings.TrimSpace(text); text != "" {
		w.addLocked(ProcessStep{Kind: ProcessStepParagraph, ID: w.newIDLocked("p"), Text: truncateRunes(text, processParagraphMaxRunes)})
	}
	return true
}

// ToolUse adds a tool call, creating the message if it is the first (unless
// held). False: show it the usual way.
func (w *processWriter) ToolUse(name, input string) bool {
	if w == nil || (!w.held && !w.ensureStarted()) {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.takesToolsLocked() {
		return false
	}
	w.takeWordsLocked()
	id := w.newIDLocked("t")
	w.open = append(w.open, processOpenTool{id: id, name: name})
	w.addLocked(ProcessStep{
		Kind:      ProcessStepToolCall,
		ID:        id,
		ToolName:  name,
		ToolInput: truncateRunes(strings.TrimSpace(input), processToolInputMaxRunes),
	})
	return true
}

// ToolResult ends the oldest open call of that tool (results carry no call
// id; agents report them in order). False: show it the usual way.
func (w *processWriter) ToolResult(name, output string, failed bool) bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.takesToolsLocked() {
		return false
	}
	idx := -1
	for i, t := range w.open {
		if t.name == name {
			idx = i
			break
		}
	}
	if idx < 0 && len(w.open) > 0 {
		idx = 0
	}
	if idx < 0 {
		return true // no call open: nothing to settle
	}
	t := w.open[idx]
	w.open = append(w.open[:idx], w.open[idx+1:]...)
	w.addLocked(w.resultStepLocked(t, output, failed))
	return true
}

// takesToolsLocked reports whether tool events go into the writer: once the
// message exists, or all along while held.
func (w *processWriter) takesToolsLocked() bool {
	return w.state == processActive || (w.held && w.state == processIdle)
}

func (w *processWriter) resultStepLocked(t processOpenTool, output string, failed bool) ProcessStep {
	output = strings.TrimSpace(output)
	if output == "" {
		if failed {
			output = w.i18n.T(MsgProcessToolFailed)
		} else {
			output = w.i18n.T(MsgToolResultFmtNoOutput)
		}
	}
	return ProcessStep{Kind: ProcessStepToolResult, ID: t.id, ToolName: t.name, Text: truncateRunes(output, processToolOutputMax), Failed: failed}
}

// Finish ends the message and waits a little for that to reach the
// platform, so it ends before the answer appears. A turn that only thought,
// or a held one, gets its message now. Later calls, and Discard after it, do nothing. Safe
// on nil.
func (w *processWriter) Finish(failed bool) {
	if w == nil {
		return
	}
	end := processEndDone
	if failed {
		end = processEndFailed
	}
	w.close(end)
}

// Discard deletes the message of a turn that ended silent. Safe on nil.
func (w *processWriter) Discard() {
	if w == nil {
		return
	}
	w.close(processEndDelete)
}

func (w *processWriter) close(end processEnd) {
	w.closing.Do(func() {
		w.mu.Lock()
		w.words.Reset() // the words a turn ends with are its answer
		waiting := w.state == processIdle && len(w.pending) > 0
		w.mu.Unlock()
		if waiting && end != processEndDelete {
			w.ensureStarted()
		}

		w.mu.Lock()
		if w.state != processActive {
			w.state = processOff
			w.pending = nil
			w.mu.Unlock()
			return
		}
		w.ending = end
		w.mu.Unlock()
		w.kick()
		select {
		case <-w.finished:
		case <-time.After(processFinishWait):
			slog.Warn("process message: still ending, not waiting any longer", "platform", w.platform.Name())
		}
	})
}

// ensureStarted creates the message if there is none yet.
func (w *processWriter) ensureStarted() bool {
	w.mu.Lock()
	switch w.state {
	case processActive:
		w.mu.Unlock()
		return true
	case processOff:
		w.mu.Unlock()
		return false
	}
	w.mu.Unlock()

	ctx, cancel := context.WithTimeout(w.e.ctx, processCallTimeout)
	msg, err := w.platform.(ProcessMessageSender).StartProcessMessage(ctx, w.replyCtx)
	cancel()

	w.mu.Lock()
	defer w.mu.Unlock()
	if err != nil || msg == nil {
		w.state = processOff
		w.pending = nil
		if errors.Is(err, ErrProcessMessageUnavailable) {
			w.e.processMessageOff.Store(w.platform, struct{}{})
			slog.Warn("process message: platform cannot make one, using the usual progress display from now on",
				"platform", w.platform.Name(), "error", err)
		} else {
			slog.Warn("process message: create failed, using the usual progress display for this turn",
				"platform", w.platform.Name(), "error", err)
		}
		return false
	}
	w.msg = msg
	w.state = processActive
	w.wake = make(chan struct{}, 1)
	w.finished = make(chan struct{})
	go w.run()
	return true
}

func (w *processWriter) newIDLocked(prefix string) string {
	w.nextID++
	return prefix + strconv.Itoa(w.nextID)
}

// takeWordsLocked turns the agent text held since the last process event into
// a paragraph: a thinking or tool event followed it, so it was not the answer.
func (w *processWriter) takeWordsLocked() {
	text := strings.TrimSpace(w.words.String())
	w.words.Reset()
	if text == "" {
		return
	}
	w.addLocked(ProcessStep{Kind: ProcessStepParagraph, ID: w.newIDLocked("p"), Text: truncateRunes(text, processParagraphMaxRunes)})
}

func (w *processWriter) addLocked(step ProcessStep) {
	w.pending = append(w.pending, step)
	w.used = true
}

func (w *processWriter) kick() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// run sends gathered steps every processFlushInterval and ends the message
// once the turn asks for it.
func (w *processWriter) run() {
	defer close(w.finished)
	ticker := time.NewTicker(processFlushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
		case <-w.wake:
		case <-w.e.ctx.Done():
			w.end(processEndFailed)
			return
		}
		w.mu.Lock()
		end := w.ending
		w.mu.Unlock()
		if end == processEndDelete {
			w.end(end)
			return
		}
		if !w.flush(end != processEndNone) {
			w.end(processEndFailed)
			return
		}
		if end != processEndNone {
			w.end(end)
			return
		}
	}
}

// flush sends what is pending. False: the message cannot be used any more.
func (w *processWriter) flush(final bool) bool {
	w.mu.Lock()
	if final {
		// Settle calls that never got a result, or they keep spinning.
		for _, t := range w.open {
			w.pending = append(w.pending, w.resultStepLocked(t, "", w.ending == processEndFailed))
		}
		w.open = nil
	}
	steps := w.pending
	w.pending = nil
	w.mu.Unlock()
	if len(steps) == 0 {
		return true
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(w.e.ctx), processCallTimeout)
	defer cancel()
	if err := w.msg.Append(ctx, steps); err != nil {
		slog.Warn("process message: append failed, using the usual progress display for the rest of this turn",
			"platform", w.platform.Name(), "error", err)
		return false
	}
	return true
}

// end closes the message on the platform and turns the writer off.
func (w *processWriter) end(end processEnd) {
	w.mu.Lock()
	w.state = processOff
	w.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(w.e.ctx), processCallTimeout)
	defer cancel()
	var err error
	if end == processEndDelete {
		err = w.msg.Delete(ctx)
	} else {
		err = w.msg.Finish(ctx, end == processEndFailed)
	}
	if err != nil {
		slog.Warn("process message: end failed", "platform", w.platform.Name(), "delete", end == processEndDelete, "error", err)
	}
}

// toolResultOutput is the output an EventToolResult carries.
func toolResultOutput(ev Event) string {
	if out := strings.TrimSpace(ev.ToolResult); out != "" {
		return out
	}
	return strings.TrimSpace(ev.Content)
}

// toolResultFailed reports whether an EventToolResult says the tool failed.
func toolResultFailed(ev Event) bool {
	if ev.ToolSuccess != nil {
		return !*ev.ToolSuccess
	}
	if ev.ToolExitCode != nil {
		return *ev.ToolExitCode != 0
	}
	switch strings.ToLower(strings.TrimSpace(ev.ToolStatus)) {
	case "failed", "error", "errored", "declined", "cancelled", "canceled":
		return true
	}
	return false
}
