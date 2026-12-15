package core

import (
	"fmt"
	"log/slog"
	"time"
)

// defaultCancelledTurnTimeout bounds how long /stop waits for a cancelled
// turn to end before it stops the session by closing it.
const defaultCancelledTurnTimeout = 20 * time.Second

// defaultCancelledTurnPoll is how often that wait checks the turn.
const defaultCancelledTurnPoll = 100 * time.Millisecond

// cancelTimings returns the wait for a cancelled turn and its poll interval;
// tests shorten them per engine.
func (e *Engine) cancelTimings() (timeout, poll time.Duration) {
	timeout, poll = defaultCancelledTurnTimeout, defaultCancelledTurnPoll
	if e.cancelledTurnTimeout > 0 {
		timeout = e.cancelledTurnTimeout
	}
	if e.cancelledTurnPoll > 0 {
		poll = e.cancelledTurnPoll
	}
	return timeout, poll
}

// turnCancellerFor returns the session's TurnCanceller when a turn is running
// that it can cancel, else nil (nothing to cancel: /stop closes the session,
// which is also how it stops background work between turns, or escalates a
// second /stop when a previously cancelled turn still has not ended).
func turnCancellerFor(state *interactiveState) TurnCanceller {
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.stopped || state.turnCancelled || (state.turns == 0 && !state.agentTurn) || state.agentSession == nil || !state.agentSession.Alive() {
		return nil
	}
	canceller, _ := state.agentSession.(TurnCanceller)
	return canceller
}

func cancelledTurnEndedLocked(state *interactiveState, seq uint64) bool {
	return state.stopped || state.turnSeq != seq || (state.turns == 0 && !state.agentTurn)
}

func cancelledTurnEnded(state *interactiveState, seq uint64) bool {
	state.mu.Lock()
	defer state.mu.Unlock()
	return cancelledTurnEndedLocked(state, seq)
}

// interruptTurn ends the running turn and keeps the session: queued messages
// are dropped (as with any /stop), a pending permission prompt is released,
// and the agent is asked to cancel. The turn then ends through its normal
// path, keeping what it already said, unless silent (the message was
// recalled): then it sends no reply. If the agent refuses, or the turn has
// not ended within cancelledTurnTimeout, the session is closed instead.
// interactiveMu must not be held.
func (e *Engine) interruptTurn(sessionKey string, state *interactiveState, canceller TurnCanceller, notifyQueued, silent bool) (bool, []queuedMessage) {
	var dropped []queuedMessage
	if notifyQueued {
		e.notifyDroppedQueuedMessages(state, fmt.Errorf("%s", e.i18n.T(MsgExecutionStopped)))
	} else {
		dropped = takePendingMessages(state)
	}

	state.mu.Lock()
	pending := state.pending
	state.pending = nil
	state.turnCancelled = true
	state.turnCancelSilent = silent
	seq := state.turnSeq
	state.mu.Unlock()
	if pending != nil {
		pending.resolve()
	}

	if err := canceller.CancelTurn(); err != nil {
		slog.Warn("agent could not cancel the turn, stopping the session instead", "session_key", sessionKey, "error", err)
		state.mu.Lock()
		state.turnCancelled, state.turnCancelSilent = false, false
		state.mu.Unlock()
		stopped, more := e.stopInteractiveSessionIfCurrent(sessionKey, notifyQueued, "", false)
		return stopped, append(dropped, more...)
	}
	slog.Info("asked the agent to cancel the running turn", "session_key", sessionKey)
	go e.awaitCancelledTurn(sessionKey, state, seq)
	return true, dropped
}

type stoppedSessionMeta struct {
	sessions     *SessionManager
	agent        Agent
	workspaceDir string
}

// awaitCancelledTurn closes the session if the turn cancelled at seq is still
// running after cancelledTurnTimeout. A later turn (seq changed) means the
// cancelled one ended. Any messages queued after /stop are handed off to a
// fresh session instead of being dropped with "session reset".
func (e *Engine) awaitCancelledTurn(sessionKey string, state *interactiveState, seq uint64) {
	timeout, poll := e.cancelTimings()
	deadline := time.Now().Add(timeout)
	for {
		if cancelledTurnEnded(state, seq) {
			return
		}
		if time.Now().After(deadline) {
			break
		}
		select {
		case <-e.ctx.Done():
			return
		case <-time.After(poll):
		}
	}

	stopped, queued, meta := e.stopTimedOutCancelledSession(sessionKey, state, seq)
	if !stopped {
		return
	}
	slog.Warn("cancelled turn did not end in time, stopping the session",
		"session_key", sessionKey, "timeout", timeout, "handoff_queued", len(queued))
	if len(queued) > 0 && e.ctx.Err() == nil {
		e.dispatchQueuedAfterStop(sessionKey, meta, queued)
	}
}

// stopTimedOutCancelledSession atomically tears down state if it is still the
// active state for sessionKey and the turn at seq still has not ended.
// Queued messages are extracted before closing stopCh so the stopped turn's
// drain loop cannot race to consume them; their queued marks are left intact
// for dispatchQueuedAfterStop to clear or preserve.
func (e *Engine) stopTimedOutCancelledSession(sessionKey string, state *interactiveState, seq uint64) (bool, []queuedMessage, stoppedSessionMeta) {
	e.interactiveMu.Lock()
	if e.interactiveStates[sessionKey] != state {
		e.interactiveMu.Unlock()
		return false, nil, stoppedSessionMeta{}
	}
	state.mu.Lock()
	if cancelledTurnEndedLocked(state, seq) {
		state.mu.Unlock()
		e.interactiveMu.Unlock()
		return false, nil, stoppedSessionMeta{}
	}
	delete(e.interactiveStates, sessionKey)
	pending := state.pending
	state.pending = nil
	agentSession := state.agentSession
	closePlatform := state.platform
	closeReplyCtx := state.replyCtx
	meta := stoppedSessionMeta{
		sessions:     state.sessions,
		agent:        state.agent,
		workspaceDir: state.workspaceDir,
	}
	busySession := state.busySession
	queued := state.pendingMessages
	state.pendingMessages = nil
	state.markStoppedLocked()
	state.mu.Unlock()
	e.interactiveMu.Unlock()

	e.stopUnsolicitedReader(state)
	e.releaseBackgroundHolds(state, sessionKey, holdAbandoned)
	if pending != nil {
		pending.resolve()
	}
	e.closeAgentSessionAsync(sessionKey, agentSession, closePlatform, closeReplyCtx)

	if busySession != nil && busySession.ForceUnlock() {
		slog.Info("session busy lock released after stop", "session_key", sessionKey)
	}

	e.hooks.Emit(HookEvent{
		Event:      HookEventSessionEnded,
		SessionKey: sessionKey,
	})
	return true, queued, meta
}

// dispatchQueuedAfterStop hands post-/stop messages that queued behind a
// timed-out cancelled turn onto a fresh (resumed) session rather than dropping
// them with an error.
func (e *Engine) dispatchQueuedAfterStop(interactiveKey string, meta stoppedSessionMeta, queued []queuedMessage) {
	if len(queued) == 0 {
		return
	}
	sessions := meta.sessions
	if sessions == nil {
		sessions = e.sessions
	}
	agent := meta.agent
	if agent == nil {
		agent = e.agent
	}

	first := queued[0]
	msgKey := first.msgSessionKey
	if msgKey == "" {
		msgKey = interactiveKey
	}
	session := sessions.GetOrCreateActive(msgKey)

	for attempt := 0; attempt < 2; attempt++ {
		if lockGen, locked := session.TryLock(); locked {
			msg := first.toMessage(msgKey)
			if rotated, rgen := e.maybeAutoResetSessionOnIdle(first.platform, msg, sessions, interactiveKey, session, lockGen); rotated != nil {
				session = rotated
				lockGen = rgen
			}
			session.TouchUserActivity()
			e.ensureInteractiveStateForQueueing(interactiveKey, first.platform, first.replyCtx)
			e.noteUserMessageAccepted(interactiveKey, first.userMessageTimeMs)
			first.leaveQueue()
			if len(queued) > 1 {
				if !e.prependPendingMessages(interactiveKey, queued[1:]) {
					leaveQueueAll(queued[1:])
					for _, q := range queued[1:] {
						if q.platform != nil {
							e.send(q.platform, q.replyCtx, e.i18n.T(MsgPreviousProcessing))
						}
					}
				}
			}
			slog.Info("dispatching post-stop queued message on fresh session",
				"session", msgKey,
				"interactive_key", interactiveKey,
				"msg_id", first.messageID,
				"remaining_queued", len(queued)-1,
			)
			go e.processInteractiveMessageWith(first.platform, msg, session, agent, sessions, interactiveKey, meta.workspaceDir, msgKey, lockGen)
			return
		}

		if e.prependPendingMessages(interactiveKey, queued) {
			if g, ok := session.TryLock(); ok {
				go e.drainOrphanedQueue(session, sessions, interactiveKey, agent, g)
			}
			return
		}
	}

	leaveQueueAll(queued)
	for _, q := range queued {
		if q.platform != nil {
			e.send(q.platform, q.replyCtx, e.i18n.T(MsgPreviousProcessing))
		}
	}
}

// prependPendingMessages attaches msgs in front of any pendingMessages already
// queued on interactiveKey's state, preserving chronological order and existing
// queued marks.
func (e *Engine) prependPendingMessages(interactiveKey string, msgs []queuedMessage) bool {
	if len(msgs) == 0 {
		return true
	}
	e.interactiveMu.Lock()
	state, ok := e.interactiveStates[interactiveKey]
	if !ok || state == nil {
		e.interactiveMu.Unlock()
		return false
	}
	state.mu.Lock()
	e.interactiveMu.Unlock()
	defer state.mu.Unlock()
	if state.stopped || (state.agentSession != nil && !state.agentSession.Alive()) {
		return false
	}
	combined := make([]queuedMessage, 0, len(msgs)+len(state.pendingMessages))
	combined = append(combined, msgs...)
	combined = append(combined, state.pendingMessages...)
	state.pendingMessages = combined
	return true
}
