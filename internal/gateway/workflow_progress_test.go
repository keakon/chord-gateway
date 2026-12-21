package gateway

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSnapshotWorkflowRunsBoundsProjectionAndCountsOmissions(t *testing.T) {
	progress := make([]WorkflowRunProgress, 0, maxWorkflowRunSnapshots+8)
	for i := range maxWorkflowRunSnapshots + 8 {
		progress = append(progress, WorkflowRunProgress{
			RunID:  fmt.Sprintf("run-%02d", i),
			Status: "running",
		})
	}

	runs, order, omitted := snapshotWorkflowRuns(progress, nil)
	if len(runs) != maxWorkflowRunSnapshots || len(order) != maxWorkflowRunSnapshots {
		t.Fatalf("snapshot size = runs %d/order %d, want %d", len(runs), len(order), maxWorkflowRunSnapshots)
	}
	if omitted != 8 {
		t.Fatalf("omitted = %d, want 8", omitted)
	}
	for i, id := range order {
		want := fmt.Sprintf("run-%02d", i+8)
		if id != want {
			t.Fatalf("order[%d] = %q, want %q", i, id, want)
		}
	}
}

func TestSnapshotWorkflowRunsEvictsTerminalBeforeActive(t *testing.T) {
	progress := make([]WorkflowRunProgress, 0, maxWorkflowRunSnapshots+1)
	for i := range maxWorkflowRunSnapshots {
		status := "running"
		if i == 0 {
			status = "succeeded"
		}
		progress = append(progress, WorkflowRunProgress{
			RunID:  fmt.Sprintf("run-%02d", i),
			Status: status,
		})
	}
	progress = append(progress, WorkflowRunProgress{RunID: "run-new", Status: "running"})

	runs, order, omitted := snapshotWorkflowRuns(progress, nil)
	if omitted != 1 || len(runs) != maxWorkflowRunSnapshots {
		t.Fatalf("snapshot omitted=%d runs=%d, want 1/%d", omitted, len(runs), maxWorkflowRunSnapshots)
	}
	if _, ok := runs["run-00"]; ok {
		t.Fatal("terminal run was retained ahead of active runs")
	}
	if _, ok := runs["run-01"]; !ok {
		t.Fatal("active run was evicted while a terminal run was available")
	}
	if order[len(order)-1] != "run-new" {
		t.Fatalf("latest run order = %q, want run-new", order[len(order)-1])
	}
}

func TestSnapshotWorkflowRunsPreservesRecentEventOrder(t *testing.T) {
	progress := make([]WorkflowRunProgress, 0, maxWorkflowRunSnapshots+1)
	for i := range maxWorkflowRunSnapshots + 1 {
		done := 0
		if i == 0 {
			done = 1
		}
		progress = append(progress, WorkflowRunProgress{
			RunID:  fmt.Sprintf("run-%02d", i),
			Status: "running",
			Done:   done,
		})
	}

	state := ControlState{SessionID: "session-1"}
	state.applyStatusResponse(&StatusResponse{SessionID: state.SessionID, WorkflowRuns: progress})
	if _, ok := state.WorkflowRuns["run-00"]; ok {
		t.Fatal("initial snapshot retained the oldest run over newer runs")
	}
	if !state.applyWorkflowRunChanged(&WorkflowRunChangedPayload{
		SessionID: state.SessionID,
		Progress:  progress[0],
	}) {
		t.Fatal("failed to apply update for the oldest run")
	}
	if _, ok := state.WorkflowRuns["run-00"]; !ok {
		t.Fatal("event did not retain the most recently updated run")
	}
	if got := state.WorkflowRuns["run-00"].Done; got != 1 {
		t.Fatalf("event done = %d, want 1", got)
	}
	if len(state.workflowRunEventOrder) != 1 || state.workflowRunEventOrder[0] != "run-00" {
		t.Fatalf("recent event order = %v, want [run-00]", state.workflowRunEventOrder)
	}

	state.applyStatusResponse(&StatusResponse{SessionID: state.SessionID, WorkflowRuns: progress})
	if _, ok := state.WorkflowRuns["run-00"]; !ok {
		t.Fatal("status snapshot evicted the most recently updated run")
	}
	if got := state.WorkflowRunOrder[len(state.WorkflowRunOrder)-1]; got != "run-00" {
		t.Fatalf("latest run order = %q, want run-00", got)
	}
	wantOrder := slices.Clone(state.WorkflowRunOrder)
	for range 32 {
		state.applyStatusResponse(&StatusResponse{SessionID: state.SessionID, WorkflowRuns: progress})
		if _, ok := state.WorkflowRuns["run-00"]; !ok {
			t.Fatal("unchanged status snapshot evicted the most recently updated run")
		}
		if !slices.Equal(state.WorkflowRunOrder, wantOrder) {
			t.Fatalf("unchanged status snapshot changed order to %v, want %v", state.WorkflowRunOrder, wantOrder)
		}
		if got := state.WorkflowRunsOmitted; got != 1 {
			t.Fatalf("unchanged status snapshot omitted = %d, want 1", got)
		}
	}
	if got := state.WorkflowRunsOmitted; got != 1 {
		t.Fatalf("omitted = %d, want 1", got)
	}

	state.applyStatusResponse(&StatusResponse{SessionID: "session-2", WorkflowRuns: progress})
	if _, ok := state.WorkflowRuns["run-00"]; ok {
		t.Fatal("session change inherited the previous session's recent ordering")
	}
	if len(state.workflowRunEventOrder) != 0 {
		t.Fatalf("session change retained event ordering: %v", state.workflowRunEventOrder)
	}
	if state.SessionID != "session-2" || state.WorkflowRunsOmitted != 1 {
		t.Fatalf("new session snapshot = %+v", state)
	}
}

func BenchmarkSnapshotWorkflowRunsLargeSnapshot(b *testing.B) {
	progress := make([]WorkflowRunProgress, 100_000)
	for i := range progress {
		progress[i] = WorkflowRunProgress{
			RunID:  fmt.Sprintf("run-%06d", i),
			Status: "succeeded",
		}
	}
	recentOrder := make([]string, maxWorkflowRunSnapshots)
	for i := range recentOrder {
		recentOrder[i] = progress[i].RunID
	}

	b.ReportAllocs()
	for b.Loop() {
		snapshotWorkflowRuns(progress, recentOrder)
	}
}

func TestWorkflowRunEventsEvictTerminalFirstAndMarkUnknownOmissions(t *testing.T) {
	state := ControlState{SessionID: "session"}
	apply := func(id, status string) {
		t.Helper()
		if !state.applyWorkflowRunChanged(&WorkflowRunChangedPayload{
			SessionID: "session",
			Progress:  WorkflowRunProgress{RunID: id, Status: status},
		}) {
			t.Fatalf("failed to apply run %q", id)
		}
	}
	for i := range maxWorkflowRunSnapshots {
		apply(fmt.Sprintf("run-%02d", i), "running")
	}
	apply("run-00", "succeeded")
	apply("run-new", "running")

	if len(state.WorkflowRuns) != maxWorkflowRunSnapshots {
		t.Fatalf("cached run count = %d, want %d", len(state.WorkflowRuns), maxWorkflowRunSnapshots)
	}
	if _, ok := state.WorkflowRuns["run-00"]; ok {
		t.Fatal("terminal run was retained ahead of active runs")
	}
	if _, ok := state.WorkflowRuns["run-01"]; !ok {
		t.Fatal("active run was evicted while a terminal run was available")
	}
	if _, ok := state.WorkflowRuns["run-new"]; !ok {
		t.Fatal("latest active run was not retained")
	}
	if !state.WorkflowRunsOmittedUnknown || state.WorkflowRunsOmitted != 0 {
		t.Fatalf("event overflow omission state = unknown:%v count:%d, want unknown/0", state.WorkflowRunsOmittedUnknown, state.WorkflowRunsOmitted)
	}
}

func TestWorkflowRunEventsPreserveRecencyWhenIncomingRunIsEvicted(t *testing.T) {
	state := ControlState{SessionID: "session"}
	progress := make([]WorkflowRunProgress, maxWorkflowRunSnapshots+2)
	for i := range progress {
		progress[i] = WorkflowRunProgress{RunID: fmt.Sprintf("run-%02d", i), Status: "running"}
	}
	apply := func(i int) {
		t.Helper()
		if !state.applyWorkflowRunChanged(&WorkflowRunChangedPayload{SessionID: state.SessionID, Progress: progress[i]}) {
			t.Fatalf("failed to apply run %q", progress[i].RunID)
		}
	}
	for i := range 3 {
		apply(i)
	}
	progress[0].Done = 1
	apply(0)
	for i := 3; i < len(progress); i++ {
		apply(i)
	}
	wantOrder := slices.Clone(state.WorkflowRunOrder)
	if len(wantOrder) != maxWorkflowRunSnapshots || wantOrder[0] != "run-00" {
		t.Fatalf("event order = %v, want a full cache starting with run-00", wantOrder)
	}

	// This terminal event cannot displace any of the retained active runs.
	progress[1].Status = "succeeded"
	apply(1)
	state.applyStatusResponse(&StatusResponse{SessionID: state.SessionID, WorkflowRuns: progress})
	if !slices.Equal(state.WorkflowRunOrder, wantOrder) {
		t.Fatalf("snapshot order after evicting incoming terminal run = %v, want %v", state.WorkflowRunOrder, wantOrder)
	}
}

func TestWorkflowRunEventsEvictOldestWhenAllRunsAreActive(t *testing.T) {
	state := ControlState{SessionID: "session"}
	for i := range maxWorkflowRunSnapshots + 1 {
		if !state.applyWorkflowRunChanged(&WorkflowRunChangedPayload{
			SessionID: "session",
			Progress:  WorkflowRunProgress{RunID: fmt.Sprintf("run-%02d", i), Status: "running"},
		}) {
			t.Fatalf("failed to apply run %d", i)
		}
	}

	if len(state.WorkflowRuns) != maxWorkflowRunSnapshots {
		t.Fatalf("cached run count = %d, want %d", len(state.WorkflowRuns), maxWorkflowRunSnapshots)
	}
	if _, ok := state.WorkflowRuns["run-00"]; ok {
		t.Fatal("oldest active run was retained ahead of newer active runs")
	}
	if _, ok := state.WorkflowRuns["run-32"]; !ok {
		t.Fatal("newest active run was not retained")
	}
	if !state.WorkflowRunsOmittedUnknown {
		t.Fatal("event overflow did not mark the omitted count unknown")
	}
}

func TestFormatBindingStatusReservesWorkflowBudgetAfterCoreState(t *testing.T) {
	runs := make(map[string]WorkflowRunProgress, maxWorkflowRunSnapshots)
	order := make([]string, 0, maxWorkflowRunSnapshots)
	for i := range maxWorkflowRunSnapshots {
		id := fmt.Sprintf("run-%02d", i)
		runs[id] = WorkflowRunProgress{RunID: id, Name: "deploy", Status: "running", Done: 1, Total: 3}
		order = append(order, id)
	}
	state := ControlState{
		SessionID:           "session-1",
		Busy:                true,
		Phase:               "executing",
		LastError:           "last failure",
		WorkflowRuns:        runs,
		WorkflowRunOrder:    order,
		WorkflowRunsOmitted: 5,
	}

	text := formatBindingStatus(nil, "", "", state)
	if got := utf8.RuneCountInString(text); got > maxNotificationRunes {
		t.Fatalf("status has %d runes, limit is %d", got, maxNotificationRunes)
	}
	for _, want := range []string{"Session: session-1", "Phase: executing", "Last error: last failure"} {
		if !strings.Contains(text, want) {
			t.Fatalf("status is missing core field %q: %q", want, text)
		}
	}
	firstWorkflow := strings.Index(text, "\nWorkflow ")
	lastError := strings.Index(text, "\n❌ Last error:")
	if firstWorkflow >= 0 && (lastError < 0 || firstWorkflow < lastError) {
		t.Fatalf("workflow projection appeared before core status: %q", text)
	}
	shown := strings.Count(text, "\nWorkflow ")
	wantOmitted := fmt.Sprintf("%d more workflow runs not shown.", state.WorkflowRunsOmitted+len(runs)-shown)
	if !strings.Contains(text, wantOmitted) {
		t.Fatalf("status missing exact omission notice %q: %q", wantOmitted, text)
	}
}

func TestFormatBindingStatusReservesCoreFieldsAndOmissionFooter(t *testing.T) {
	state := ControlState{
		SessionID: "session-1",
		Busy:      true,
		Phase:     "executing",
	}
	base := formatBindingStatus(nil, "", "", state)
	lastErrorPrefix := "\n❌ Last error: "
	availableForError := maxNotificationRunes - utf8.RuneCountInString(base) - utf8.RuneCountInString(lastErrorPrefix) - 5
	state.LastError = strings.Repeat("E", availableForError)
	state.WorkflowRuns = map[string]WorkflowRunProgress{
		"run-1": {RunID: "run-1", Name: "deploy", Status: "running", Total: 1},
	}
	state.WorkflowRunOrder = []string{"run-1"}

	text := formatBindingStatus(nil, "", "", state)
	if got := utf8.RuneCountInString(text); got > maxNotificationRunes {
		t.Fatalf("status has %d runes, limit is %d", got, maxNotificationRunes)
	}
	for _, want := range []string{"Session: session-1", "Phase: executing", "Last error: "} {
		if !strings.Contains(text, want) {
			t.Fatalf("status is missing core field %q", want)
		}
	}
	if !strings.Contains(text, "Last error: "+state.LastError) {
		t.Fatalf("workflow footer truncated the last error: got %d of %d error runes", strings.Count(text, "E"), len(state.LastError))
	}
	if strings.Contains(text, "workflow runs not shown.") {
		t.Fatalf("footer exceeded remaining budget but was shown: %q", text)
	}
	if strings.Contains(text, "\nWorkflow ") {
		t.Fatalf("workflow row used space reserved by core fields: %q", text)
	}
}

func TestFormatBindingStatusReservesWorkflowOmissionFooter(t *testing.T) {
	for _, tc := range []struct {
		name       string
		unknown    bool
		wantFooter string
	}{
		{name: "exact count", wantFooter: "6 more workflow runs not shown."},
		{name: "unknown count", unknown: true, wantFooter: "Additional workflow runs are omitted."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := ControlState{
				SessionID: "session-1",
				Busy:      true,
				Phase:     "executing",
				PausedInputs: &PausedInputs{
					PendingInputCount: 1,
					Inputs: []PausedInputSummary{{
						InputID:     "input-1",
						OwnerTaskID: "task-1",
						Preview:     "Continue the deployment",
					}},
				},
			}
			base := formatBindingStatus(nil, "", "", state)
			lastErrorPrefix := "\n❌ Last error: "
			footer := workflowRunOmittedFooter(tc.unknown, 6)
			availableForError := maxNotificationRunes - utf8.RuneCountInString(base) -
				utf8.RuneCountInString(lastErrorPrefix) - utf8.RuneCountInString(footer) - 5
			state.LastError = strings.Repeat("E", availableForError)
			state.WorkflowRuns = map[string]WorkflowRunProgress{
				"run-1": {RunID: "run-1", Name: "deploy", Status: "running", Total: 1},
			}
			state.WorkflowRunOrder = []string{"run-1"}
			state.WorkflowRunsOmitted = 5
			state.WorkflowRunsOmittedUnknown = tc.unknown

			text := formatBindingStatus(nil, "", "", state)
			if got := utf8.RuneCountInString(text); got > maxNotificationRunes {
				t.Fatalf("status has %d runes, limit is %d", got, maxNotificationRunes)
			}
			for _, want := range []string{"Session: session-1", "Phase: executing", "Last error: ", tc.wantFooter, "Pending inputs: 1"} {
				if !strings.Contains(text, want) {
					t.Fatalf("status is missing %q: %q", want, text)
				}
			}
			if !strings.Contains(text, "Last error: "+state.LastError) {
				t.Fatalf("workflow footer truncated the last error: got %d of %d error runes", strings.Count(text, "E"), len(state.LastError))
			}
		})
	}
}

func TestFormatBindingStatusUsesUnknownWorkflowOmissionNotice(t *testing.T) {
	state := ControlState{
		SessionID:                  "session-1",
		WorkflowRuns:               map[string]WorkflowRunProgress{"run-1": {RunID: "run-1", Status: "running"}},
		WorkflowRunOrder:           []string{"run-1"},
		WorkflowRunsOmittedUnknown: true,
	}
	text := formatBindingStatus(nil, "", "", state)
	if !strings.Contains(text, "Additional workflow runs are omitted.") {
		t.Fatalf("status missing unknown omission notice: %q", text)
	}
	if strings.Contains(text, "more workflow runs not shown") {
		t.Fatalf("status showed an exact count for unknown omissions: %q", text)
	}
}

func TestWorkflowRunTerminalMatchesChordRunStatuses(t *testing.T) {
	for status, want := range map[string]bool{
		"succeeded":       true,
		"partial_failure": true,
		"failed":          true,
		"cancelled":       true,
		"running":         false,
		"cancelling":      false,
		"":                false,
	} {
		if got := workflowRunTerminal(status); got != want {
			t.Errorf("workflowRunTerminal(%q) = %v, want %v", status, got, want)
		}
	}
}
