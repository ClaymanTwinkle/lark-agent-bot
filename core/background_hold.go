package core

import "log/slog"

// backgroundHold keeps a user message marked in progress after its turn has
// ended, while background tasks that turn launched are still running. The
// agent reports the turn's result as soon as the model stops, so without it
// the message would look done while the agent still works on it.
//
// A message waits only for the tasks launched during its own turn (and for
// tasks its follow-up turns launch), so a background shell that never ends,
// such as a dev server, keeps one message in progress instead of every later
// one. The tasks those tasks launch in turn, and later runs of the same task
// (a subagent woken up again), are part of the same work: see
// backgroundHold.adoptFamily.
type backgroundHold struct {
	// messageID is the journaled turn this hold extends; "" when the hold
	// covers a follow-up turn the agent started on its own.
	messageID  string
	platform   Platform
	replyCtx   any
	stopTyping func()
	// work is the IDs of the background tasks the message waits for: the
	// ones its turns launched and everything they launched. IDs stay after
	// their task stops, because a task that stops can run again under the
	// same ID — Claude Code wakes a subagent up again when a shell the
	// subagent left running finishes. The hold ends once no running task
	// belongs to it.
	work map[string]struct{}
}

// adoptFamily adds the running tasks launched by the hold's work, at any
// depth, to it.
func (h *backgroundHold) adoptFamily(pending backgroundTasks) {
	for added := true; added; {
		added = false
		for id, t := range pending {
			if _, ok := h.work[id]; ok || t.ParentID == "" {
				continue
			}
			if _, ok := h.work[t.ParentID]; ok {
				h.work[id] = struct{}{}
				added = true
			}
		}
	}
}

// running reports whether any task of the hold's work still runs.
func (h *backgroundHold) running(pending backgroundTasks) bool {
	for id := range h.work {
		if _, ok := pending[id]; ok {
			return true
		}
	}
	return false
}

// holdEnd says why a background hold ends.
type holdEnd int

const (
	// holdDone: the work the message waited for has finished.
	holdDone holdEnd = iota
	// holdDoneSilent: finished, but the turn that finished it had nothing
	// to say, so the message gets no done reaction.
	holdDoneSilent
	// holdAbandoned: the session was stopped, reset or lost its agent.
	holdAbandoned
)

// backgroundTasks are the background tasks running at some point, by ID.
type backgroundTasks map[string]BackgroundTask

// pendingBackgroundTasks returns the background tasks the agent session
// reports as still running, nil when there are none or the agent cannot
// report them.
func pendingBackgroundTasks(as AgentSession) backgroundTasks {
	r, ok := as.(BackgroundTaskReporter)
	if !ok || !as.Alive() {
		return nil
	}
	tasks := r.BackgroundTasks()
	if len(tasks) == 0 {
		return nil
	}
	set := make(backgroundTasks, len(tasks))
	for _, t := range tasks {
		set[t.ID] = t
	}
	return set
}

// newBackgroundTasks returns the IDs of the tasks in pending that were not
// running in baseline: new tasks, and tasks running again since (a subagent
// resumed with a message gets a new run under its old ID).
func newBackgroundTasks(pending, baseline backgroundTasks) map[string]struct{} {
	var added map[string]struct{}
	for id, t := range pending {
		if old, ok := baseline[id]; ok && old.RunID == t.RunID {
			continue
		}
		if added == nil {
			added = make(map[string]struct{})
		}
		added[id] = struct{}{}
	}
	return added
}

func (s *interactiveState) pendingBackgroundTasks() backgroundTasks {
	s.mu.Lock()
	as := s.agentSession
	s.mu.Unlock()
	return pendingBackgroundTasks(as)
}

// noteTurnStart records the background tasks running before a turn's prompt
// is sent, so the turn tells its own tasks from older ones however soon the
// agent reports them.
func (s *interactiveState) noteTurnStart() {
	tasks := s.pendingBackgroundTasks()
	s.mu.Lock()
	s.turnStartTasks, s.turnStartNoted = tasks, true
	s.mu.Unlock()
}

// takeTurnStart returns what noteTurnStart recorded for the turn now
// starting, or the tasks running now when nothing was recorded.
func (s *interactiveState) takeTurnStart() backgroundTasks {
	s.mu.Lock()
	tasks, noted := s.turnStartTasks, s.turnStartNoted
	s.turnStartTasks, s.turnStartNoted = nil, false
	s.mu.Unlock()
	if noted {
		return tasks
	}
	return s.pendingBackgroundTasks()
}

// holdForBackground keeps the message of a turn that just ended marked in
// progress while the background tasks it launched (h.work) run. The hold
// takes over the turn's typing indicator.
func (e *Engine) holdForBackground(state *interactiveState, sessionKey string, h *backgroundHold) {
	state.mu.Lock()
	state.backgroundHolds = append(state.backgroundHolds, h)
	state.mu.Unlock()
	slog.Info("turn ended with background tasks running; message stays in progress",
		"session_key", sessionKey, "msg_id", h.messageID, "tasks", len(h.work))
}

// holdForFollowUpTurn marks the latest message in progress while the agent
// runs a turn it started on its own (a background task finished), unless a
// message is already held for that work.
func (e *Engine) holdForFollowUpTurn(state *interactiveState) {
	state.mu.Lock()
	if len(state.backgroundHolds) > 0 {
		state.mu.Unlock()
		return
	}
	h := &backgroundHold{platform: state.platform, replyCtx: state.replyCtx}
	state.backgroundHolds = append(state.backgroundHolds, h)
	state.mu.Unlock()
	ti, ok := h.platform.(TypingIndicator)
	if !ok {
		return
	}
	// Starting the indicator is a platform API call; the caller is the
	// event reader, whose iterations must stay short.
	go func() {
		stop := ti.StartTyping(e.ctx, h.replyCtx)
		state.mu.Lock()
		if containsHold(state.backgroundHolds, h) {
			h.stopTyping = stop
			stop = nil
		}
		state.mu.Unlock()
		if stop != nil { // released while the indicator was starting
			stop()
		}
	}()
}

// adoptBackgroundTasks adds tasks launched during a follow-up turn to the
// newest held message: the follow-up continues that message's work.
func (e *Engine) adoptBackgroundTasks(state *interactiveState, tasks map[string]struct{}) {
	if len(tasks) == 0 {
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if len(state.backgroundHolds) == 0 {
		return
	}
	h := state.backgroundHolds[len(state.backgroundHolds)-1]
	if h.work == nil {
		h.work = make(map[string]struct{}, len(tasks))
	}
	for id := range tasks {
		h.work[id] = struct{}{}
	}
}

// unclaimedBackgroundTasks returns the tasks in ids that no held message
// waits for. A task can run again while a later turn runs (a subagent woken
// by its own shell finishing), and that run continues the earlier
// message's work, not the later one's.
func (e *Engine) unclaimedBackgroundTasks(state *interactiveState, ids map[string]struct{}) map[string]struct{} {
	state.mu.Lock()
	defer state.mu.Unlock()
	var out map[string]struct{}
	for id := range ids {
		claimed := false
		for _, h := range state.backgroundHolds {
			if _, ok := h.work[id]; ok {
				claimed = true
				break
			}
		}
		if claimed {
			continue
		}
		if out == nil {
			out = make(map[string]struct{})
		}
		out[id] = struct{}{}
	}
	return out
}

// settleBackgroundHolds runs at the end of every turn, foreground or not:
// the agent folds a background task's completion into whatever turn is
// running, so any turn can be the one that finishes a held message's work.
// Each hold first takes in the tasks its work launched; the holds none of
// whose work still runs end as how says.
func (e *Engine) settleBackgroundHolds(state *interactiveState, sessionKey string, pending backgroundTasks, how holdEnd) {
	state.mu.Lock()
	var finished []*backgroundHold
	kept := state.backgroundHolds[:0]
	for _, h := range state.backgroundHolds {
		h.adoptFamily(pending)
		if !h.running(pending) {
			finished = append(finished, h)
			continue
		}
		kept = append(kept, h)
	}
	clear(state.backgroundHolds[len(kept):])
	state.backgroundHolds = kept
	state.mu.Unlock()
	for _, h := range finished {
		e.endBackgroundHold(sessionKey, h, how)
	}
}

// releaseBackgroundHolds ends every hold of the session, as how says.
func (e *Engine) releaseBackgroundHolds(state *interactiveState, sessionKey string, how holdEnd) {
	state.mu.Lock()
	holds := state.backgroundHolds
	state.backgroundHolds = nil
	state.mu.Unlock()
	for _, h := range holds {
		e.endBackgroundHold(sessionKey, h, how)
	}
}

// abandonBackgroundWork handles an agent process that exited while a message
// was still held for its background work: the user is told the work was cut
// off, and the holds end.
func (e *Engine) abandonBackgroundWork(state *interactiveState, sessionKey string) {
	state.mu.Lock()
	holds := state.backgroundHolds
	state.backgroundHolds = nil
	state.mu.Unlock()
	if len(holds) == 0 {
		return
	}
	slog.Warn("agent process exited with background work outstanding", "session_key", sessionKey, "held_messages", len(holds))
	if last := holds[len(holds)-1]; last.platform != nil {
		e.send(last.platform, last.replyCtx, e.i18n.T(MsgAgentExitedMidTurn))
	}
	for _, h := range holds {
		e.endBackgroundHold(sessionKey, h, holdAbandoned)
	}
}

func (e *Engine) endBackgroundHold(sessionKey string, h *backgroundHold, how holdEnd) {
	if h.stopTyping != nil {
		h.stopTyping()
	}
	if how == holdDone {
		if done, ok := h.platform.(TypingIndicatorDone); ok {
			done.AddDoneReaction(h.replyCtx)
		}
	}
	// On shutdown the turn stays journaled so the next start reports it.
	if e.ctx.Err() == nil {
		e.turnJournal.endMessage(sessionKey, h.messageID)
	}
	slog.Info("background work over; message no longer in progress",
		"session_key", sessionKey, "msg_id", h.messageID, "abandoned", how == holdAbandoned)
}

func containsHold(holds []*backgroundHold, h *backgroundHold) bool {
	for _, x := range holds {
		if x == h {
			return true
		}
	}
	return false
}

// isAgentActivity reports whether an event shows the agent working on a turn.
// Agents also emit content-less events between turns — Claude Code turns each
// system message (background task progress, hook runs) into one — that say
// nothing about a turn.
func isAgentActivity(ev Event) bool {
	switch ev.Type {
	case EventText, EventThinking:
		return ev.Content != ""
	case EventTurnStarted, EventToolUse, EventToolResult, EventPermissionRequest, EventRetry, EventResult:
		return true
	}
	return false
}
