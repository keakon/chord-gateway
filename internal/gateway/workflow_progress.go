package gateway

import (
	"maps"
	"slices"
)

const workflowRunChangedEvent = "workflow_run_changed"

type WorkflowRunProgress struct {
	RunID       string                 `json:"run_id"`
	Name        string                 `json:"name"`
	Status      string                 `json:"status"`
	Done        int                    `json:"done"`
	Total       int                    `json:"total"`
	Running     int                    `json:"running"`
	NeedsResume int                    `json:"needs_resume"`
	Nodes       []WorkflowNodeProgress `json:"nodes"`
}

type WorkflowNodeProgress struct {
	ID         string   `json:"id"`
	Status     string   `json:"status"`
	DependsOn  []string `json:"depends_on,omitempty"`
	WaitingFor []string `json:"waiting_for,omitempty"`
}

type WorkflowRunChangedPayload struct {
	SessionID string              `json:"session_id"`
	Progress  WorkflowRunProgress `json:"progress"`
}

func cloneWorkflowRuns(runs map[string]WorkflowRunProgress) map[string]WorkflowRunProgress {
	out := maps.Clone(runs)
	for id, run := range out {
		run.Nodes = slices.Clone(run.Nodes)
		for i, node := range run.Nodes {
			run.Nodes[i].DependsOn = slices.Clone(node.DependsOn)
			run.Nodes[i].WaitingFor = slices.Clone(node.WaitingFor)
		}
		out[id] = run
	}
	return out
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
	next[payload.Progress.RunID] = payload.Progress
	s.WorkflowRuns = next
	return true
}
