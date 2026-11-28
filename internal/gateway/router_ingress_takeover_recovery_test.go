package gateway

import (
	"context"
	"errors"
	"testing"

	"github.com/keakon/chord-gateway/internal/im"
)

func startTakeoverIngress(t *testing.T, r *NotificationRouter, msg im.IncomingMessage) *IngressService {
	t.Helper()
	s := NewIngressService(r.ingressStore, r)
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if err := s.PrepareAccount(t.Context(), msg.IMType, msg.AccountID); err != nil {
		t.Fatal(err)
	}
	return s
}

func dispatchTakeoverInput(t *testing.T, s *IngressService, msg im.IncomingMessage, id, command string, want im.IngressState) IngressRecord {
	t.Helper()
	msg.MessageID, msg.Text = id, command
	got := s.Accept(t.Context(), im.IngressEnvelope{Message: msg})
	if got.Disposition != im.ReceiveAccepted {
		t.Fatal(got)
	}
	var rec IngressRecord
	waitIngressCondition(t, func() bool {
		rec, _ = s.store.Get(got.RecordID)
		return rec.State != im.IngressReceived && rec.State != im.IngressDispatching
	})
	if rec.State != want {
		t.Fatalf("%s: state=%s reason=%s, want %s", command, rec.State, rec.Reason, want)
	}
	return rec
}

func seedTakeoverUnknown(t *testing.T, s *IngressStore, msg im.IncomingMessage, business, transferID, digest, reason string) string {
	t.Helper()
	if err := s.lock(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer s.mu.Unlock()
	identity := msg.AdmissionTicket().Identity
	route, ok := s.routes[identity]
	if !ok {
		t.Fatal("route not found")
	}
	route.Sequence++
	s.routes[identity] = route
	now := s.now()
	recordID := newIngressID()
	rec := IngressRecord{
		RecordID:            recordID,
		RequestID:           "im-" + recordID,
		Platform:            msg.IMType,
		AccountID:           msg.AccountID,
		ChatID:              msg.ChatID,
		SenderID:            msg.SenderID,
		BusinessID:          business,
		AuthorizationDigest: digest,
		WorkspaceID:         route.WorkspaceID,
		SessionID:           route.SessionID,
		RouteRevision:       route.Revision,
		Sequence:            route.Sequence,
		Kind:                "control",
		State:               im.IngressUnknown,
		Reason:              reason,
		ControlTarget:       &im.IngressControlTarget{TransferID: transferID},
		ReceivedAt:          now,
		UpdatedAt:           now,
	}
	s.save(rec, -1)
	s.business[compositeKey(rec.Platform, rec.AccountID, rec.BusinessID)] = rec.RecordID
	s.signal()
	return rec.RecordID
}

func TestIngressTakeoverReconcilesTargetOnlyAfterActivation(t *testing.T) {
	r, msg, key := ingressTakeoverFixture(t)
	s := startTakeoverIngress(t, r, msg)
	var source TransferStatus
	starts, queries := 0, 0
	r.mgr.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
		switch req.Action {
		case transferStatePreflight:
			source = TransferStatus{TransferID: req.TransferID, SessionID: req.SessionID, SourceRuntimeID: "source", SourceSessionEpoch: 2, Workspace: req.Workspace, TargetKind: "gateway", TargetInstanceID: req.TargetInstanceID, State: req.Action}
			return source, nil
		case "start":
			starts++
			return TransferStatus{}, errors.New("receipt lost")
		case "status":
			queries++
			source.State, source.CheckpointID = "released", "checkpoint"
			return source, nil
		}
		return TransferStatus{}, errors.New("unexpected takeover action")
	}
	start := dispatchTakeoverInput(t, s, msg, "start", "/takeover session --timeout 0", im.IngressUnknown)
	released := source
	released.CheckpointID = "checkpoint"
	installIngressPausedTarget(r.mgr, key, released)
	p := r.mgr.GetProcessForKey(key)
	p.mu.Lock()
	confirmed := p.stdin
	p.stdin = ingressTakeoverTargetWriter(func([]byte) (int, error) { return 0, errors.New("target disconnected") })
	p.mu.Unlock()
	failed := dispatchTakeoverInput(t, s, msg, "status-failed", "/takeover status", im.IngressUnknown)
	start, _ = s.store.Get(start.RecordID)
	if failed.Reason != "target_activation_unconfirmed" || start.State != im.IngressSubmitted || start.Reason != "transfer_confirmed" || !r.mgr.transferBlocked(key) {
		t.Fatalf("release did not distinguish source from target: start=%+v status=%+v", start, failed)
	}
	again := dispatchTakeoverInput(t, s, msg, "status-still-failed", "/takeover status", im.IngressUnknown)
	failed, _ = s.store.Get(failed.RecordID)
	if failed.State != im.IngressUnknown || again.Reason != failed.Reason {
		t.Fatalf("failed retry resolved the first activation: first=%+v second=%+v", failed, again)
	}
	p.mu.Lock()
	p.stdin = confirmed
	p.mu.Unlock()
	dispatchTakeoverInput(t, s, msg, "status-recovered", "/takeover status", im.IngressCompleted)
	for _, id := range []string{failed.RecordID, again.RecordID} {
		rec, _ := s.store.Get(id)
		if rec.State != im.IngressCompleted || rec.Reason != "target_activation_confirmed" {
			t.Fatalf("did not reconcile successful activation: %+v", rec)
		}
	}
	// A receipt may become unknown after its activation was already durable.
	// Rechecking that binding must not start a second transfer or ask the source.
	late := seedTakeoverUnknown(t, s.store, msg, "late", source.TransferID, start.AuthorizationDigest, "target_restore_unconfirmed")
	dispatchTakeoverInput(t, s, msg, "already-activated", "/takeover status", im.IngressCompleted)
	rec, _ := s.store.Get(late)
	if rec.State != im.IngressCompleted || rec.Reason != "target_activation_confirmed" || starts != 1 || queries != 1 || r.mgr.transferBlocked(key) {
		t.Fatalf("activated status: rec=%+v starts=%d queries=%d", rec, starts, queries)
	}
}

func TestIngressTakeoverReadOnlyStatusDoesNotCreateUnknown(t *testing.T) {
	for _, tc := range []struct {
		name, source, wantState, notice string
		cliError, mismatch              bool
	}{
		{"unreachable", "", "draining", "last locally recorded state", true, false},
		{"different runtime", "saved", "draining", "did not match this transfer", false, true},
		{"ambiguous release", "released", "draining", "could not be confirmed", true, false},
		{"failed save", "save_failed", "save_failed", "State: save_failed", true, false},
		{"unknown checkpoint", "status_unknown", "status_unknown", "State: status_unknown", true, false},
		{"no error diagnostic", "status_unknown", "status_unknown", "State: status_unknown", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, msg, key := ingressTakeoverFixture(t)
			record := takeoverTestRecord("draining")
			record.Direction = "incoming"
			record.Status.TargetKind = "gateway"
			record.Interrupted = true
			if err := r.mgr.transfers.update(key, &record, ""); err != nil {
				t.Fatal(err)
			}
			route, err := r.ingressStore.GetRoute(msg.AdmissionTicket().Identity)
			if err != nil {
				t.Fatal(err)
			}
			old := seedTakeoverUnknown(t, r.ingressStore, msg, "old-start", record.Status.TransferID, route.AuthorizationDigest, "takeover_receipt_identity_mismatch")
			r.mgr.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
				if req.Action != "status" {
					t.Errorf("unexpected source mutation: %s", req.Action)
				}
				var err error
				if tc.cliError {
					err = errors.New("status diagnostic")
				}
				if tc.source == "" {
					return TransferStatus{}, err
				}
				status := record.Status
				status.State = tc.source
				if tc.mismatch {
					status.SourceRuntimeID = "replacement"
				}
				return status, err
			}
			s := startTakeoverIngress(t, r, msg)
			dispatchTakeoverInput(t, s, msg, "status", "/takeover status", im.IngressCompleted)
			got, ok, err := r.mgr.transfers.Get(key)
			original, _ := s.store.Get(old)
			if err != nil || !ok || got.Status.State != tc.wantState || !got.Interrupted || original.State != im.IngressUnknown || r.mgr.GetProcessForKey(key) != nil {
				t.Fatalf("guard=%+v original=%+v err=%v", got, original, err)
			}
			waitIngressCondition(t, func() bool {
				return ingressTakeoverNotice(r, tc.notice) && ingressTakeoverNotice(r, "Transfer interrupted by independent process termination.")
			})
		})
	}
}

func TestIngressTakeoverReconciliationScope(t *testing.T) {
	r, msg, _ := ingressTakeoverFixture(t)
	store := r.ingressStore
	route, err := store.GetRoute(msg.AdmissionTicket().Identity)
	if err != nil {
		t.Fatal(err)
	}
	transfer, digest := "transfer", route.AuthorizationDigest
	target := seedTakeoverUnknown(t, store, msg, "matching", transfer, digest, "target_activation_unconfirmed")
	other := []string{
		seedTakeoverUnknown(t, store, msg, "other-transfer", "other", digest, "target_activation_unconfirmed"),
		seedTakeoverUnknown(t, store, msg, "old-auth", transfer, "other", "target_restore_unconfirmed"),
		seedTakeoverUnknown(t, store, msg, "other-control", transfer, digest, "control_outcome_unknown"),
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := r.resolveIngressTakeoverUnknown(ctx, msg, transfer, im.IngressCompleted); !errors.Is(err, context.Canceled) {
		t.Fatalf("reconciliation hid a failed update: %v", err)
	}
	if rec, _ := store.Get(target); rec.State != im.IngressUnknown {
		t.Fatal("failed reconciliation settled activation")
	}
	if err := r.resolveIngressTakeoverUnknown(t.Context(), msg, transfer, im.IngressCompleted); err != nil {
		t.Fatal(err)
	}
	for _, id := range other {
		if rec, _ := store.Get(id); rec.State != im.IngressUnknown {
			t.Fatalf("unrelated record was resolved: %+v", rec)
		}
	}
}
