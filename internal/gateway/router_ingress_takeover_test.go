package gateway

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/keakon/chord-gateway/internal/im"
)

func TestIngressTakeoverStartUsesAuthoritativeResult(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		t.Run(map[bool]string{false: "submitted", true: "unknown"}[unknown], func(t *testing.T) {
			cfg := testConfig()
			cfg.Workspaces[0].Path = t.TempDir()
			m := newTestChordManager(cfg)
			m.transfers = newSessionTransferStore(t.TempDir())
			r := NewNotificationRouter(m)
			t.Cleanup(r.Close)
			r.ingressStore = testIngressStore(t)
			identity := im.ChatIdentity{Platform: "wechat", AccountID: "bot", ChatID: "chat"}
			before, err := r.ingressStore.EnsureRoute(context.Background(), identity, "digest", "test", "")
			if err != nil {
				t.Fatal(err)
			}
			key := (processKey{workspaceID: "test", imType: "wechat", chatID: "chat"}).String()
			calls := 0
			var original TransferStatus
			m.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
				calls++
				if req.Action == transferStatePreflight {
					original = TransferStatus{TransferID: req.TransferID, SessionID: req.SessionID, SourceRuntimeID: "source", SourceSessionEpoch: 3, Workspace: cfg.Workspaces[0].Path, TargetKind: "gateway", TargetInstanceID: req.TargetInstanceID, State: transferStatePreflight}
					return original, nil
				}
				guard, ok, err := m.transfers.Get(key)
				if err != nil || !ok || !sameTransferIdentity(guard.Status, original) {
					t.Fatal("mutating start lacked frozen durable source guard")
				}
				if unknown {
					return TransferStatus{}, errors.New("disconnected")
				}
				status := original
				status.State = "draining"
				return status, nil
			}
			msg := im.IncomingMessage{IMType: "wechat", ChatID: "chat"}
			msg.SetAdmissionTicket(&im.AdmissionTicket{Identity: im.ChatIdentity{Platform: "wechat", AccountID: "bot", ChatID: "chat"}})
			result := r.dispatchIngressTakeover(context.Background(), msg, key, im.IMCommand{Type: "takeover", Action: "start", SessionID: "session", Timeout: new(time.Duration)}, nil)
			want := im.IngressSubmitted
			if unknown {
				want = im.IngressUnknown
			}
			after, err := r.ingressStore.GetRoute(identity)
			if err != nil {
				t.Fatal(err)
			}
			if after.Revision == before.Revision {
				t.Fatalf("transfer did not retain changed revision: %+v", after)
			}
			if after.Phase != "active" {
				t.Fatalf("a transfer with no observer must settle the route: %+v", after)
			}
			if result.State != want || calls != 2 || !m.transferBlocked(key) {
				t.Fatalf("result=%+v calls=%d", result, calls)
			}
		})
	}
}

// A binding that handed its session to another runtime stays blocked on purpose,
// but an explicit takeover has to be able to ask that runtime for the session
// back. Before superseding, a finished guard refused /takeover forever while
// /new and /resume could not clear it either: the new owner still held the
// session lock, so the chat had no way back in.
func TestIngressTakeoverSupersedePolicy(t *testing.T) {
	for _, tc := range []struct {
		name      string
		state     string
		direction string
		reason    string
	}{
		{name: "released outgoing guard", state: "released", direction: "outgoing"},
		{name: "saved outgoing guard", state: "saved", direction: "outgoing"},
		{name: "draining outgoing guard", state: "draining", direction: "outgoing", reason: "target_not_ready"},
		{name: "incoming guard", state: "waiting_source", direction: "incoming", reason: "target_not_ready"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.Workspaces[0].Path = t.TempDir()
			m := newTestChordManager(cfg)
			m.transfers = newSessionTransferStore(t.TempDir())
			r := NewNotificationRouter(m)
			t.Cleanup(r.Close)
			r.ingressStore = testIngressStore(t)
			identity := im.ChatIdentity{Platform: "wechat", AccountID: "bot", ChatID: "chat"}
			if _, err := r.ingressStore.EnsureRoute(context.Background(), identity, "digest", "test", ""); err != nil {
				t.Fatal(err)
			}
			key := (processKey{workspaceID: "test", imType: "wechat", chatID: "chat"}).String()
			finished := takeoverTestRecord(tc.state)
			finished.Direction = tc.direction
			finished.Interrupted = true
			finished.Status.StartedAt = "2026-01-01T00:00:00Z"
			if err := m.transfers.update(key, &finished, ""); err != nil {
				t.Fatal(err)
			}
			calls := 0
			var preflight TransferStatus
			m.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
				calls++
				if req.Action == transferStatePreflight {
					preflight = TransferStatus{TransferID: req.TransferID, SessionID: req.SessionID, SourceRuntimeID: "source", SourceSessionEpoch: 3, Workspace: cfg.Workspaces[0].Path, TargetKind: "gateway", TargetInstanceID: req.TargetInstanceID, State: transferStatePreflight}
					return preflight, nil
				}
				status := preflight
				status.State = "draining"
				return status, nil
			}
			msg := im.IncomingMessage{IMType: "wechat", ChatID: "chat"}
			msg.SetAdmissionTicket(&im.AdmissionTicket{Identity: identity})
			got := r.dispatchIngressTakeover(context.Background(), msg, key, im.IMCommand{Type: "takeover", Action: "start", SessionID: "session", Timeout: new(time.Duration)}, nil)
			if tc.reason != "" {
				if got.State != im.IngressRejected || got.Reason != tc.reason || calls != 0 {
					t.Fatalf("result=%+v calls=%d", got, calls)
				}
				if guard, ok, err := m.transfers.Get(key); err != nil || !ok || guard.Status.TransferID != finished.Status.TransferID {
					t.Fatalf("refused takeover changed the existing guard: %#v, %v", guard, err)
				}
				return
			}
			if got.State != im.IngressSubmitted || got.Reason != "transfer_pending" || calls != 2 {
				t.Fatalf("result=%+v calls=%d", got, calls)
			}
			guard, ok, err := m.transfers.Get(key)
			if err != nil || !ok {
				t.Fatalf("guard = %#v, %v", guard, err)
			}
			if guard.Direction != "incoming" || guard.Status.TransferID != preflight.TransferID || guard.Interrupted || guard.Status.StartedAt != "" {
				t.Fatalf("superseding guard inherited finished transfer evidence: %#v", guard)
			}
		})
	}
}

func TestIngressTakeoverPendingBlocksMutatingStart(t *testing.T) {
	cfg := testConfig()
	cfg.Workspaces[0].Path = t.TempDir()
	m := newTestChordManager(cfg)
	m.transfers = newSessionTransferStore(t.TempDir())
	r := NewNotificationRouter(m)
	t.Cleanup(r.Close)
	store := testIngressStore(t)
	r.ingressStore = store
	id := im.ChatIdentity{Platform: "wechat", AccountID: "bot", ChatID: "chat"}
	route, err := store.EnsureRoute(context.Background(), id, "digest", "test", "")
	if err != nil {
		t.Fatal(err)
	}
	mustAcceptIngress(t, store, IngressRecord{Platform: "wechat", AccountID: "bot", ChatID: "chat", SenderID: "owner", BusinessID: "input", Kind: "task", Text: "pending", RouteRevision: route.Revision, AuthorizationDigest: "digest", WorkspaceID: "test"})
	calls := 0
	m.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
		calls++
		if req.Action != transferStatePreflight {
			t.Fatal("mutating start passed pending barrier")
		}
		return TransferStatus{TransferID: req.TransferID, SessionID: req.SessionID, SourceRuntimeID: "source", SourceSessionEpoch: 3, Workspace: cfg.Workspaces[0].Path, TargetKind: "gateway", TargetInstanceID: req.TargetInstanceID, State: transferStatePreflight}, nil
	}
	key := (processKey{workspaceID: "test", imType: "wechat", chatID: "chat"}).String()
	msg := im.IncomingMessage{IMType: "wechat", ChatID: "chat"}
	msg.SetAdmissionTicket(&im.AdmissionTicket{Identity: id})
	got := r.dispatchIngressTakeover(context.Background(), msg, key, im.IMCommand{Type: "takeover", Action: "start", SessionID: "session"}, nil)
	if got.State != "rejected" || got.Reason != "undelivered_inputs" || calls != 1 || m.transferBlocked(key) {
		t.Fatalf("result=%+v calls=%d", got, calls)
	}
}

func TestIngressTakeoverStatusRejectsReplacementTransfer(t *testing.T) {
	m := newTestChordManager(testConfig())
	m.transfers = newSessionTransferStore(t.TempDir())
	r := NewNotificationRouter(m)
	t.Cleanup(r.Close)
	key := (processKey{workspaceID: "test", imType: "wechat", chatID: "chat"}).String()
	record := takeoverTestRecord("draining")
	if err := m.transfers.update(key, &record, ""); err != nil {
		t.Fatal(err)
	}
	m.takeoverCLI = func(context.Context, string, takeoverRequest) (TransferStatus, error) {
		t.Fatal("stale status queried replacement transfer")
		return TransferStatus{}, nil
	}
	msg := im.IncomingMessage{IMType: "wechat", ChatID: "chat"}
	msg.SetAdmissionTicket(&im.AdmissionTicket{Identity: im.ChatIdentity{Platform: "wechat", AccountID: "bot", ChatID: "chat"}})
	got := r.dispatchIngressTakeover(context.Background(), msg, key, im.IMCommand{Type: "takeover", Action: "status"}, &im.IngressControlTarget{TransferID: "old-transfer"})
	if got.State != "rejected" || got.Reason != "control_target_expired" {
		t.Fatal(got)
	}
}

// A takeover step that fails after the barrier is raised must settle the route.
// Otherwise the chat refuses every later task with route_changing forever, and
// WeChat never advances its polling batch past that message.
func TestIngressTakeoverAbandonedChangeSettlesRoute(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status TransferStatus
		err    error
	}{
		{name: "receipt identity mismatch", status: TransferStatus{}, err: nil},
		{name: "cli failure", status: TransferStatus{}, err: errors.New("disconnected")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.Workspaces[0].Path = t.TempDir()
			m := newTestChordManager(cfg)
			m.transfers = newSessionTransferStore(t.TempDir())
			r := NewNotificationRouter(m)
			t.Cleanup(r.Close)
			r.ingressStore = testIngressStore(t)
			identity := im.ChatIdentity{Platform: "wechat", AccountID: "bot", ChatID: "chat"}
			if _, err := r.ingressStore.EnsureRoute(context.Background(), identity, "digest", "test", ""); err != nil {
				t.Fatal(err)
			}
			key := (processKey{workspaceID: "test", imType: "wechat", chatID: "chat"}).String()
			var original TransferStatus
			m.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
				if req.Action == transferStatePreflight {
					original = TransferStatus{TransferID: req.TransferID, SessionID: req.SessionID, SourceRuntimeID: "source", SourceSessionEpoch: 3, Workspace: cfg.Workspaces[0].Path, TargetKind: "gateway", TargetInstanceID: req.TargetInstanceID, State: transferStatePreflight}
					return original, nil
				}
				return tc.status, tc.err
			}
			msg := im.IncomingMessage{IMType: "wechat", ChatID: "chat"}
			msg.SetAdmissionTicket(&im.AdmissionTicket{Identity: identity})
			if result := r.dispatchIngressTakeover(context.Background(), msg, key, im.IMCommand{Type: "takeover", Action: "start", SessionID: "session"}, nil); result.State != "unknown" {
				t.Fatalf("expected an unknown outcome, got %+v", result)
			}
			route, err := r.ingressStore.GetRoute(identity)
			if err != nil {
				t.Fatal(err)
			}
			if route.Phase != "active" {
				t.Fatalf("abandoned change left the route %q; it would refuse every later task", route.Phase)
			}
		})
	}
}

// Failing to persist the transfer guard happens after the barrier is raised, so
// the route must be settled on that exit too: the failure is reported as an
// unknown outcome and the chat must not keep refusing later tasks.
func TestIngressTakeoverGuardCommitFailureSettlesRoute(t *testing.T) {
	cfg := testConfig()
	cfg.Workspaces[0].Path = t.TempDir()
	m := newTestChordManager(cfg)
	m.transfers = newSessionTransferStore(t.TempDir())
	r := NewNotificationRouter(m)
	t.Cleanup(r.Close)
	r.ingressStore = testIngressStore(t)
	identity := im.ChatIdentity{Platform: "wechat", AccountID: "bot", ChatID: "chat"}
	if _, err := r.ingressStore.EnsureRoute(context.Background(), identity, "digest", "test", ""); err != nil {
		t.Fatal(err)
	}
	key := (processKey{workspaceID: "test", imType: "wechat", chatID: "chat"}).String()
	m.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
		return TransferStatus{TransferID: req.TransferID, SessionID: req.SessionID, SourceRuntimeID: "source", SourceSessionEpoch: 3, Workspace: cfg.Workspaces[0].Path, TargetKind: "gateway", TargetInstanceID: req.TargetInstanceID, State: transferStatePreflight}, nil
	}
	m.transfers.writer = func(string, []byte) error { return errors.New("disk full") }
	msg := im.IncomingMessage{IMType: "wechat", ChatID: "chat"}
	msg.SetAdmissionTicket(&im.AdmissionTicket{Identity: identity})
	result := r.dispatchIngressTakeover(context.Background(), msg, key, im.IMCommand{Type: "takeover", Action: "start", SessionID: "session"}, nil)
	if result.State != "unknown" || result.Reason != "transfer_guard_commit_unknown" {
		t.Fatalf("expected the guard commit failure to be reported, got %+v", result)
	}
	route, err := r.ingressStore.GetRoute(identity)
	if err != nil {
		t.Fatal(err)
	}
	if route.Phase != "active" {
		t.Fatalf("guard commit failure left the route %q; it would refuse every later task", route.Phase)
	}
}

func ingressTakeoverFixture(t *testing.T) (*NotificationRouter, im.IncomingMessage, string) {
	t.Helper()
	r, code := pairedTestRouter(t)
	msg := im.IncomingMessage{IMType: "wechat", AccountID: "bot", ChatKind: "private", ChatID: "chat", SenderID: "owner", MessageID: "bind", Text: fmt.Sprintf("/bind %q %s", t.TempDir(), code)}
	if !dispatchPairingTest(r, msg) {
		t.Fatal("bind rejected")
	}
	msg.MessageID, msg.Text = "start", "/takeover session"
	ticket, ok := r.admission.Authorize(msg)
	if !ok {
		t.Fatal("not authorized")
	}
	msg.SetAdmissionTicket(&ticket)
	r.ingressStore = testIngressStore(t)
	digest, workspace, session, err := r.ingressRouteIdentity(ticket.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.ingressStore.EnsureRoute(t.Context(), ticket.Identity, digest, workspace, session); err != nil {
		t.Fatal(err)
	}
	key := (processKey{workspaceID: workspace, imType: msg.IMType, chatID: msg.ChatID}).String()
	return r, msg, key
}

func ingressTakeoverNotice(r *NotificationRouter, text string) bool {
	a := r.currentAdapter().(*pairingTestAdapter)
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, message := range a.messages {
		if strings.Contains(message, text) {
			return true
		}
	}
	return false
}

func installIngressPausedTarget(m *ChordManager, key string, status TransferStatus) {
	ready := make(chan struct{})
	close(ready)
	p := &ChordProcess{key: key, cmd: &exec.Cmd{Process: &os.Process{}}, stdin: &ingressTestWriter{}, workspacePath: status.Workspace, bindingInstanceID: status.TargetInstanceID, restoringTransferID: status.TransferID, runtimeID: "target", readyPaused: true, readySignal: ready, state: ControlState{SessionID: status.SessionID, PausedInputs: &PausedInputs{Paused: true}}}
	m.mu.Lock()
	m.procs[key] = p
	m.mu.Unlock()
}

func TestIngressTakeoverExplicitRecovery(t *testing.T) {
	for _, scenario := range []string{"lost_start_receipt", "unrelated_unknown", "zero_budget_released", "service_shutdown"} {
		t.Run(scenario, func(t *testing.T) {
			r, msg, key := ingressTakeoverFixture(t)
			service := NewIngressService(r.ingressStore, r)
			if err := service.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(service.Close)
			if err := service.PrepareAccount(t.Context(), msg.IMType, msg.AccountID); err != nil {
				t.Fatal(err)
			}
			var starts, queries atomic.Int32
			var status TransferStatus
			inQuery := make(chan struct{})
			r.mgr.takeoverCLI = func(ctx context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
				switch req.Action {
				case transferStatePreflight:
					status = TransferStatus{TransferID: req.TransferID, SessionID: req.SessionID, TargetInstanceID: req.TargetInstanceID, SourceRuntimeID: "source", SourceSessionEpoch: 2, Workspace: req.Workspace, TargetKind: "gateway", State: req.Action}
					return status, nil
				case "start":
					starts.Add(1)
					if scenario == "zero_budget_released" {
						status.State = "released"
						return status, nil
					}
					if scenario == "service_shutdown" {
						status.State = "draining"
						return status, nil
					}
					return TransferStatus{}, errors.New("disconnected")
				case "status":
					queries.Add(1)
					if scenario == "service_shutdown" {
						close(inQuery)
						<-ctx.Done()
						return TransferStatus{}, ctx.Err()
					}
					status.State = "released"
					return status, nil
				default:
					return TransferStatus{}, errors.New("unexpected CLI action")
				}
			}
			dispatch := func(id, text string, want im.IngressState) IngressRecord {
				t.Helper()
				msg.MessageID, msg.Text = id, text
				accepted := service.Accept(t.Context(), im.IngressEnvelope{Message: msg})
				if accepted.Disposition != im.ReceiveAccepted {
					t.Fatal(accepted)
				}
				var rec IngressRecord
				waitIngressCondition(t, func() bool {
					rec, _ = service.store.Get(accepted.RecordID)
					return rec.State != im.IngressReceived
				})
				if rec.State != want {
					t.Fatalf("state = %s, reason = %s; want %s", rec.State, rec.Reason, want)
				}
				return rec
			}
			if scenario == "service_shutdown" {
				dispatch("start", "/takeover session", im.IngressSubmitted)
				select {
				case <-inQuery:
				case <-time.After(3 * time.Second):
					t.Fatal("no status query")
				}
				service.Close()
				route, _ := service.store.GetRoute(msg.AdmissionTicket().Identity)
				if route.Phase != "active" || !r.mgr.transferBlocked(key) || starts.Load() != 1 || queries.Load() != 1 {
					t.Fatalf("shutdown did not settle the observer: %+v", route)
				}
				return
			}
			want := im.IngressUnknown
			if scenario == "zero_budget_released" {
				want = im.IngressSubmitted
			}
			start := dispatch("start", "/takeover session --timeout 0", want)
			if start.ControlTarget == nil || start.ControlTarget.TransferID != status.TransferID {
				t.Fatalf("start lacks transfer identity: %+v", start)
			}
			if scenario == "unrelated_unknown" {
				route, _ := service.store.GetRoute(start.Identity())
				other := mustAcceptIngress(t, service.store, IngressRecord{Platform: msg.IMType, AccountID: msg.AccountID, ChatID: msg.ChatID, SenderID: msg.SenderID, BusinessID: "other", Kind: "task", Text: "other", AuthorizationDigest: route.AuthorizationDigest, RouteRevision: route.Revision, WorkspaceID: route.WorkspaceID})
				if err := service.store.UpdateRecord(t.Context(), other.RecordID, []im.IngressState{im.IngressReceived}, func(rec *IngressRecord) error {
					rec.State = im.IngressUnknown
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				rec := dispatch("status", "/takeover status", im.IngressRejected)
				blocked, _ := service.store.Get(other.RecordID)
				if blocked.State != im.IngressUnknown || rec.Reason != "route_outcome_unknown" || queries.Load() != 0 || r.mgr.GetProcessForKey(key) != nil {
					t.Fatal("unrelated input evidence bypassed", blocked, rec)
				}
				return
			}
			if r.mgr.GetProcessForKey(key) != nil {
				t.Fatal("zero budget started a target")
			}
			installIngressPausedTarget(r.mgr, key, status)
			dispatch("status", "/takeover status", im.IngressCompleted)
			resolved, _ := service.store.Get(start.RecordID)
			wantQueries := int32(1)
			if scenario == "zero_budget_released" {
				wantQueries = 0
			}
			if starts.Load() != 1 || queries.Load() != wantQueries || resolved.State != im.IngressSubmitted || r.mgr.transferBlocked(key) || r.mgr.pins.Get(pinKeyForBinding(key)) != status.SessionID {
				t.Fatalf("recovery: starts=%d queries=%d original=%+v", starts.Load(), queries.Load(), resolved)
			}
		})
	}
}

func TestIngressTakeoverObservesOriginalTransfer(t *testing.T) {
	for _, scenario := range []string{"released", "unknown", "mismatched_receipt", "timeout", "guard_replaced", "route_replaced", "lease_revoked", "shutdown"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			r, msg, key := ingressTakeoverFixture(t)
			m := r.mgr
			id := msg.AdmissionTicket().Identity
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var starts, queries atomic.Int32
			var original TransferStatus
			inQuery, unblock := make(chan struct{}), make(chan struct{})
			m.takeoverCLI = func(ctx context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
				switch req.Action {
				case transferStatePreflight:
					original = TransferStatus{TransferID: req.TransferID, SessionID: req.SessionID, TargetInstanceID: req.TargetInstanceID, SourceRuntimeID: "source", SourceSessionEpoch: 2, Workspace: req.Workspace, TargetKind: "gateway", State: req.Action}
					return original, nil
				case "start":
					starts.Add(1)
					status := original
					status.State = "draining"
					return status, nil
				case "status":
					i := queries.Add(1)
					status := original
					if req.TransferID != status.TransferID || req.SessionID != status.SessionID || req.TargetInstanceID != status.TargetInstanceID || req.Workspace != status.Workspace {
						t.Errorf("query changed identities: %+v", req)
					}
					if i == 1 {
						close(inQuery)
					}
					switch scenario {
					case "released":
						switch i {
						case 1:
							status.State = "saved"
						case 2:
							status.State = "occupied"
						case 3:
							status.State = "released"
							installIngressPausedTarget(m, key, status)
						default:
							t.Errorf("queried after release")
						}
					case "unknown":
						status.State = "status_unknown"
					case "mismatched_receipt":
						status.State, status.SourceRuntimeID = "released", "replacement-source"
					default:
						select {
						case <-ctx.Done():
							return TransferStatus{}, ctx.Err()
						case <-unblock:
							status.State = "released"
						}
					}
					return status, nil
				default:
					t.Errorf("unexpected action: %s", req.Action)
					return TransferStatus{}, errors.New("unexpected action")
				}
			}
			cmd := im.IMCommand{Type: "takeover", Action: "start", SessionID: "session"}
			if scenario == "timeout" {
				cmd.Timeout = new(1200 * time.Millisecond)
			}
			result := r.dispatchIngressTakeover(ctx, msg, key, cmd, nil)
			if result.State != im.IngressSubmitted {
				t.Fatal(result)
			}
			select {
			case <-inQuery:
			case <-time.After(3 * time.Second):
				t.Fatal("no automatic status query")
			}
			switch scenario {
			case "guard_replaced":
				replacement := takeoverTestRecord("saving")
				if err := m.transfers.replace(key, replacement, original.TransferID); err != nil {
					t.Fatal(err)
				}
				close(unblock)
			case "route_replaced":
				later, err := r.ingressStore.BeginRouteChange(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				close(unblock)
				// The original observer has nothing to publish to the new revision.
				time.Sleep(50 * time.Millisecond)
				route, _ := r.ingressStore.GetRoute(id)
				if route.Revision != later.Revision || route.Phase != "changing" {
					t.Fatalf("settled replacement: %+v", route)
				}
			case "lease_revoked":
				lease, _, _ := msg.AdmissionTicket().Gate.Snapshot()
				lease.Close()
			case "shutdown":
				m.requestShutdown()
			}
			if scenario != "route_replaced" {
				waitIngressCondition(t, func() bool {
					route, _ := r.ingressStore.GetRoute(id)
					return route.Phase == "active"
				})
			}
			wantQueries := int32(1)
			wantGuard := "draining"
			switch scenario {
			case "released":
				wantQueries, wantGuard = 3, ""
				waitIngressCondition(t, func() bool { return ingressTakeoverNotice(r, "State: ready_paused") })
				if !ingressTakeoverNotice(r, "State: occupied") || m.pins.Get(pinKeyForBinding(key)) != original.SessionID {
					t.Fatal("missing progress or paused session pin")
				}
			case "timeout":
				waitIngressCondition(t, func() bool { return ingressTakeoverNotice(r, "Wait budget expired") })
			case "unknown":
				wantGuard = "status_unknown"
				waitIngressCondition(t, func() bool { return ingressTakeoverNotice(r, "State: status_unknown") })
			case "mismatched_receipt":
				waitIngressCondition(t, func() bool { return ingressTakeoverNotice(r, "do not resend start") })
			case "guard_replaced":
				wantGuard = "saving"
			}
			record, ok, err := m.transfers.Get(key)
			if err != nil || ok != (wantGuard != "") || record.Status.State != wantGuard || starts.Load() != 1 || queries.Load() != wantQueries {
				t.Fatalf("guard=%+v err=%v start=%d queries=%d", record, err, starts.Load(), queries.Load())
			}
			if scenario != "released" && m.GetProcessForKey(key) != nil {
				t.Fatal("restored without release or after replacement")
			}
		})
	}
}
