package gateway

import "strings"

type visibleCompletion struct {
	sessionID         string
	bindingInstanceID string
	generation        uint64
}

type deliveredPrompt struct {
	requestID string
	sessionID string
}

func isVisibleCompletionEvent(eventType string, state ControlState) bool {
	switch eventType {
	case "assistant_message":
		return state.LastAssistantToolCalls == 0
	case "done_completion", "agent_done":
		return true
	default:
		return false
	}
}

func (r *NotificationRouter) visibleCompletionGeneration(key string) uint64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.visibleCompletionGenerations[key]
}

func (r *NotificationRouter) advanceVisibleCompletionGeneration(key string) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.visibleCompletionGenerations == nil {
		r.visibleCompletionGenerations = make(map[string]uint64)
	}
	generation, ok := r.visibleCompletionGenerations[key]
	if !ok {
		generation = 1
	} else {
		generation++
	}
	r.visibleCompletionGenerations[key] = generation
	delete(r.visibleCompletions, key)
	return generation
}

func (r *NotificationRouter) clearVisibleCompletion(key string) {
	r.mu.Lock()
	delete(r.visibleCompletions, key)
	r.mu.Unlock()
}

func (r *NotificationRouter) consumeVisibleCompletion(key string, state ControlState) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	completion, ok := r.visibleCompletions[key]
	generation := r.visibleCompletionGenerations[key]
	if !ok {
		return false
	}
	delete(r.visibleCompletions, key)
	return completion.sessionID == state.SessionID &&
		completion.bindingInstanceID == state.BindingInstanceID &&
		completion.generation == generation &&
		state.LastOutcome == "completed" &&
		state.RunningJobs == 0 &&
		state.PendingLocalShells == 0 &&
		state.ExpiredConfirm == nil &&
		!state.SuppressUserNotification
}

func (r *NotificationRouter) recordVisibleCompletion(key, eventType string, state ControlState, generation uint64, delivered bool) {
	if !isVisibleCompletionEvent(eventType, state) || !delivered {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.visibleCompletionGenerations[key] != generation {
		return
	}
	if r.visibleCompletions == nil {
		r.visibleCompletions = make(map[string]visibleCompletion)
	}
	r.visibleCompletions[key] = visibleCompletion{
		sessionID:         state.SessionID,
		bindingInstanceID: state.BindingInstanceID,
		generation:        generation,
	}
}

func (r *NotificationRouter) recordDeliveredPrompt(key, kind string, state ControlState) {
	var id string
	switch kind {
	case "confirm_request":
		if state.PendingConfirm != nil {
			id = state.PendingConfirm.RequestID
		}
	}
	if id == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.deliveredPrompts == nil {
		r.deliveredPrompts = make(map[string]deliveredPrompt)
	}
	// Keep only the latest prompt of each kind per binding, not a request history.
	r.deliveredPrompts[compositeKey(key, kind)] = deliveredPrompt{id, state.SessionID}
}

func (r *NotificationRouter) duplicatePromptNotification(key string, state ControlState) bool {
	n := state.LastNotification
	if n == nil || n.Reason != notificationReasonUserInputRequired {
		return false
	}
	var kind, id string
	// The current headless notification has no request ID or typed origin.
	// Only these exact companion messages identify a dedicated prompt. Unknown
	// messages must be delivered, even when the pending cache is stale.
	switch strings.TrimSpace(n.Message) {
	case "Chord: Permission confirmation required":
		kind = "confirm_request"
		if state.PendingConfirm != nil {
			id = state.PendingConfirm.RequestID
		}
	default:
		return false
	}
	if id == "" {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	prompt, ok := r.deliveredPrompts[compositeKey(key, kind)]
	return ok && prompt.requestID == id && prompt.sessionID == state.SessionID
}
