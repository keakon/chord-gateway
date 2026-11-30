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

func snapshotWorkflowRuns(progress []WorkflowRunProgress) (map[string]WorkflowRunProgress, []string, int) {
	runs := make(map[string]WorkflowRunProgress, min(len(progress), maxWorkflowRunSnapshots))
	var order []string
	total := 0
	for _, run := range progress {
		if run.RunID == "" {
			continue
		}
		if _, exists := runs[run.RunID]; exists {
			order = removeWorkflowRunOrder(order, run.RunID)
		} else {
			total++
		}
		runs[run.RunID] = run
		order = append(order, run.RunID)
		if len(runs) > maxWorkflowRunSnapshots {
			order, _ = evictWorkflowRun(runs, order)
		}
	}
	return runs, order, total - len(runs)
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
	s.WorkflowRuns = next
	s.WorkflowRunOrder = order
	if evicted {
		s.WorkflowRunsOmittedUnknown = true
		s.WorkflowRunsOmitted = 0
	}
	return true
}
