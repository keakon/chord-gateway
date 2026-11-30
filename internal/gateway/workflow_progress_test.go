package gateway

import (
	"fmt"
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

	runs, order, omitted := snapshotWorkflowRuns(progress)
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

	runs, order, omitted := snapshotWorkflowRuns(progress)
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

func TestFormatBindingStatusKeepsCoreFieldsWhenWorkflowBudgetIsInsufficient(t *testing.T) {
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
	for _, want := range []string{"Session: session-1", "Phase: executing", "Last error: " + state.LastError} {
		if !strings.Contains(text, want) {
			t.Fatalf("status is missing core field %q", want)
		}
	}
	if strings.Contains(text, "\nWorkflow ") {
		t.Fatalf("workflow row used space reserved by core fields: %q", text)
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
