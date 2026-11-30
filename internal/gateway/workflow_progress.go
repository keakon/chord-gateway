package gateway

import (
	"maps"
	"slices"
)

const workflowRunChangedEvent = "workflow_run_changed"
const maxWorkflowRunSnapshots = 32

type WorkflowRunProgress struct {
	RunID  string `json:"run_id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Done   int    `json:"done"`
	Total  int    `json:"total"`
}

type WorkflowRunChangedPayload struct {
	SessionID string              `json:"session_id"`
	Progress  WorkflowRunProgress `json:"progress"`
}

func cloneWorkflowRuns(runs map[string]WorkflowRunProgress) map[string]WorkflowRunProgress {
	return maps.Clone(runs)
}

func cloneWorkflowRunOrder(order []string) []string {
	return slices.Clone(order)
}

func workflowRunTerminal(status string) bool {
	switch status {
	case "succeeded", "partial_failure", "failed", "cancelled", "unknown":
		return true
	default:
		return false
	}
}

func removeWorkflowRunOrder(order []string, id string) []string {
	for i, current := range order {
		if current == id {
			return append(order[:i], order[i+1:]...)
		}
	}
	return order
}

func evictWorkflowRun(runs map[string]WorkflowRunProgress, order []string) ([]string, bool) {
	for i, id := range order {
		if workflowRunTerminal(runs[id].Status) {
			delete(runs, id)
			return append(order[:i], order[i+1:]...), true
		}
	}
	if len(order) == 0 {
		return order, false
	}
	delete(runs, order[0])
	return order[1:], true
}

func snapshotWorkflowRuns(progress []WorkflowRunProgress, eventOrder []string) (map[string]WorkflowRunProgress, []string, int) {
	// Chord builds the snapshot from a RunID-keyed map, so non-empty RunIDs are
	// unique. Two scans preserve the recent-event suffix without staging the
	// full snapshot in temporary maps and slices.
	recentRuns := make(map[string]WorkflowRunProgress, min(len(eventOrder), maxWorkflowRunSnapshots))
	recentIDs := make([]string, 0, min(len(eventOrder), maxWorkflowRunSnapshots))
	for _, id := range eventOrder {
		if id == "" {
			continue
		}
		if _, exists := recentRuns[id]; exists {
			continue
		}
		recentRuns[id] = WorkflowRunProgress{}
		recentIDs = append(recentIDs, id)
		if len(recentIDs) == maxWorkflowRunSnapshots {
			break
		}
	}

	total := 0
	for _, run := range progress {
		if run.RunID == "" {
			continue
		}
		total++
		if _, exists := recentRuns[run.RunID]; exists {
			recentRuns[run.RunID] = run
		}
	}

	runs := make(map[string]WorkflowRunProgress, maxWorkflowRunSnapshots+1)
	order := make([]string, 0, maxWorkflowRunSnapshots+1)
	retain := func(id string, run WorkflowRunProgress) {
		runs[id] = run
		order = append(order, id)
		if len(runs) > maxWorkflowRunSnapshots {
			order, _ = evictWorkflowRun(runs, order)
		}
	}
	for _, run := range progress {
		if run.RunID == "" {
			continue
		}
		if _, isRecent := recentRuns[run.RunID]; isRecent {
			continue
		}
		retain(run.RunID, run)
	}
	for _, id := range recentIDs {
		run, exists := recentRuns[id]
		if !exists || run.RunID == "" {
			continue
		}
		retain(id, run)
	}
	return runs, order, total - len(runs)
}

func (s *ControlState) resetWorkflowProgress() {
	s.WorkflowRuns = nil
	s.WorkflowRunOrder = nil
	s.WorkflowRunsOmitted = 0
	s.WorkflowRunsOmittedUnknown = false
	s.workflowRunEventOrder = nil
}

func (s *ControlState) applyWorkflowRunChanged(payload *WorkflowRunChangedPayload) bool {
	if payload.SessionID == "" || payload.SessionID != s.SessionID || payload.Progress.RunID == "" {
		return false
	}
	// Event callbacks retain ControlState snapshots after the process lock is released.
	next := maps.Clone(s.WorkflowRuns)
	if next == nil {
		next = make(map[string]WorkflowRunProgress)
	}
	order := cloneWorkflowRunOrder(s.WorkflowRunOrder)
	order = removeWorkflowRunOrder(order, payload.Progress.RunID)
	next[payload.Progress.RunID] = payload.Progress
	order = append(order, payload.Progress.RunID)
	evicted := false
	if len(next) > maxWorkflowRunSnapshots {
		order, evicted = evictWorkflowRun(next, order)
	}
	// An incoming terminal run can itself be evicted; age only retained events.
	eventOrder := slices.DeleteFunc(slices.Clone(s.workflowRunEventOrder), func(id string) bool {
		_, exists := next[id]
		return !exists || id == payload.Progress.RunID
	})
	if _, retained := next[payload.Progress.RunID]; retained {
		eventOrder = append(eventOrder, payload.Progress.RunID)
	}
	s.workflowRunEventOrder = eventOrder
	s.WorkflowRuns = next
	s.WorkflowRunOrder = order
	if evicted {
		s.WorkflowRunsOmittedUnknown = true
		s.WorkflowRunsOmitted = 0
	}
	return true
}
