package gateway

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

func TestIngressSessionReplacementFailureRetainsPendingTransferBarrier(t *testing.T) {
	r, msg, key := ingressTakeoverFixture(t)
	s := startTakeoverIngress(t, r, msg)
	record := takeoverTestRecord("draining")
	record.Direction, record.Status.TargetKind = "incoming", "gateway"
	record.Status.Workspace = r.getConfig().Workspaces[0].Path
	if err := r.mgr.transfers.update(key, &record, ""); err != nil {
		t.Fatal(err)
	}
	dispatchTakeoverInput(t, s, msg, "replace-pending", "/new", im.IngressRejected)
	route, err := s.store.GetRoute(msg.AdmissionTicket().Identity)
	if err != nil || route.Phase != "changing" {
		t.Fatalf("failed replacement opened pending transfer route: %+v err=%v", route, err)
	}
	task := msg
	task.MessageID, task.Text = "task-after-failed-replacement", "Continue the work."
	accepted := s.Accept(t.Context(), im.IngressEnvelope{Message: task})
	if accepted.Disposition != im.ReceiveRetryable || accepted.Reason != "route_changing" {
		t.Fatalf("task crossed the pending transfer barrier: %+v", accepted)
	}
	if _, err := s.store.lookupCommittedBusiness(task.IMType, task.AccountID, task.MessageID); !errors.Is(err, errIngressMissing) {
		t.Fatalf("task blocked by failed replacement was persisted: %v", err)
	}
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
