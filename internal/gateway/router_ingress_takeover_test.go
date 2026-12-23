package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/keakon/chord-gateway/internal/im"
)

func TestIngressTakeoverStartUsesAuthoritativeResult(t *testing.T) {
	for _, outcome := range []string{"submitted", "unknown", "diagnostic"} {
		t.Run(outcome, func(t *testing.T) {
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
				if outcome == "unknown" {
					return TransferStatus{}, errors.New("disconnected")
				}
				status := original
				if outcome == "diagnostic" {
					status.State, status.ErrorCode = "status_unknown", "status_unknown"
					return status, errors.New("source status unavailable")
				}
				status.State = "draining"
				return status, nil
			}
			msg := im.IncomingMessage{IMType: "wechat", ChatID: "chat"}
			msg.SetAdmissionTicket(&im.AdmissionTicket{Identity: im.ChatIdentity{Platform: "wechat", AccountID: "bot", ChatID: "chat"}})
			result := r.dispatchIngressTakeover(context.Background(), msg, key, im.IMCommand{Type: "takeover", Action: "start", SessionID: "session", Timeout: new(time.Duration)}, nil)
			want := im.IngressSubmitted
			if outcome != "submitted" {
				want = im.IngressUnknown
			}
			after, err := r.ingressStore.GetRoute(identity)
			if err != nil {
				t.Fatal(err)
			}
			if after.Revision == before.Revision {
				t.Fatalf("transfer did not retain changed revision: %+v", after)
			}
			if after.Phase != "changing" {
				t.Fatalf("a pending transfer opened the ingress route: %+v", after)
			}
			if result.State != want || calls != 2 || !m.transferBlocked(key) {
				t.Fatalf("result=%+v calls=%d", result, calls)
			}
			if outcome != "submitted" {
				// The gateway follows an unresolved start itself; the observer
				// keeps the barrier until the transfer settles.
				if !r.takeoverFollowed(key) {
					t.Fatal("unresolved start is not followed")
				}
				status := im.IMCommand{Type: "takeover", Action: "status"}
				result := r.dispatchIngressTakeover(context.Background(), msg, key, status, &im.IngressControlTarget{TransferID: original.TransferID})
				after, err = r.ingressStore.GetRoute(identity)
				if result.State != im.IngressCompleted || err != nil || after.Phase != "changing" {
					t.Fatalf("status during following result=%+v route=%+v err=%v", result, after, err)
				}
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
		queries   int
	}{
		{name: "released outgoing guard", state: "released", direction: "outgoing"},
		{name: "saved outgoing guard", state: "saved", direction: "outgoing"},
		{name: "draining outgoing guard", state: "draining", direction: "outgoing"},
		{name: "incoming guard", state: "waiting_source", direction: "incoming", reason: "transfer_busy", queries: 1},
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
				// The gateway asks the source about an unfinished incoming transfer
				// itself before refusing; it never sends a mutating start.
				if got.State != im.IngressRejected || got.Reason != tc.reason || calls != tc.queries {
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

func TestIngressTakeoverFailedPreparationRestoresActivatedBinding(t *testing.T) {
	for _, writeFailed := range []bool{false, true} {
		t.Run(map[bool]string{false: "persisted", true: "uncertain_write"}[writeFailed], func(t *testing.T) {
			m, p, stdin := newTakeoverTestProcess(t)
			r := NewNotificationRouter(m)
			t.Cleanup(r.Close)
			previous := takeoverTestRecord("released")
			previous.Direction = "incoming"
			previous.Status.State = transferStateActivated
			previous.Status.TargetKind = "gateway"
			previous.Status.TargetInstanceID = p.bindingInstanceID
			if err := m.transfers.update(p.key, &previous, ""); err != nil {
				t.Fatal(err)
			}
			if err := m.pins.Set(p.sessionPinKey(), previous.Status.SessionID); err != nil {
				t.Fatal(err)
			}
			outgoing := takeoverTestRecord("preparing").Status
			outgoing.TransferID = "next-transfer"
			writer := m.transfers.writer
			if writeFailed {
				m.transfers.writer = func(path string, data []byte) error {
					if err := writer(path, data); err != nil {
						return err
					}
					return errors.New("directory sync outcome unknown")
				}
			}
			p.processEnvelope(takeoverEnvelope(t, "session_transfer_preparing", outgoing))
			m.transfers.writer = writer
			acks := takeoverCommands(t, stdin)
			if len(acks) != 1 || acks[0]["accepted"] != !writeFailed {
				t.Fatalf("prepare acknowledgement: %#v", acks)
			}
			if err := p.SendUserMessage("Before source confirmation"); !errors.Is(err, ErrSessionTransferred) {
				t.Fatalf("preparation did not block input: %v", err)
			}
			called := false
			m.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
				called = true
				if req.Action != "status" || req.TransferID != outgoing.TransferID {
					t.Fatalf("status queried the wrong transfer: %+v", req)
				}
				outgoing.State, outgoing.ErrorCode = transferStatePrepareFailed, "target_not_ready"
				return outgoing, errors.New(outgoing.ErrorCode)
			}
			msg := im.IncomingMessage{IMType: "wechat", ChatID: "chat", Text: "/takeover status"}
			msg.SetAdmissionTicket(&im.AdmissionTicket{Identity: im.ChatIdentity{Platform: "wechat", AccountID: "bot", ChatID: "chat"}})
			_, target := r.CaptureIngress(msg)
			if target == nil || target.TransferID != outgoing.TransferID {
				t.Fatalf("status captured the wrong transfer: %+v", target)
			}
			result := r.dispatchIngressTakeover(t.Context(), msg, p.key, im.IMCommand{Type: "takeover", Action: "status"}, target)
			if !called || result != (DispatchResult{im.IngressRejected, "takeover_not_accepted"}) || p.transferActive() || m.transferBlocked(p.key) {
				t.Fatalf("status did not reopen the source: %+v", result)
			}
			reloaded := newSessionTransferStore(filepath.Dir(m.transfers.path))
			if err := reloaded.Load(); err != nil {
				t.Fatal(err)
			}
			record, ok, err := reloaded.Get(p.key)
			if err != nil || !ok || !m.matchesActivatedPin(p.key, record) || record.Status.TransferID != previous.Status.TransferID || record.Status.CheckpointID != previous.Status.CheckpointID {
				t.Fatalf("reloaded previous activation = %+v, %v", record, err)
			}
			if err := p.SendUserMessage("After source confirmation"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// An uncertain takeover leaves ingress blocked until status can settle the
// transfer; opening the route could terminally quarantine a later task.
func TestIngressTakeoverUncertainChangeRetainsRouteBarrier(t *testing.T) {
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
			if route.Phase != "changing" {
				t.Fatalf("uncertain transfer opened the route: %+v", route)
			}
		})
	}
}

// Failing to persist the transfer guard leaves its outcome uncertain, so the
// route must retain its barrier instead of admitting tasks against unknown state.
func TestIngressTakeoverGuardCommitFailureRetainsRouteBarrier(t *testing.T) {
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
	if route.Phase != "changing" {
		t.Fatalf("uncertain guard commit opened the route: %+v", route)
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

func TestIngressTakeoverStatusQueryReleasesGateAndRejectsStaleResults(t *testing.T) {
	t.Run("ingress continues while query is blocked", func(t *testing.T) {
		r, msg, key := ingressTakeoverFixture(t)
		id := msg.AdmissionTicket().Identity
		record := takeoverTestRecord("draining")
		record.Direction, record.Status.TargetKind = "incoming", "gateway"
		record.Status.Workspace = r.getConfig().Workspaces[0].Path
		if err := r.mgr.transfers.update(key, &record, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := r.ingressStore.BeginRouteChange(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		service := NewIngressService(r.ingressStore, r)
		if err := service.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(service.Close)
		if err := service.PrepareAccount(t.Context(), msg.IMType, msg.AccountID); err != nil {
			t.Fatal(err)
		}
		entered, release := make(chan struct{}), make(chan struct{})
		r.mgr.takeoverCLI = func(ctx context.Context, _ string, _ takeoverRequest) (TransferStatus, error) {
			close(entered)
			select {
			case <-release:
				status := record.Status
				return status, nil
			case <-ctx.Done():
				return TransferStatus{}, ctx.Err()
			}
		}
		target := &im.IngressControlTarget{TransferID: record.Status.TransferID}
		done := make(chan DispatchResult, 1)
		go func() {
			done <- r.dispatchIngressTakeover(t.Context(), msg, key, im.IMCommand{Type: "takeover", Action: "status"}, target)
		}()
		<-entered
		task := msg
		task.MessageID, task.Text = "task-during-status-query", "Continue the work."
		accepted := service.Accept(t.Context(), im.IngressEnvelope{Message: task})
		if accepted.Disposition != im.ReceiveRetryable || accepted.Reason != "route_changing" {
			close(release)
			t.Fatalf("read-only query held the admission gate: %+v", accepted)
		}
		if _, err := service.store.lookupCommittedBusiness(task.IMType, task.AccountID, task.MessageID); !errors.Is(err, errIngressMissing) {
			close(release)
			t.Fatalf("blocked task was persisted: %v", err)
		}
		close(release)
		if result := <-done; result.State != im.IngressCompleted {
			t.Fatalf("status query failed after releasing gate: %+v", result)
		}
	})

	t.Run("active route establishes an admission barrier", func(t *testing.T) {
		r, msg, key := ingressTakeoverFixture(t)
		id := msg.AdmissionTicket().Identity
		before, err := r.ingressStore.GetRoute(id)
		if err != nil {
			t.Fatal(err)
		}
		record := takeoverTestRecord("draining")
		record.Direction, record.Status.TargetKind = "incoming", "gateway"
		record.Status.Workspace = r.getConfig().Workspaces[0].Path
		if err := r.mgr.transfers.update(key, &record, ""); err != nil {
			t.Fatal(err)
		}
		service := NewIngressService(r.ingressStore, r)
		if err := service.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(service.Close)
		if err := service.PrepareAccount(t.Context(), msg.IMType, msg.AccountID); err != nil {
			t.Fatal(err)
		}
		entered, release := make(chan struct{}), make(chan struct{})
		released := false
		defer func() {
			if !released {
				close(release)
			}
		}()
		r.mgr.takeoverCLI = func(ctx context.Context, _ string, _ takeoverRequest) (TransferStatus, error) {
			close(entered)
			select {
			case <-release:
				return record.Status, nil
			case <-ctx.Done():
				return TransferStatus{}, ctx.Err()
			}
		}
		done := make(chan DispatchResult, 1)
		go func() {
			done <- r.dispatchIngressTakeover(t.Context(), msg, key, im.IMCommand{Type: "takeover", Action: "status"},
				&im.IngressControlTarget{TransferID: record.Status.TransferID})
		}()
		<-entered
		task := msg
		task.MessageID, task.Text = "task-during-active-status-query", "Continue the work."
		acceptCtx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
		accepted := service.Accept(acceptCtx, im.IngressEnvelope{Message: task})
		cancel()
		if accepted.Disposition != im.ReceiveRetryable || accepted.Reason != "route_changing" {
			t.Fatalf("active route status query did not install an admission barrier: %+v", accepted)
		}
		if _, err := service.store.lookupCommittedBusiness(task.IMType, task.AccountID, task.MessageID); !errors.Is(err, errIngressMissing) {
			t.Fatalf("task was persisted behind the status barrier: %v", err)
		}
		close(release)
		released = true
		if result := <-done; result.State != im.IngressCompleted {
			t.Fatalf("status query failed after completion: %+v", result)
		}
		after, err := r.ingressStore.GetRoute(id)
		if err != nil || after.Revision == before.Revision || after.Phase != "changing" {
			t.Fatalf("pending transfer did not retain the query barrier: before=%+v after=%+v err=%v", before, after, err)
		}
	})

	t.Run("dispatching task prevents barrier and keeps gate", func(t *testing.T) {
		r, msg, key := ingressTakeoverFixture(t)
		id := msg.AdmissionTicket().Identity
		route, err := r.ingressStore.GetRoute(id)
		if err != nil {
			t.Fatal(err)
		}
		digest, workspace, session, err := r.ingressRouteIdentity(id)
		if err != nil {
			t.Fatal(err)
		}
		pending := IngressRecord{
			Platform: "wechat", AccountID: "bot", ChatID: "chat", SenderID: "owner",
			BusinessID: "existing-dispatch", Kind: "task", State: im.IngressReceived, Text: "Existing task",
			AuthorizationDigest: digest, WorkspaceID: workspace, SessionID: session, RouteRevision: route.Revision,
		}
		acceptedRecord := r.ingressStore.AcceptRecord(t.Context(), pending, nil)
		if acceptedRecord.Disposition != im.ReceiveAccepted {
			t.Fatalf("could not establish dispatching-task evidence: %+v", acceptedRecord)
		}
		if err := r.ingressStore.UpdateRecord(t.Context(), acceptedRecord.RecordID, []im.IngressState{im.IngressReceived}, func(rec *IngressRecord) error {
			rec.State = im.IngressDispatching
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		service := NewIngressService(r.ingressStore, r)
		if err := service.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(service.Close)
		if err := service.PrepareAccount(t.Context(), msg.IMType, msg.AccountID); err != nil {
			t.Fatal(err)
		}
		record := takeoverTestRecord("draining")
		record.Direction, record.Status.TargetKind = "incoming", "gateway"
		record.Status.Workspace = r.getConfig().Workspaces[0].Path
		if err := r.mgr.transfers.update(key, &record, ""); err != nil {
			t.Fatal(err)
		}
		entered, release := make(chan struct{}), make(chan struct{})
		released := false
		defer func() {
			if !released {
				close(release)
			}
		}()
		r.mgr.takeoverCLI = func(ctx context.Context, _ string, _ takeoverRequest) (TransferStatus, error) {
			close(entered)
			select {
			case <-release:
				return record.Status, nil
			case <-ctx.Done():
				return TransferStatus{}, ctx.Err()
			}
		}
		done := make(chan DispatchResult, 1)
		go func() {
			done <- r.dispatchIngressTakeover(t.Context(), msg, key, im.IMCommand{Type: "takeover", Action: "status"},
				&im.IngressControlTarget{TransferID: record.Status.TransferID})
		}()
		<-entered
		task := msg
		task.MessageID, task.Text = "task-during-blocked-status-query", "Continue the work."
		acceptCtx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
		accepted := service.Accept(acceptCtx, im.IngressEnvelope{Message: task})
		cancel()
		if accepted.Disposition != im.ReceiveRetryable || accepted.Reason != "route_busy" {
			t.Fatalf("status query released the gate despite dispatching-task evidence: %+v", accepted)
		}
		if _, err := service.store.lookupCommittedBusiness(task.IMType, task.AccountID, task.MessageID); !errors.Is(err, errIngressMissing) {
			t.Fatalf("task was persisted while dispatching evidence blocked the barrier: %v", err)
		}
		routeAfter, err := r.ingressStore.GetRoute(id)
		if err != nil || routeAfter.Phase != "active" {
			t.Fatalf("failed barrier attempt changed the route: %+v err=%v", routeAfter, err)
		}
		close(release)
		released = true
		if result := <-done; result.State != im.IngressCompleted {
			t.Fatalf("serialized status query failed after completion: %+v", result)
		}
	})

	for _, change := range []string{"route revision", "transfer record"} {
		t.Run(change+" changed during query", func(t *testing.T) {
			r, msg, key := ingressTakeoverFixture(t)
			id := msg.AdmissionTicket().Identity
			record := takeoverTestRecord("draining")
			record.Direction, record.Status.TargetKind = "incoming", "gateway"
			record.Status.Workspace = r.getConfig().Workspaces[0].Path
			if err := r.mgr.transfers.update(key, &record, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := r.ingressStore.BeginRouteChange(t.Context(), id); err != nil {
				t.Fatal(err)
			}
			entered, release := make(chan struct{}), make(chan struct{})
			r.mgr.takeoverCLI = func(ctx context.Context, _ string, _ takeoverRequest) (TransferStatus, error) {
				close(entered)
				select {
				case <-release:
					status := record.Status
					status.State = "saved"
					return status, nil
				case <-ctx.Done():
					return TransferStatus{}, ctx.Err()
				}
			}
			done := make(chan DispatchResult, 1)
			go func() {
				done <- r.dispatchIngressTakeover(t.Context(), msg, key, im.IMCommand{Type: "takeover", Action: "status"},
					&im.IngressControlTarget{TransferID: record.Status.TransferID})
			}()
			<-entered
			switch change {
			case "route revision":
				if _, err := r.ingressStore.BeginRouteChange(t.Context(), id); err != nil {
					close(release)
					t.Fatal(err)
				}
			case "transfer record":
				replacement := takeoverTestRecord("draining")
				replacement.Direction, replacement.Status.TargetKind = "incoming", "gateway"
				replacement.Status.TransferID = "replacement-transfer"
				if err := r.mgr.transfers.replace(key, replacement, record.Status.TransferID); err != nil {
					close(release)
					t.Fatal(err)
				}
			}
			close(release)
			if result := <-done; result.State != "rejected" || result.Reason != "control_target_expired" {
				t.Fatalf("stale status result was applied: %+v", result)
			}
			current, ok, err := r.mgr.transfers.Get(key)
			if err != nil || !ok {
				t.Fatalf("current transfer unavailable: %+v %v", current, err)
			}
			if change == "transfer record" && current.Status.TransferID != "replacement-transfer" {
				t.Fatalf("replacement transfer was overwritten: %+v", current)
			}
			if change == "route revision" && current.Status.State != "draining" {
				t.Fatalf("stale source response was persisted: %+v", current.Status)
			}
		})
	}
}

func TestIngressTakeoverStatusPrepareFailedReopensRoute(t *testing.T) {
	// A changing route is the usual state after /takeover start; an active
	// route takes the status-query barrier instead. Both must reopen.
	for _, phase := range []string{"changing", "active"} {
		t.Run(phase, func(t *testing.T) {
			r, msg, key := ingressTakeoverFixture(t)
			record := takeoverTestRecord("preparing")
			record.Direction, record.Status.TargetKind = "incoming", "gateway"
			record.Status.Workspace = r.getConfig().Workspaces[0].Path
			if err := r.mgr.transfers.update(key, &record, ""); err != nil {
				t.Fatal(err)
			}
			if phase == "changing" {
				if _, err := r.ingressStore.BeginRouteChange(t.Context(), msg.AdmissionTicket().Identity); err != nil {
					t.Fatal(err)
				}
			}
			r.mgr.takeoverCLI = func(context.Context, string, takeoverRequest) (TransferStatus, error) {
				status := record.Status
				status.State, status.ErrorCode = transferStatePrepareFailed, "target_not_ready"
				return status, nil
			}
			result := r.dispatchIngressTakeover(t.Context(), msg, key, im.IMCommand{Type: "takeover", Action: "status"},
				&im.IngressControlTarget{TransferID: record.Status.TransferID})
			if result.State != "rejected" || result.Reason != "takeover_not_accepted" {
				t.Fatalf("prepare_failed status result = %+v", result)
			}
			if _, ok, err := r.mgr.transfers.Get(key); err != nil || ok {
				t.Fatalf("prepare_failed transfer guard was not cleared: exists=%v err=%v", ok, err)
			}
			route, err := r.ingressStore.GetRoute(msg.AdmissionTicket().Identity)
			if err != nil || route.Phase != "active" {
				t.Fatalf("prepare_failed status left route blocked: %+v err=%v", route, err)
			}
		})
	}
}

func TestIngressTakeoverDiagnosticStatusReleasesQueryBarrier(t *testing.T) {
	for _, phase := range []string{"active", "changing"} {
		for _, tc := range []struct {
			name     string
			state    string
			previous string
			omit     bool
		}{
			{name: "status_unknown", state: "status_unknown", omit: true},
			{name: "persisted_status_unknown", state: "status_unknown", previous: "status_unknown", omit: true},
			{name: "save_failed", state: "save_failed"},
			{name: "restore_failed", state: "restore_failed"},
		} {
			if tc.previous != "" && phase != "changing" {
				continue
			}
			t.Run(phase+"/"+tc.name, func(t *testing.T) {
				r, msg, key := ingressTakeoverFixture(t)
				s := startTakeoverIngress(t, r, msg)
				record := takeoverTestRecord("draining")
				if tc.previous != "" {
					record.Status.State = tc.previous
				}
				record.Direction, record.Status.TargetKind = "incoming", "gateway"
				record.Status.Workspace = r.getConfig().Workspaces[0].Path
				if err := r.mgr.transfers.update(key, &record, ""); err != nil {
					t.Fatal(err)
				}
				if phase == "changing" {
					if _, err := r.ingressStore.BeginRouteChange(t.Context(), msg.AdmissionTicket().Identity); err != nil {
						t.Fatal(err)
					}
				}
				r.mgr.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
					status := record.Status
					status.State, status.ErrorCode, status.Message = tc.state, tc.state, tc.state+" failure"
					if tc.omit {
						return TransferStatus{
							TransferID: req.TransferID,
							SessionID:  req.SessionID,
							Workspace:  req.Workspace,
							State:      tc.state,
							ErrorCode:  status.ErrorCode,
							Message:    status.Message,
						}, errors.New(status.Message)
					}
					return status, errors.New(status.Message)
				}
				id := msg.AdmissionTicket().Identity
				before, err := r.ingressStore.GetRoute(id)
				if err != nil {
					t.Fatal(err)
				}
				dispatchTakeoverInput(t, s, msg, "status-diagnostic-"+phase, "/takeover status", im.IngressCompleted)
				after, err := r.ingressStore.GetRoute(id)
				if err != nil || after.Phase != "active" || after.Revision == before.Revision {
					t.Fatalf("diagnostic status left route barrier: before=%+v after=%+v err=%v", before, after, err)
				}
				guard, ok, err := r.mgr.transfers.Get(key)
				if err != nil || !ok || guard.Status.State != tc.state || guard.Status.TargetKind != record.Status.TargetKind {
					t.Fatalf("guard after diagnostic status = %+v, ok=%v, err=%v", guard, ok, err)
				}
				task := msg
				task.MessageID, task.Text = "task-after-diagnostic-status", "Continue the work."
				if accepted := s.Accept(t.Context(), im.IngressEnvelope{Message: task}); accepted.Disposition != im.ReceiveAccepted {
					t.Fatalf("ordinary input after diagnostic status was not accepted: %+v", accepted)
				}
			})
		}
	}
}

// A status query during start observation must not take the observer's route
// barrier for a pending result, or nobody restores the target after release.
func TestIngressTakeoverStatusDuringObservationKeepsObserver(t *testing.T) {
	r, msg, key := ingressTakeoverFixture(t)
	m := r.mgr
	id := msg.AdmissionTicket().Identity
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var original TransferStatus
	var released atomic.Bool
	var diagnose atomic.Bool
	var queries atomic.Int32
	installed := false
	m.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
		switch req.Action {
		case transferStatePreflight:
			original = TransferStatus{TransferID: req.TransferID, SessionID: req.SessionID, TargetInstanceID: req.TargetInstanceID, SourceRuntimeID: "source", SourceSessionEpoch: 2, Workspace: req.Workspace, TargetKind: "gateway", State: req.Action}
			return original, nil
		case "start":
			status := original
			status.State = "draining"
			return status, nil
		case "status":
			queries.Add(1)
			status := original
			if released.Load() {
				status.State, status.CheckpointID = "released", "checkpoint-sample"
				if !installed {
					installed = true
					installIngressPausedTarget(m, key, status)
				}
				return status, nil
			}
			if diagnose.Load() {
				status.State, status.ErrorCode = "status_unknown", "status_unknown"
				return status, errors.New("source status unavailable")
			}
			status.State = "draining"
			return status, nil
		}
		return TransferStatus{}, errors.New("unexpected action")
	}
	start := im.IMCommand{Type: "takeover", Action: "start", SessionID: "session"}
	if result := r.dispatchIngressTakeover(ctx, msg, key, start, nil); result.State != im.IngressSubmitted {
		t.Fatal(result)
	}
	waitIngressCondition(t, func() bool { return queries.Load() >= 1 })
	before, err := r.ingressStore.GetRoute(id)
	if err != nil || before.Phase != "changing" {
		t.Fatalf("start did not keep its barrier: %+v err=%v", before, err)
	}
	status := im.IMCommand{Type: "takeover", Action: "status"}
	queriesBeforeManual := queries.Load()
	diagnose.Store(true)
	if result := r.dispatchIngressTakeover(ctx, msg, key, status, &im.IngressControlTarget{TransferID: original.TransferID}); result.State != im.IngressCompleted {
		t.Fatalf("manual status = %+v", result)
	}
	waitIngressCondition(t, func() bool { return queries.Load() >= queriesBeforeManual+2 })
	waitIngressCondition(t, func() bool {
		current, ok, err := m.transfers.Get(key)
		return err == nil && ok && current.Status.State == "status_unknown"
	})
	diagnose.Store(false)
	if after, err := r.ingressStore.GetRoute(id); err != nil || after.Revision != before.Revision || after.Phase != "changing" {
		t.Fatalf("diagnostic status took the observer barrier: before=%+v after=%+v err=%v", before, after, err)
	}
	released.Store(true)
	waitIngressCondition(t, func() bool { return ingressTakeoverNotice(r, "State: activated") })
	waitIngressCondition(t, func() bool {
		route, _ := r.ingressStore.GetRoute(id)
		return route.Phase == "active"
	})
}

// A diagnostic that Chord marks for manual recovery cannot settle on a later
// query. The observer stops instead of polling it until the binding changes,
// and an explicit status query can then release the barrier.
func TestIngressTakeoverObserverStopsOnManualRecovery(t *testing.T) {
	r, msg, key := ingressTakeoverFixture(t)
	m := r.mgr
	id := msg.AdmissionTicket().Identity
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var original TransferStatus
	var queries atomic.Int32
	m.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
		switch req.Action {
		case transferStatePreflight:
			original = TransferStatus{TransferID: req.TransferID, SessionID: req.SessionID, TargetInstanceID: req.TargetInstanceID, SourceRuntimeID: "source", SourceSessionEpoch: 2, Workspace: req.Workspace, TargetKind: "gateway", State: req.Action}
			return original, nil
		case "start":
			status := original
			status.State = "draining"
			return status, nil
		case "status":
			queries.Add(1)
			// Chord reports a released lock without a complete checkpoint
			// as a successful diagnostic snapshot.
			status := original
			status.State, status.ErrorCode, status.RecoverableAction = "status_unknown", "status_unknown", transferActionManualRecovery
			return status, nil
		}
		return TransferStatus{}, errors.New("unexpected action")
	}
	start := im.IMCommand{Type: "takeover", Action: "start", SessionID: "session"}
	if result := r.dispatchIngressTakeover(ctx, msg, key, start, nil); result.State != im.IngressSubmitted {
		t.Fatal(result)
	}
	before, err := r.ingressStore.GetRoute(id)
	if err != nil || before.Phase != "changing" {
		t.Fatalf("start did not keep its barrier: %+v err=%v", before, err)
	}
	// The observer clears its route owner only when it exits.
	waitIngressCondition(t, func() bool {
		return queries.Load() >= 1 && !r.takeoverRouteOwned(key, before.Revision, original.TransferID)
	})
	waitIngressCondition(t, func() bool { return ingressTakeoverNotice(r, "needs manual recovery") })
	if current, ok, err := m.transfers.Get(key); err != nil || !ok || current.Status.State != "status_unknown" {
		t.Fatalf("diagnostic guard = %+v ok=%v err=%v", current, ok, err)
	}
	stopped := queries.Load()
	status := im.IMCommand{Type: "takeover", Action: "status"}
	if result := r.dispatchIngressTakeover(ctx, msg, key, status, &im.IngressControlTarget{TransferID: original.TransferID}); result.State != im.IngressCompleted {
		t.Fatalf("manual status = %+v", result)
	}
	after, err := r.ingressStore.GetRoute(id)
	if err != nil || after.Phase != "active" || after.Revision == before.Revision {
		t.Fatalf("status did not release the barrier: before=%+v after=%+v err=%v", before, after, err)
	}
	if got := queries.Load(); got != stopped+1 {
		t.Fatalf("status queries after stop = %d, want only the explicit query", got-stopped)
	}
	if !m.transferBlocked(key) {
		t.Fatal("releasing the barrier removed the transfer guard")
	}
}

// A guard that is not an incoming transfer waiting on its source never lets
// the route reopen through routeMayOpen. A read-only status query must leave
// such a route exactly as it found it, so ordinary input keeps reaching the
// transfer guard and recovery commands queued behind it stay deliverable.
func TestIngressTakeoverStatusQueryKeepsActiveRouteForNonPendingGuards(t *testing.T) {
	for _, c := range []struct{ direction, state string }{
		{"outgoing", "draining"},
		{"outgoing", "saved"},
		{"outgoing", "released"},
		{"outgoing", "status_unknown"},
		{"incoming", "save_failed"},
		{"incoming", "status_unknown"},
		{"incoming", "restore_failed"},
	} {
		t.Run(c.direction+" "+c.state, func(t *testing.T) {
			r, msg, key := ingressTakeoverFixture(t)
			id := msg.AdmissionTicket().Identity
			before, err := r.ingressStore.GetRoute(id)
			if err != nil {
				t.Fatal(err)
			}
			record := takeoverTestRecord(c.state)
			record.Direction = c.direction
			if c.direction == "incoming" {
				record.Status.TargetKind = "gateway"
			}
			record.Status.Workspace = r.getConfig().Workspaces[0].Path
			if err := r.mgr.transfers.update(key, &record, ""); err != nil {
				t.Fatal(err)
			}
			service := NewIngressService(r.ingressStore, r)
			if err := service.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(service.Close)
			if err := service.PrepareAccount(t.Context(), msg.IMType, msg.AccountID); err != nil {
				t.Fatal(err)
			}
			r.mgr.takeoverCLI = func(context.Context, string, takeoverRequest) (TransferStatus, error) {
				return record.Status, nil
			}
			result := r.dispatchIngressTakeover(t.Context(), msg, key, im.IMCommand{Type: "takeover", Action: "status"},
				&im.IngressControlTarget{TransferID: record.Status.TransferID})
			if result.State != im.IngressCompleted {
				t.Fatalf("status query result = %+v", result)
			}
			after, err := r.ingressStore.GetRoute(id)
			if err != nil || after.Phase != "active" || after.Revision != before.Revision {
				t.Fatalf("status query changed the route: before=%+v after=%+v err=%v", before, after, err)
			}
			task := msg
			task.MessageID, task.Text = "task-after-status-query", "Continue the work."
			if accepted := service.Accept(t.Context(), im.IngressEnvelope{Message: task}); accepted.Disposition != im.ReceiveAccepted {
				t.Fatalf("ordinary input after status query was not accepted: %+v", accepted)
			}
		})
	}
}

func TestIngressTakeoverActivationAckFailureRetainsBarrierAndStatusRetries(t *testing.T) {
	r, msg, key := ingressTakeoverFixture(t)
	record := takeoverTestRecord("released")
	record.Direction, record.Status.TargetKind = "incoming", "gateway"
	record.Status.Workspace = r.getConfig().Workspaces[0].Path
	if err := r.mgr.transfers.update(key, &record, ""); err != nil {
		t.Fatal(err)
	}
	finish, err := r.beginIngressRecoveryChange(t.Context(), msg.AdmissionTicket().Identity, record.Status.TransferID)
	if err != nil {
		t.Fatal(err)
	}
	installIngressPausedTarget(r.mgr, key, record.Status)
	p := r.mgr.GetProcessForKey(key)
	p.stdin = ingressTakeoverTargetWriter(func([]byte) (int, error) {
		return 0, errors.New("confirmation write failed")
	})
	result := r.restoreIngressTakeover(t.Context(), msg, key, record, r.newTakeoverRouteSettle(key, finish), time.Time{})
	if result.State != "unknown" || result.Reason != "target_activation_unconfirmed" {
		t.Fatalf("failed ACK result = %+v", result)
	}
	route, routeErr := r.ingressStore.GetRoute(msg.AdmissionTicket().Identity)
	if routeErr != nil || route.Phase != "changing" {
		t.Fatalf("failed ACK opened route: %+v err=%v", route, routeErr)
	}
	current, ok, transferErr := r.mgr.transfers.Get(key)
	if transferErr != nil || !ok || current.Status.State != "released" {
		t.Fatalf("failed ACK lost transfer guard: %+v err=%v", current, transferErr)
	}

	service := NewIngressService(r.ingressStore, r)
	if err := service.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(service.Close)
	if prepareErr := service.PrepareAccount(t.Context(), msg.IMType, msg.AccountID); prepareErr != nil {
		t.Fatal(prepareErr)
	}
	task := msg
	task.MessageID, task.Text = "task-after-failed-ack", "Continue the work."
	accepted := service.Accept(t.Context(), im.IngressEnvelope{Message: task})
	if accepted.Disposition != im.ReceiveRetryable || accepted.Reason != "route_changing" {
		t.Fatalf("task crossed a failed activation barrier: %+v", accepted)
	}
	if _, lookupErr := service.store.lookupCommittedBusiness(task.IMType, task.AccountID, task.MessageID); !errors.Is(lookupErr, errIngressMissing) {
		t.Fatalf("task blocked by failed ACK was persisted: %v", lookupErr)
	}

	p.stdin = ingressTakeoverTargetWriter(func(data []byte) (int, error) {
		go p.receiveTakeoverConfirmation(&HeadlessEnvelope{Type: transferConfirmedEvent, Payload: data})
		return len(data), nil
	})
	retried := r.dispatchIngressTakeover(t.Context(), msg, key, im.IMCommand{Type: "takeover", Action: "status"},
		&im.IngressControlTarget{TransferID: record.Status.TransferID})
	if retried.State != im.IngressCompleted {
		t.Fatalf("status retry did not finish activation: %+v", retried)
	}
	current, ok, transferErr = r.mgr.transfers.Get(key)
	publishedRoute, routeErr := r.ingressStore.GetRoute(msg.AdmissionTicket().Identity)
	if transferErr != nil || routeErr != nil || !ok || !current.activated() || publishedRoute.Phase != "active" {
		t.Fatalf("status retry did not publish activated route: transfer=%+v route=%+v errors=%v/%v", current, publishedRoute, transferErr, routeErr)
	}
}

func TestIngressTakeoverRetriesRoutePublicationAfterActivation(t *testing.T) {
	r, msg, key := ingressTakeoverFixture(t)
	service := startTakeoverIngress(t, r, msg)
	record := takeoverTestRecord(transferStateActivated)
	record.Direction, record.Status.TargetKind = "incoming", "gateway"
	record.Status.Workspace = r.getConfig().Workspaces[0].Path
	record.Status.CheckpointID = "checkpoint-sample"
	if err := r.mgr.transfers.update(key, &record, ""); err != nil {
		t.Fatal(err)
	}
	finish, err := r.beginIngressRecoveryChange(t.Context(), msg.AdmissionTicket().Identity, record.Status.TransferID)
	if err != nil {
		t.Fatal(err)
	}
	route, err := r.ingressStore.GetRoute(msg.AdmissionTicket().Identity)
	if err != nil || route.Phase != "changing" {
		t.Fatalf("route change did not start: route=%+v err=%v", route, err)
	}
	unknownID := seedTakeoverUnknown(t, service.store, msg, "route-publication-control", record.Status.TransferID, route.AuthorizationDigest, "route_change_incomplete")
	calls := 0
	settle := r.newTakeoverRouteSettle(key, func() error {
		calls++
		if calls == 1 {
			control, controlErr := service.store.Get(unknownID)
			if controlErr != nil || control.State != im.IngressUnknown {
				t.Errorf("unknown control settled before route publication: control=%+v err=%v", control, controlErr)
			}
			r.mu.RLock()
			_, owned := r.takeoverRouteOwners[key]
			r.mu.RUnlock()
			if !owned {
				t.Error("observer dropped route ownership after a failed publication")
			}
			return errors.New("route publication failed")
		}
		return finish()
	})
	r.mgr.takeoverFollowBase = 5 * time.Millisecond
	r.setTakeoverRouteOwner(key, route.Revision, record.Status.TransferID)
	lease, _, _ := msg.AdmissionTicket().Gate.Snapshot()
	var queries atomic.Int32
	r.mgr.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
		queries.Add(1)
		status := record.Status
		status.State = "occupied"
		return status, nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.observeIngressTakeover(t.Context(), msg, lease, key, record.Status.Workspace, route.Revision, record, time.Time{}, false, settle, nil)
	}()
	waitIngressCondition(t, func() bool {
		current, routeErr := r.ingressStore.GetRoute(msg.AdmissionTicket().Identity)
		return routeErr == nil && current.Phase == "active"
	})
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("observer did not stop after route publication succeeded")
	}
	route, routeErr := r.ingressStore.GetRoute(msg.AdmissionTicket().Identity)
	restoredControl, controlErr := service.store.Get(unknownID)
	if routeErr != nil || route.Phase != "active" || calls != 2 || controlErr != nil || restoredControl.State != im.IngressCompleted ||
		r.takeoverRouteOwned(key, route.Revision, record.Status.TransferID) || queries.Load() != 0 {
		t.Fatalf("observer did not retry activated route publication locally: route=%+v control=%+v calls=%d queries=%d errors=%v/%v", route, restoredControl, calls, queries.Load(), routeErr, controlErr)
	}
}

func TestIngressTakeoverReleasedRestoreKeepsOriginalDeadline(t *testing.T) {
	r, msg, key := ingressTakeoverFixture(t)
	service := startTakeoverIngress(t, r, msg)
	r.mgr.takeoverFollowBase = 5 * time.Millisecond
	var confirmations atomic.Int32
	var transfer TransferStatus
	r.mgr.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
		switch req.Action {
		case transferStatePreflight:
			transfer = TransferStatus{TransferID: req.TransferID, SessionID: req.SessionID, TargetInstanceID: req.TargetInstanceID,
				SourceRuntimeID: "source", SourceSessionEpoch: 2, Workspace: req.Workspace, TargetKind: "gateway", State: transferStatePreflight}
			return transfer, nil
		case "start":
			transfer.State, transfer.CheckpointID = "released", "checkpoint-sample"
			installIngressPausedTarget(r.mgr, key, transfer)
			p := r.mgr.GetProcessForKey(key)
			p.stdin = ingressTakeoverTargetWriter(func(data []byte) (int, error) {
				if confirmations.Add(1) > 1 {
					go p.receiveTakeoverConfirmation(&HeadlessEnvelope{Type: transferConfirmedEvent, Payload: data})
				}
				return len(data), nil
			})
			return transfer, nil
		case "status":
			return transfer, nil
		default:
			return TransferStatus{}, errors.New("unexpected takeover action")
		}
	}
	timeout := 80 * time.Millisecond
	msg.MessageID, msg.Text = "takeover-deadline", "/takeover session --timeout "+timeout.String()
	accepted := service.Accept(t.Context(), im.IngressEnvelope{Message: msg})
	if accepted.Disposition != im.ReceiveAccepted {
		t.Fatalf("takeover command rejected: %+v", accepted)
	}
	waitIngressCondition(t, func() bool {
		record, getErr := service.store.Get(accepted.RecordID)
		return getErr == nil && record.State == im.IngressCompleted
	})
	if countIngressTakeoverNotice(r, "Wait budget expired") != 1 {
		t.Fatalf("wait timeout notification count=%d, want 1", countIngressTakeoverNotice(r, "Wait budget expired"))
	}
	waitIngressCondition(t, func() bool {
		record, ok, err := r.mgr.transfers.Get(key)
		route, routeErr := r.ingressStore.GetRoute(msg.AdmissionTicket().Identity)
		return err == nil && ok && record.activated() && routeErr == nil && route.Phase == "active"
	})
	if confirmations.Load() != 2 {
		t.Fatalf("confirmation attempts=%d, want initial timeout plus observer retry", confirmations.Load())
	}
	if countIngressTakeoverNotice(r, "Wait budget expired") != 1 {
		t.Fatalf("wait timeout notification count=%d, want 1", countIngressTakeoverNotice(r, "Wait budget expired"))
	}
}

func TestIngressTakeoverWaitExpiryNotifiesWhenStartOutlivesBudget(t *testing.T) {
	r, msg, _ := ingressTakeoverFixture(t)
	service := startTakeoverIngress(t, r, msg)
	r.mgr.takeoverFollowBase = 5 * time.Millisecond
	var statusQueries atomic.Int32
	var transfer TransferStatus
	r.mgr.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
		switch req.Action {
		case transferStatePreflight:
			transfer = TransferStatus{TransferID: req.TransferID, SessionID: req.SessionID, TargetInstanceID: req.TargetInstanceID,
				SourceRuntimeID: "source", SourceSessionEpoch: 2, Workspace: req.Workspace, TargetKind: "gateway", State: transferStatePreflight}
			return transfer, nil
		case "start":
			time.Sleep(50 * time.Millisecond)
			transfer.State = "draining"
			return transfer, nil
		case "status":
			statusQueries.Add(1)
			return transfer, nil
		default:
			return TransferStatus{}, errors.New("unexpected takeover action")
		}
	}
	timeout := 20 * time.Millisecond
	msg.MessageID, msg.Text = "slow-takeover", "/takeover session --timeout "+timeout.String()
	accepted := service.Accept(t.Context(), im.IngressEnvelope{Message: msg})
	if accepted.Disposition != im.ReceiveAccepted {
		t.Fatalf("takeover command rejected: %+v", accepted)
	}
	waitIngressCondition(t, func() bool { return statusQueries.Load() >= 2 })
	if countIngressTakeoverNotice(r, "Wait budget expired") != 1 {
		t.Fatalf("slow start timeout notification count=%d, want 1", countIngressTakeoverNotice(r, "Wait budget expired"))
	}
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

func countIngressTakeoverNotice(r *NotificationRouter, text string) int {
	a := r.currentAdapter().(*pairingTestAdapter)
	a.mu.Lock()
	defer a.mu.Unlock()
	count := 0
	for _, message := range a.messages {
		if strings.Contains(message, text) {
			count++
		}
	}
	return count
}

type ingressTakeoverTargetWriter func([]byte) (int, error)

func (w ingressTakeoverTargetWriter) Write(data []byte) (int, error) { return w(data) }
func (ingressTakeoverTargetWriter) Close() error                     { return nil }

func installIngressPausedTarget(m *ChordManager, key string, status TransferStatus) {
	ready := make(chan struct{})
	close(ready)
	p := &ChordProcess{mgr: m, key: key, cmd: &exec.Cmd{Process: &os.Process{}}, workspacePath: status.Workspace, bindingInstanceID: status.TargetInstanceID, restoringTransferID: status.TransferID, expectedCheckpointID: status.CheckpointID, runtimeID: "target", readyPaused: true, readySignal: ready, state: ControlState{SessionID: status.SessionID, PausedInputs: &PausedInputs{Paused: true}}}
	expected := p.takeoverActivationLocked(status)
	p.stdin = ingressTakeoverTargetWriter(func(data []byte) (int, error) {
		var cmd struct {
			Type string `json:"type"`
			takeoverActivation
		}
		if err := json.Unmarshal(data, &cmd); err != nil {
			return 0, err
		}
		if cmd.Type != transferConfirmCommand || cmd.takeoverActivation != expected {
			return 0, fmt.Errorf("unexpected takeover confirmation: %+v", cmd)
		}
		go p.receiveTakeoverConfirmation(&HeadlessEnvelope{Type: transferConfirmedEvent, Payload: data})
		return len(data), nil
	})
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
			t.Cleanup(func() { service.Close() })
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
						status.State, status.CheckpointID = "released", "checkpoint-sample"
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
					status.State, status.CheckpointID = "released", "checkpoint-sample"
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
				if route.Phase != "changing" || !r.mgr.transferBlocked(key) || starts.Load() != 1 || queries.Load() != 1 {
					t.Fatalf("shutdown opened the pending transfer route: %+v", route)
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
			if scenario == "zero_budget_released" {
				task := msg
				task.MessageID, task.Text = "task-before-activation", "Continue the work."
				accepted := service.Accept(t.Context(), im.IngressEnvelope{Message: task})
				if accepted.Disposition != im.ReceiveRetryable || accepted.Reason != "route_changing" {
					t.Fatalf("task crossed the activation barrier: %+v", accepted)
				}
				if _, err := service.store.lookupCommittedBusiness(task.IMType, task.AccountID, task.MessageID); !errors.Is(err, errIngressMissing) {
					t.Fatalf("blocked task was persisted: %v", err)
				}
			}
			if scenario == "unrelated_unknown" {
				// Stop the worker so it cannot settle the parameterless Received record
				// before the fixture marks it Unknown; restart once the fixture is in place.
				service.Close()
				route, _ := service.store.GetRoute(start.Identity())
				other := mustAcceptIngress(t, service.store, IngressRecord{Platform: msg.IMType, AccountID: msg.AccountID, ChatID: msg.ChatID, SenderID: msg.SenderID, BusinessID: "other", Kind: "control", Text: "other", AuthorizationDigest: route.AuthorizationDigest, RouteRevision: route.Revision, WorkspaceID: route.WorkspaceID})
				if err := service.store.UpdateRecord(t.Context(), other.RecordID, []im.IngressState{im.IngressReceived}, func(rec *IngressRecord) error {
					rec.State = im.IngressUnknown
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				service = NewIngressService(r.ingressStore, r)
				if err := service.Start(t.Context()); err != nil {
					t.Fatal(err)
				}
				if err := service.PrepareAccount(t.Context(), msg.IMType, msg.AccountID); err != nil {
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
			ready := status
			ready.CheckpointID = "checkpoint-sample"
			installIngressPausedTarget(r.mgr, key, ready)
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
							status.State, status.CheckpointID = "released", "checkpoint-sample"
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
				wantPhase := "changing"
				if scenario == "released" {
					wantPhase = "active"
				}
				waitIngressCondition(t, func() bool {
					route, _ := r.ingressStore.GetRoute(id)
					return route.Phase == wantPhase
				})
			}
			wantQueries := int32(1)
			wantGuard := "draining"
			switch scenario {
			case "released":
				wantQueries, wantGuard = 3, transferStateActivated
				waitIngressCondition(t, func() bool { return ingressTakeoverNotice(r, "State: activated") })
				if !ingressTakeoverNotice(r, "State: occupied") || m.pins.Get(pinKeyForBinding(key)) != original.SessionID || m.transferBlocked(key) {
					t.Fatal("missing progress, confirmed pin, or open binding")
				}
			case "timeout":
				waitIngressCondition(t, func() bool { return ingressTakeoverNotice(r, "Wait budget expired") })
			case "unknown":
				wantGuard = "status_unknown"
				waitIngressCondition(t, func() bool { return ingressTakeoverNotice(r, "State: status_unknown") })
			case "mismatched_receipt":
				waitIngressCondition(t, func() bool { return ingressTakeoverNotice(r, "no longer matches this transfer") })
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

// Like /resume, a takeover replaces the chat's idle process after the source
// preflight succeeds, instead of refusing because the chat was used before.
func TestIngressTakeoverReplacesIdleChatProcess(t *testing.T) {
	r, msg, key := ingressTakeoverFixture(t)
	s := startTakeoverIngress(t, r, msg)
	t.Cleanup(func() { r.mgr.StopAll(time.Second) })
	cfg := *r.mgr.Config()
	cfg.ChordPath = makeReadyChordBinary(t, "session-1")
	r.mgr.store.snapshot.Store(&cfg)
	old, err := r.mgr.GetOrSpawnForKey(key)
	if err != nil {
		t.Fatal(err)
	}
	waitIngressCondition(t, func() bool { return old.InputReceiptIdentity().RuntimeID != "" })
	r.mgr.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
		status := TransferStatus{TransferID: req.TransferID, SessionID: req.SessionID, SourceRuntimeID: "source", SourceSessionEpoch: 2, Workspace: req.Workspace, TargetKind: "gateway", TargetInstanceID: req.TargetInstanceID, State: "draining"}
		if req.Action == transferStatePreflight {
			status.State = req.Action
		}
		return status, nil
	}
	dispatchTakeoverInput(t, s, msg, "takeover-over-idle", "/takeover session --timeout 0", im.IngressSubmitted)
	guard, ok, err := r.mgr.transfers.Get(key)
	if err != nil || !ok || guard.Direction != "incoming" || old.Alive() || r.mgr.GetProcessForKey(key) != nil {
		t.Fatalf("takeover did not replace the idle process: guard=%+v ok=%v err=%v alive=%v", guard, ok, err, old.Alive())
	}
}

func TestIngressTakeoverExplainsRejectedPreflight(t *testing.T) {
	// Codes and messages follow Chord's takeover preflight.
	for _, tc := range []struct{ code, message, reason, notice string }{
		{"restore_failed", "restore_failed: session directory unavailable", "takeover_session_not_found", "Chord found no session missing"},
		{"restore_failed", "restore_failed: saved working directory unavailable", "takeover_restore_blocked", "saved metadata or working directory"},
		{"target_not_ready", "target_not_ready: load roles", "takeover_target_not_ready", "configuration or roles"},
		{"status_unknown", "source endpoint was not found", "takeover_source_not_found", "No running Chord process holds session missing"},
		{"wrong_owner_kind", "only TUI and gateway-managed headless can transfer to each other", "takeover_wrong_owner_kind", "Takeover only moves a TUI session"},
		{"wrong_workspace", "source belongs to another workspace", "takeover_wrong_workspace", "in another workspace"},
		{"lock_busy", "lock busy", "takeover_preflight_rejected", "Chord did not accept the takeover"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			r, msg, _ := ingressTakeoverFixture(t)
			s := startTakeoverIngress(t, r, msg)
			r.mgr.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
				status := TransferStatus{TransferID: req.TransferID, SessionID: req.SessionID, Workspace: req.Workspace, State: transferStatePreflight, ErrorCode: tc.code, Message: tc.message}
				return status, errors.New(tc.message)
			}
			got := dispatchTakeoverInput(t, s, msg, "takeover-"+tc.reason, "/takeover missing", im.IngressRejected)
			if got.Reason != tc.reason {
				t.Fatalf("reason = %q, want %q", got.Reason, tc.reason)
			}
			waitIngressCondition(t, func() bool { return ingressTakeoverNotice(r, tc.notice) })
		})
	}
}
