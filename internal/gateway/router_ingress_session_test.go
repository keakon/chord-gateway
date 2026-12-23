package gateway

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/keakon/chord-gateway/internal/im"
)

// A busy process is mid-turn: /new and /resume must refuse before the
// route-change barrier and before any replacement, the same fast path the
// legacy console dispatch takes.
func TestIngressSessionChangeRejectsBusyProcessBeforeReplacing(t *testing.T) {
	cfg := testConfig()
	cfg.Workspaces[0].Path = t.TempDir()
	binary := filepath.Join(t.TempDir(), "chord")
	script := "#!/bin/sh\nprintf '%s\\n' '{\"type\":\"ready\",\"payload\":{\"session_id\":\"session\",\"runtime_id\":\"runtime\",\"session_epoch\":1}}'\nwhile IFS= read -r line; do :; done\n"
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg.ChordPath = binary
	mgr := newTestChordManager(cfg)
	mgr.pins = newSessionPinStore(t.TempDir())
	defer mgr.StopAll(time.Second)
	r := &NotificationRouter{mgr: mgr}
	key := (processKey{workspaceID: "test", imType: "wechat", chatID: "chat"}).String()
	p, _, result := r.startIngressCommandProcess(t.Context(), key, &im.IngressControlTarget{})
	if result.State != "" || p == nil {
		t.Fatal(p, result)
	}
	if got := mgr.pins.Get(pinKeyForBinding(key)); got != "session" {
		t.Fatalf("ready pin = %q, want the spawned session", got)
	}
	p.mu.Lock()
	p.state.Busy = true
	p.mu.Unlock()
	msg := im.IncomingMessage{IMType: "wechat", ChatID: "chat"}
	msg.SetAdmissionTicket(&im.AdmissionTicket{Identity: im.ChatIdentity{Platform: "wechat", AccountID: "bot", ChatID: "chat"}})
	got := r.dispatchIngressSession(t.Context(), msg, key, im.IMCommand{Type: "new"}, nil)
	if got.State != "rejected" || got.Reason != "session_change_busy" {
		t.Fatalf("result = %+v, want a busy refusal", got)
	}
	if mgr.GetProcessForKey(key) != p || mgr.pins.Get(pinKeyForBinding(key)) != "session" {
		t.Fatal("busy refusal replaced the process or dropped the pin")
	}
}

func TestSessionChangeRejectReasonDistinguishesRefusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"busy", errProcessBusy, "session_change_busy"},
		{"wrapped busy", fmt.Errorf("replace: %w", errProcessBusy), "session_change_busy"},
		{"transfer in progress", ErrSessionTransferred, "session_transferred"},
		{"unresolved inputs", errUnresolvedInputs, "undelivered_inputs"},
		{"input status unknown", errInputStatusUnknown, "undelivered_inputs"},
		{"shutting down", ErrManagerShuttingDown, "session_change_failed"},
		{"spawn failure", errors.New("exit status 42"), "session_change_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sessionChangeRejectReason(tc.err); got != tc.want {
				t.Fatalf("reason = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestIngressStaleTransferStatusAllowsExplicitReplacement(t *testing.T) {
	for _, tc := range []struct {
		name    string
		command string
	}{
		{name: "new", command: "/new"},
		{name: "resume", command: "/resume replacement"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, msg, key := ingressTakeoverFixture(t)
			s := startTakeoverIngress(t, r, msg)
			record := takeoverTestRecord("draining")
			record.Direction = "incoming"
			record.Status.TargetKind = "gateway"
			record.Status.Workspace = r.getConfig().Workspaces[0].Path
			record.Status.PendingInputs = 1
			record.Status.Blockers = []TransferBlocker{{OwnerTaskID: "main", Type: "llm", Description: "execution is still running"}}
			record.Status.BlockerCount = len(record.Status.Blockers)
			if err := r.mgr.transfers.update(key, &record, ""); err != nil {
				t.Fatal(err)
			}
			r.mgr.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
				if req.Action != "status" {
					t.Fatalf("takeover action = %q, want status", req.Action)
				}
				return TransferStatus{
					TransferID: req.TransferID,
					SessionID:  req.SessionID,
					Workspace:  req.Workspace,
					State:      "status_unknown",
					ErrorCode:  "status_unknown",
					Message:    "session directory is unavailable",
				}, errors.New("status_unknown: session directory is unavailable")
			}

			status := dispatchTakeoverInput(t, s, msg, "status-stale", "/takeover status", im.IngressCompleted)
			if status.Reason != "" {
				t.Fatalf("status result = %+v, want completed status without an ingress error", status)
			}
			guard, ok, err := r.mgr.transfers.Get(key)
			if err != nil || !ok {
				t.Fatalf("transfer guard = %+v, ok=%v, err=%v", guard, ok, err)
			}
			if guard.Status.State != "status_unknown" ||
				guard.Status.TargetKind != record.Status.TargetKind ||
				guard.Status.TargetInstanceID != record.Status.TargetInstanceID ||
				guard.Status.PendingInputs != record.Status.PendingInputs ||
				guard.Status.BlockerCount != record.Status.BlockerCount {
				t.Fatalf("status_unknown did not preserve transfer evidence: %+v", guard.Status)
			}
			afterStatus, routeErr := s.store.GetRoute(msg.AdmissionTicket().Identity)
			if routeErr != nil || afterStatus.Phase != "active" {
				t.Fatalf("route after status_unknown = %+v, err=%v", afterStatus, routeErr)
			}

			fake := makeFakeChordBinary(t, "ready:replacement")
			cfg := *r.mgr.Config()
			cfg.ChordPath = fake
			r.mgr.store.snapshot.Store(&cfg)
			dispatchTakeoverInput(t, s, msg, "replace-after-stale-status", tc.command, im.IngressCompleted)
			if _, ok, err := r.mgr.transfers.Get(key); err != nil || ok {
				t.Fatalf("explicit %s did not clear stale transfer guard: ok=%v err=%v", tc.command, ok, err)
			}
			route, routeErr := s.store.GetRoute(msg.AdmissionTicket().Identity)
			if routeErr != nil || route.Phase != "active" || route.SessionID != "replacement" {
				t.Fatalf("route after explicit %s = %+v, err=%v", tc.command, route, routeErr)
			}
		})
	}
}

func TestIngressTakeoverStartUnknownAllowsExplicitReplacement(t *testing.T) {
	for _, command := range []string{"/new", "/resume replacement"} {
		t.Run(command, func(t *testing.T) {
			r, msg, key := ingressTakeoverFixture(t)
			s := startTakeoverIngress(t, r, msg)
			r.mgr.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
				switch req.Action {
				case transferStatePreflight:
					return TransferStatus{
						TransferID:         req.TransferID,
						SessionID:          req.SessionID,
						SourceRuntimeID:    "source",
						SourceSessionEpoch: 2,
						Workspace:          req.Workspace,
						TargetKind:         "gateway",
						TargetInstanceID:   req.TargetInstanceID,
						State:              req.Action,
					}, nil
				case "start":
					return TransferStatus{
						TransferID: req.TransferID,
						SessionID:  req.SessionID,
						Workspace:  req.Workspace,
						State:      "status_unknown",
						ErrorCode:  "status_unknown",
						Message:    "session directory is unavailable",
					}, errors.New("status_unknown: session directory is unavailable")
				default:
					t.Fatalf("unexpected takeover action %q", req.Action)
					return TransferStatus{}, nil
				}
			}
			start := dispatchTakeoverInput(t, s, msg, "start-unknown", "/takeover session", im.IngressUnknown)
			if start.Reason != "takeover_outcome_unknown" {
				t.Fatalf("start reason = %q, want takeover_outcome_unknown", start.Reason)
			}
			guard, ok, err := r.mgr.transfers.Get(key)
			if err != nil || !ok || guard.Status.State != "status_unknown" || guard.Status.TargetKind != "gateway" || guard.Status.SourceRuntimeID != "source" {
				t.Fatalf("start status_unknown guard = %+v, ok=%v, err=%v", guard, ok, err)
			}

			fake := makeFakeChordBinary(t, "ready:replacement")
			cfg := *r.mgr.Config()
			cfg.ChordPath = fake
			r.mgr.store.snapshot.Store(&cfg)
			dispatchTakeoverInput(t, s, msg, "replace-after-start-unknown", command, im.IngressCompleted)
			if _, ok, err := r.mgr.transfers.Get(key); err != nil || ok {
				t.Fatalf("explicit %s did not clear transfer guard: ok=%v err=%v", command, ok, err)
			}
			route, routeErr := s.store.GetRoute(msg.AdmissionTicket().Identity)
			if routeErr != nil || route.Phase != "active" || route.SessionID != "replacement" {
				t.Fatalf("route after explicit %s = %+v, err=%v", command, route, routeErr)
			}
			settled, _ := s.store.Get(start.RecordID)
			if settled.State != im.IngressQuarantined || settled.Reason != "transfer_replaced" {
				t.Fatalf("start control record was not superseded: %+v", settled)
			}
		})
	}
}

// An explicit session change outranks an incoming transfer that still waits
// on its source. The start observer must not restore the abandoned transfer
// over the replacement after the source releases.
func TestIngressSessionChangeAbandonsPendingIncomingTransfer(t *testing.T) {
	for _, command := range []string{"/new", "/resume replacement"} {
		t.Run(strings.TrimPrefix(command, "/"), func(t *testing.T) {
			r, msg, key := ingressTakeoverFixture(t)
			s := startTakeoverIngress(t, r, msg)
			var queries atomic.Int32
			var released atomic.Bool
			r.mgr.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
				status := TransferStatus{TransferID: req.TransferID, SessionID: req.SessionID, SourceRuntimeID: "source", SourceSessionEpoch: 2, Workspace: req.Workspace, TargetKind: "gateway", TargetInstanceID: req.TargetInstanceID, State: "draining"}
				switch req.Action {
				case transferStatePreflight:
					status.State = req.Action
				case "status":
					queries.Add(1)
					if released.Load() {
						status.State, status.CheckpointID = "released", "checkpoint-sample"
					}
				}
				return status, nil
			}
			dispatchTakeoverInput(t, s, msg, "start-pending", "/takeover session", im.IngressSubmitted)
			waitIngressCondition(t, func() bool { return queries.Load() >= 1 })

			fake := makeFakeChordBinary(t, "ready:replacement")
			cfg := *r.mgr.Config()
			cfg.ChordPath = fake
			r.mgr.store.snapshot.Store(&cfg)
			dispatchTakeoverInput(t, s, msg, "replace-pending", command, im.IngressCompleted)
			replacement := r.mgr.GetProcessForKey(key)
			if _, ok, err := r.mgr.transfers.Get(key); err != nil || ok || replacement == nil {
				t.Fatalf("explicit %s did not abandon the pending transfer: ok=%v err=%v process=%v", command, ok, err, replacement)
			}
			route, err := s.store.GetRoute(msg.AdmissionTicket().Identity)
			if err != nil || route.Phase != "active" || route.SessionID != "replacement" {
				t.Fatalf("route after explicit %s = %+v, err=%v", command, route, err)
			}

			released.Store(true)
			time.Sleep(1500 * time.Millisecond)
			if r.mgr.GetProcessForKey(key) != replacement || r.mgr.transferBlocked(key) || ingressTakeoverNotice(r, "State: activated") {
				t.Fatal("abandoned transfer was restored over the replacement")
			}
		})
	}
}

// A busy source draining an outgoing transfer is stopped like an exit by an
// explicit session change instead of refusing it as an ordinary busy turn.
func TestIngressSessionChangeStopsDrainingOutgoingSource(t *testing.T) {
	r, msg, key := ingressTakeoverFixture(t)
	s := startTakeoverIngress(t, r, msg)
	t.Cleanup(func() { r.mgr.StopAll(time.Second) })
	cfg := *r.mgr.Config()
	cfg.ChordPath = makeFakeChordBinary(t, "ready:session-1")
	r.mgr.store.snapshot.Store(&cfg)
	source, err := r.mgr.GetOrSpawnForKey(key)
	if err != nil {
		t.Fatal(err)
	}
	waitIngressCondition(t, func() bool { return source.InputReceiptIdentity().SessionID == "session-1" })
	record := takeoverTestRecord("draining")
	record.Status.SessionID, record.Status.Workspace = "session-1", r.getConfig().Workspaces[0].Path
	source.mu.Lock()
	status := record.Status
	source.transfer, source.state.Transfer, source.state.Busy = &status, &status, true
	record.BindingInstanceID = source.bindingInstanceID
	source.mu.Unlock()
	if err := r.mgr.transfers.update(key, &record, ""); err != nil {
		t.Fatal(err)
	}

	cfg.ChordPath = makeFakeChordBinary(t, "ready:replacement")
	r.mgr.store.snapshot.Store(&cfg)
	dispatchTakeoverInput(t, s, msg, "replace-draining-source", "/new", im.IngressCompleted)
	replacement := r.mgr.GetProcessForKey(key)
	if replacement == nil || replacement == source || source.Alive() || r.mgr.transferBlocked(key) {
		t.Fatal("explicit /new did not stop the draining source and reopen the binding")
	}
	route, err := s.store.GetRoute(msg.AdmissionTicket().Identity)
	if err != nil || route.Phase != "active" || route.SessionID != "replacement" {
		t.Fatalf("route after /new = %+v, err=%v", route, err)
	}
}

func TestIngressCapturedTransferReplacement(t *testing.T) {
	for _, command := range []string{"/resume replacement", "/new"} {
		t.Run(command, func(t *testing.T) {
			r, msg, key := ingressTakeoverFixture(t)
			fake := makeFakeChordBinary(t, "ready:replacement")
			cfg := *r.mgr.Config()
			cfg.ChordPath = fake
			r.mgr.store.snapshot.Store(&cfg)
			t.Cleanup(func() { r.mgr.StopAll(time.Second) })
			s := startTakeoverIngress(t, r, msg)
			record := takeoverTestRecord("status_unknown")
			record.Interrupted = true
			if command == "/new" {
				record.Direction, record.Status = "incoming", takeoverTestRecord("restoring").Status
			}
			if err := r.mgr.transfers.update(key, &record, ""); err != nil {
				t.Fatal(err)
			}
			id := msg.AdmissionTicket().Identity
			before, _ := s.store.GetRoute(id)
			var prior string
			if command == "/new" {
				prior = seedTakeoverUnknown(t, s.store, msg, "unconfirmed", record.Status.TransferID, before.AuthorizationDigest, "target_activation_unconfirmed")
			}
			dispatchTakeoverInput(t, s, msg, "replace", command, im.IngressCompleted)
			after, err := s.store.GetRoute(id)
			if err != nil || after.Phase != "active" || before.Revision == after.Revision || after.SessionID != "replacement" || r.mgr.transferBlocked(key) {
				t.Fatalf("replacement not published: before=%+v after=%+v err=%v", before, after, err)
			}
			if prior != "" {
				got, _ := s.store.Get(prior)
				if got.State != im.IngressQuarantined || got.Reason != "transfer_replaced" {
					t.Fatalf("old activation was not superseded: %+v", got)
				}
			}
		})
	}
}

// A failed explicit replacement keeps the transfer guard, but its route change
// already took the barrier from the previous owner. Leaving the route changing
// would refuse every later task as retryable with nobody left to settle it.
func TestIngressSessionReplacementFailureKeepsGuardAndOpensRoute(t *testing.T) {
	r, msg, key := ingressTakeoverFixture(t)
	s := startTakeoverIngress(t, r, msg)
	record := takeoverTestRecord("draining")
	record.Direction, record.Status.TargetKind = "incoming", "gateway"
	record.Status.Workspace = r.getConfig().Workspaces[0].Path
	if err := r.mgr.transfers.update(key, &record, ""); err != nil {
		t.Fatal(err)
	}
	id := msg.AdmissionTicket().Identity
	if _, err := s.store.BeginRouteChange(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	dispatchTakeoverInput(t, s, msg, "replace-pending", "/new", im.IngressRejected)
	route, err := s.store.GetRoute(id)
	if err != nil || route.Phase != "active" || !r.mgr.transferBlocked(key) {
		t.Fatalf("failed replacement left route=%+v err=%v guard=%v", route, err, r.mgr.transferBlocked(key))
	}
	task := msg
	task.MessageID, task.Text = "task-after-failed-replacement", "Continue the work."
	if accepted := s.Accept(t.Context(), im.IngressEnvelope{Message: task}); accepted.Disposition != im.ReceiveAccepted {
		t.Fatalf("task after failed replacement was not accepted: %+v", accepted)
	}
	waitIngressCondition(t, func() bool {
		got, err := s.store.lookupCommittedBusiness(task.IMType, task.AccountID, task.MessageID)
		return err == nil && got.State == im.IngressQuarantined && got.Reason == "transfer_guard"
	})
}

func TestIngressCapturedTransferCannotFollowReplacement(t *testing.T) {
	for _, command := range []string{"/resume replacement", "/new", "/status"} {
		t.Run(command, func(t *testing.T) {
			r, msg, key := ingressTakeoverFixture(t)
			record := takeoverTestRecord("status_unknown")
			if err := r.mgr.transfers.update(key, &record, ""); err != nil {
				t.Fatal(err)
			}
			msg.Text = command
			_, target := r.CaptureIngress(msg)
			original := record.Status.TransferID
			if target == nil || target.TransferID != original {
				t.Fatalf("missing captured identity: %+v", target)
			}
			record.Status.TransferID = "later-transfer"
			if err := r.mgr.transfers.replace(key, record, original); err != nil {
				t.Fatal(err)
			}
			before, _ := r.ingressStore.GetRoute(msg.AdmissionTicket().Identity)
			got := r.DispatchAccepted(t.Context(), msg, target)
			after, _ := r.ingressStore.GetRoute(msg.AdmissionTicket().Identity)
			if got.State != im.IngressRejected || before.Revision != after.Revision || !r.mgr.transferBlocked(key) || r.mgr.GetProcessForKey(key) != nil {
				t.Fatalf("stale command affected replacement: %+v route=%+v", got, after)
			}
		})
	}
}

func TestIngressRecoveryRejectsUnrelatedUnknown(t *testing.T) {
	r, msg, key := ingressTakeoverFixture(t)
	s := startTakeoverIngress(t, r, msg)
	record := takeoverTestRecord("status_unknown")
	if err := r.mgr.transfers.update(key, &record, ""); err != nil {
		t.Fatal(err)
	}
	route, _ := s.store.GetRoute(msg.AdmissionTicket().Identity)
	unrelated := seedTakeoverUnknown(t, s.store, msg, "unrelated", "other-transfer", route.AuthorizationDigest, "target_activation_unconfirmed")
	for _, command := range []string{"/status", "/new", "/resume replacement"} {
		rec := dispatchTakeoverInput(t, s, msg, command, command, im.IngressRejected)
		if rec.Reason != "route_outcome_unknown" {
			t.Fatal(command, rec.Reason)
		}
	}
	if rec, _ := s.store.Get(unrelated); rec.State != im.IngressUnknown || !r.mgr.transferBlocked(key) {
		t.Fatal("unrelated evidence discarded", rec)
	}
}

// The shared diagnostic renders its own text for a busy refusal, because the
// actionable step is cancelling the turn, not checking status.
func TestIngressDispatchDiagnosticExplainsBusySessionChange(t *testing.T) {
	r, code := pairedTestRouter(t)
	msg := im.IncomingMessage{IMType: "wechat", AccountID: "bot", ChatKind: "private", ChatID: "chat", SenderID: "owner", MessageID: "bind", Text: fmt.Sprintf("/bind %q %s", t.TempDir(), code)}
	if !dispatchPairingTest(r, msg) {
		t.Fatal("bind rejected")
	}
	adapter := r.currentAdapter().(*pairingTestAdapter)
	msg.MessageID, msg.Text = "new", "/new"
	ticket, ok := r.admission.Authorize(msg)
	if !ok {
		t.Fatal("authorization")
	}
	msg.SetAdmissionTicket(&ticket)
	r.enqueueIngressDispatchDiagnostic(msg, DispatchResult{"rejected", "session_change_busy"})
	waitIngressCondition(t, func() bool {
		adapter.mu.Lock()
		defer adapter.mu.Unlock()
		for _, text := range adapter.messages {
			if strings.Contains(text, "busy") {
				return true
			}
		}
		return false
	})
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	last := adapter.messages[len(adapter.messages)-1]
	if !strings.Contains(last, "busy") || !strings.Contains(last, "/cancel") {
		t.Fatalf("busy diagnostic = %q", last)
	}
}

func makeFailingChordBinary(t *testing.T, stderr string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "failing-chord.sh")
	script := "#!/bin/sh\nprintf '%s\\n' " + shellQuote(stderr) + " >&2\nexit 1\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// Chord refusing to open a session before readiness is a confirmed failure:
// the change is rejected at once with its category, and the binding returns
// to its previous session instead of keeping a pin that cannot start.
func TestIngressSessionChangeStartFailureRestoresPreviousSession(t *testing.T) {
	for _, tc := range []struct {
		name, stderr, reason, notice string
	}{
		{"missing", "Error: session missing not found or has no messages in the current project", "session_not_found", "was not found"},
		{"locked", "Error: session missing is already open in another Chord process (PID 42); close that process", "session_in_use", "another Chord process has it open"},
		{"restore", "Error: restore_failed: paused session: saved working directory is unavailable", "session_resume_failed", "saved environment"},
		{"other", "Error: unexpected startup failure", "session_start_failed", "could not start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, msg, key := ingressTakeoverFixture(t)
			s := startTakeoverIngress(t, r, msg)
			t.Cleanup(func() { r.mgr.StopAll(time.Second) })
			if err := r.mgr.pins.Set(pinKeyForBinding(key), "previous"); err != nil {
				t.Fatal(err)
			}
			cfg := *r.mgr.Config()
			cfg.ChordPath = makeFailingChordBinary(t, tc.stderr)
			r.mgr.store.snapshot.Store(&cfg)
			started := time.Now()
			got := dispatchTakeoverInput(t, s, msg, "resume-"+tc.name, "/resume missing", im.IngressRejected)
			if got.Reason != tc.reason || time.Since(started) > 10*time.Second {
				t.Fatalf("result = %+v after %v, want %s promptly", got, time.Since(started), tc.reason)
			}
			if pin := r.mgr.pins.Get(pinKeyForBinding(key)); pin != "previous" || r.mgr.GetProcessForKey(key) != nil {
				t.Fatalf("failed resume kept pin=%q process=%v", pin, r.mgr.GetProcessForKey(key))
			}
			route, err := s.store.GetRoute(msg.AdmissionTicket().Identity)
			if err != nil || route.Phase != "active" || route.SessionID != "previous" {
				t.Fatalf("route after failed resume = %+v, err=%v", route, err)
			}
			waitIngressCondition(t, func() bool { return ingressTakeoverNotice(r, tc.notice) })
		})
	}
}

// Held inputs from a paused restore stay in their session. An explicit /new
// moves the binding on and tells the user how to return to them.
func TestIngressNewLeavesHeldInputsInPreviousSession(t *testing.T) {
	r, msg, key := ingressTakeoverFixture(t)
	s := startTakeoverIngress(t, r, msg)
	t.Cleanup(func() { r.mgr.StopAll(time.Second) })
	cfg := *r.mgr.Config()
	cfg.ChordPath = makeFakeChordBinary(t, "ready:session-1")
	r.mgr.store.snapshot.Store(&cfg)
	if err := r.mgr.pins.Set(pinKeyForBinding(key), "session-1"); err != nil {
		t.Fatal(err)
	}
	old, err := r.mgr.GetOrSpawnForKey(key)
	if err != nil {
		t.Fatal(err)
	}
	waitIngressCondition(t, func() bool { return old.InputReceiptIdentity().SessionID == "session-1" })
	old.mu.Lock()
	old.state.PausedInputs = testPausedInputs()
	old.mu.Unlock()

	cfg.ChordPath = makeReadyChordBinary(t, "fresh")
	r.mgr.store.snapshot.Store(&cfg)
	dispatchTakeoverInput(t, s, msg, "new-over-held", "/new", im.IngressCompleted)
	if r.mgr.pins.Get(pinKeyForBinding(key)) != "fresh" || old.Alive() {
		t.Fatalf("held inputs blocked /new: pin=%q", r.mgr.pins.Get(pinKeyForBinding(key)))
	}
	waitIngressCondition(t, func() bool { return ingressTakeoverNotice(r, "Queued inputs stay in the previous session session-1") })
}

// makeReadyChordBinary reports a full runtime identity, as Chord does, so the
// session counts as ready for ingress controls.
func makeReadyChordBinary(t *testing.T, session string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ready-chord.sh")
	ready := fmt.Sprintf(`{"type":"ready","payload":{"session_id":%q,"runtime_id":"runtime-%s","session_epoch":1}}`, session, session)
	script := "#!/bin/sh\nprintf '%s\\n' " + shellQuote(ready) + "\nwhile IFS= read -r line; do :; done\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}
