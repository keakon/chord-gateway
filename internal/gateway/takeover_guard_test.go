package gateway

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/keakon/chord-gateway/internal/im"
)

type takeoverGuardEnv struct {
	t       *testing.T
	m       *ChordManager
	p       *ChordProcess
	r       *NotificationRouter
	adapter *stubIMAdapter
	key     string
	msg     im.IncomingMessage

	mu        sync.Mutex
	actions   []string
	preflight func(takeoverRequest) (TransferStatus, error)
}

func newTakeoverGuardEnv(t *testing.T, withProcess bool) *takeoverGuardEnv {
	t.Helper()
	m, p, _ := newTakeoverTestProcess(t)
	if !withProcess {
		delete(m.procs, p.key)
		p = nil
	}
	e := &takeoverGuardEnv{t: t, m: m, p: p, key: (processKey{workspaceID: "test", imType: "wechat", chatID: "chat"}).String()}
	e.r = NewNotificationRouter(m)
	e.adapter = &stubIMAdapter{typ: "wechat"}
	e.r.SetAdapter(e.adapter)
	t.Cleanup(e.r.Close)
	e.r.ingressStore = testIngressStore(t)
	identity := im.ChatIdentity{Platform: "wechat", AccountID: "bot", ChatID: "chat"}
	if _, err := e.r.ingressStore.EnsureRoute(context.Background(), identity, "digest", "test", ""); err != nil {
		t.Fatal(err)
	}
	e.msg = im.IncomingMessage{IMType: "wechat", ChatID: "chat"}
	e.msg.SetAdmissionTicket(&im.AdmissionTicket{Identity: identity})
	m.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
		e.mu.Lock()
		e.actions = append(e.actions, req.Action)
		preflight := e.preflight
		e.mu.Unlock()
		status := TransferStatus{TransferID: req.TransferID, SessionID: req.SessionID, SourceRuntimeID: "source", SourceSessionEpoch: 3, Workspace: m.Config().Workspaces[0].Path, TargetKind: "gateway", TargetInstanceID: req.TargetInstanceID, State: req.Action}
		switch req.Action {
		case transferStatePreflight:
			if preflight != nil {
				return preflight(req)
			}
			return status, nil
		case "start":
			status.State = "draining"
			return status, nil
		}
		return TransferStatus{}, errors.New("status unavailable")
	}
	return e
}

func (e *takeoverGuardEnv) guard(record sessionTransfer) {
	e.t.Helper()
	if err := e.m.transfers.update(e.key, &record, ""); err != nil {
		e.t.Fatal(err)
	}
}

func (e *takeoverGuardEnv) calls() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.actions...)
}

func (e *takeoverGuardEnv) dispatch(session string) DispatchResult {
	e.t.Helper()
	cmd := im.IMCommand{Type: "takeover", Action: "start", SessionID: session, Timeout: new(time.Duration)}
	return e.r.dispatchIngressTakeover(context.Background(), e.msg, e.key, cmd, e.r.takeoverRefreshTarget(e.key))
}

// console sends /takeover through the console entry and waits until the
// takeover either replaced the guard or replied without starting.
func (e *takeoverGuardEnv) console(session string, wantStart bool) {
	e.t.Helper()
	e.r.handleTakeover(&e.m.Config().Workspaces[0], "chat", e.key, parseTakeoverCommand(session+" --timeout 0"))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		started := false
		for _, action := range e.calls() {
			started = started || action == "start"
		}
		if started == wantStart && (wantStart || len(e.adapter.sentMessages()) > 0) {
			if wantStart {
				// Let the start observer finish its zero budget.
				time.Sleep(50 * time.Millisecond)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	e.t.Fatalf("console takeover did not settle: calls=%v messages=%#v", e.calls(), e.adapter.sentMessages())
}

func (e *takeoverGuardEnv) requireReplacedBy(session string) {
	e.t.Helper()
	guard, ok, err := e.m.transfers.Get(e.key)
	if err != nil || !ok || guard.Direction != "incoming" || guard.Status.SessionID != session || guard.Status.TransferID == "transfer-1" {
		e.t.Fatalf("guard was not replaced by the new takeover: %#v, %v", guard, err)
	}
}

func outgoingTakeoverRecord(state string) sessionTransfer {
	record := takeoverTestRecord(state)
	record.Status.SessionID = "session-1"
	return record
}

func activatedTakeoverRecord() sessionTransfer {
	record := takeoverTestRecord(transferStateActivated)
	record.Direction, record.Status.TargetKind = "incoming", "gateway"
	record.Status.SessionID = "session-1"
	return record
}

// A takeover that already finished leaves the chat open for the next one.
// Before, an activated guard refused every later /takeover as transfer_busy.
func TestTakeoverReplacesActivatedTransfer(t *testing.T) {
	t.Run("ingress", func(t *testing.T) {
		e := newTakeoverGuardEnv(t, true)
		e.guard(activatedTakeoverRecord())
		got := e.dispatch("session-2")
		if got.State != im.IngressSubmitted || got.Reason != "transfer_pending" {
			t.Fatalf("result=%+v calls=%v", got, e.calls())
		}
		e.requireReplacedBy("session-2")
		if e.m.GetProcessForKey(e.key) == e.p {
			t.Fatal("idle restored target was not replaced")
		}
	})
	t.Run("console", func(t *testing.T) {
		e := newTakeoverGuardEnv(t, true)
		e.guard(activatedTakeoverRecord())
		e.console("session-2", true)
		e.requireReplacedBy("session-2")
	})
}

// A local outgoing transfer whose preparation never reached the store hides
// the stored activation. Replacing the guard must still expect the stored
// transfer; before, the takeover stopped the old process and then failed to
// commit its guard.
func TestTakeoverReplacesActivationBehindLocalPreparation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state string
		alive bool
	}{
		{name: "prepare failed", state: transferStatePrepareFailed, alive: true},
		{name: "source exited", state: "preparing"},
	} {
		for _, entry := range []string{"ingress", "console"} {
			t.Run(tc.name+"/"+entry, func(t *testing.T) {
				e := newTakeoverGuardEnv(t, true)
				e.guard(activatedTakeoverRecord())
				local := outgoingTakeoverRecord(tc.state).Status
				local.TransferID = "transfer-local"
				e.p.mu.Lock()
				e.p.transfer, e.p.state.Transfer = &local, &local
				if !tc.alive {
					e.p.stdin, e.p.exited = nil, true
				}
				e.p.mu.Unlock()
				if g, _, err := e.m.takeoverGuardSnapshot(e.key); err != nil || g.verdict != takeoverGuardReplace || g.record.Status.TransferID != "transfer-local" {
					t.Fatalf("local preparation did not decide the guard: %+v err=%v", g, err)
				}
				if entry == "ingress" {
					if got := e.dispatch("session-2"); got.State != im.IngressSubmitted || got.Reason != "transfer_pending" {
						t.Fatalf("result=%+v calls=%v", got, e.calls())
					}
				} else {
					e.console("session-2", true)
				}
				e.requireReplacedBy("session-2")
				if e.m.GetProcessForKey(e.key) == e.p {
					t.Fatal("local source still owns the binding")
				}
			})
		}
	}
}

// The first transfer keeps the chat while its live source is still moving the
// session; a second takeover is refused without contacting any source.
func TestTakeoverWaitsForLiveOutgoingSource(t *testing.T) {
	for _, state := range []string{"preparing", "draining", "saving"} {
		t.Run(state, func(t *testing.T) {
			e := newTakeoverGuardEnv(t, true)
			e.guard(outgoingTakeoverRecord(state))
			if got := e.dispatch("session-2"); got.State != im.IngressRejected || got.Reason != "transfer_busy" || len(e.calls()) != 0 {
				t.Fatalf("result=%+v calls=%v", got, e.calls())
			}
			e.console("session-2", false)
			text := e.adapter.lastMessage().text
			requireContains(t, text, "is moving to another Chord process")
			if strings.Contains(text, "/takeover status") {
				t.Fatalf("busy reply asks the user to inspect the transfer: %q", text)
			}
			if len(e.calls()) != 0 || e.m.GetProcessForKey(e.key) != e.p {
				t.Fatalf("busy takeover touched the source: calls=%v", e.calls())
			}
			if guard, _, _ := e.m.transfers.Get(e.key); guard.Status.TransferID != "transfer-1" {
				t.Fatalf("busy takeover replaced the guard: %#v", guard)
			}
		})
	}
}

// A source with unconfirmed input cannot be abandoned, including when its
// outgoing transfer has ended or failed.
func TestTakeoverPreservesOutgoingSourceWithUnconfirmedInput(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state string
		alive bool
	}{
		{name: "released", state: "released", alive: true},
		{name: "source exited", state: "draining"},
	} {
		for _, entry := range []string{"ingress", "console"} {
			t.Run(tc.name+"/"+entry, func(t *testing.T) {
				e := newTakeoverGuardEnv(t, true)
				record := outgoingTakeoverRecord(tc.state)
				e.guard(record)
				e.p.mu.Lock()
				e.p.transfer = &record.Status
				e.p.state.Transfer = &record.Status
				e.p.pendingInputs = map[string]struct{}{"input-1": {}}
				if !tc.alive {
					e.p.stdin, e.p.exited = nil, true
				}
				e.p.mu.Unlock()
				if entry == "ingress" {
					got := e.dispatch("session-2")
					if got.State != im.IngressRejected || got.Reason != "undelivered_inputs" {
						t.Fatalf("result=%+v calls=%v", got, e.calls())
					}
				} else {
					e.console("session-2", false)
				}
				current, ok, err := e.m.transfers.Get(e.key)
				if err != nil || !ok || current.Status.TransferID != record.Status.TransferID {
					t.Fatalf("outgoing guard was replaced: record=%+v ok=%v err=%v", current, ok, err)
				}
				if e.m.GetProcessForKey(e.key) != e.p {
					t.Fatal("old source no longer owns the binding")
				}
				e.p.mu.RLock()
				stopped := e.p.stoppedByGateway
				e.p.mu.RUnlock()
				if stopped {
					t.Fatal("old source was stopped")
				}
				if len(e.calls()) != 0 {
					t.Fatalf("takeover contacted Chord after input rejection: %v", e.calls())
				}
			})
		}
	}
}

// A retryable save failure must retain its source so the original process can
// retry the checkpoint rather than being killed by a new takeover.
func TestTakeoverPreservesSaveFailedOutgoingSource(t *testing.T) {
	for _, entry := range []string{"ingress", "console"} {
		t.Run(entry, func(t *testing.T) {
			e := newTakeoverGuardEnv(t, true)
			record := outgoingTakeoverRecord("save_failed")
			record.Status.RecoverableAction = "retry-save"
			e.guard(record)
			e.p.mu.Lock()
			e.p.transfer, e.p.state.Transfer = &record.Status, &record.Status
			e.p.mu.Unlock()

			if entry == "ingress" {
				if got := e.dispatch("session-2"); got.State != im.IngressRejected || got.Reason != "transfer_busy" {
					t.Fatalf("result=%+v calls=%v", got, e.calls())
				}
			} else {
				e.console("session-2", false)
				requireContains(t, e.adapter.lastMessage().text, "save")
			}
			current, ok, err := e.m.transfers.Get(e.key)
			if err != nil || !ok || current.Status.TransferID != record.Status.TransferID {
				t.Fatalf("retryable guard was replaced: record=%+v ok=%v err=%v", current, ok, err)
			}
			if e.m.GetProcessForKey(e.key) != e.p || len(e.calls()) != 0 {
				t.Fatalf("source changed or Chord was contacted: process=%p calls=%v", e.m.GetProcessForKey(e.key), e.calls())
			}
			e.p.mu.RLock()
			stopped := e.p.stoppedByGateway
			e.p.mu.RUnlock()
			if stopped {
				t.Fatal("save_failed source was stopped")
			}
		})
	}
}

// A source that saved the session releases it a moment later. The takeover
// waits for that instead of asking the user to retry.
func TestTakeoverWaitsForSavedSourceToRelease(t *testing.T) {
	for _, release := range []bool{true, false} {
		t.Run(map[bool]string{true: "released", false: "still saved"}[release], func(t *testing.T) {
			previous := takeoverSettleTimeout
			takeoverSettleTimeout = 200 * time.Millisecond
			t.Cleanup(func() { takeoverSettleTimeout = previous })
			e := newTakeoverGuardEnv(t, true)
			record := outgoingTakeoverRecord("saved")
			e.guard(record)
			e.p.mu.Lock()
			e.p.transfer = &record.Status
			e.p.mu.Unlock()
			if release {
				go func() {
					time.Sleep(20 * time.Millisecond)
					released := record.Status
					released.State = "released"
					e.p.mu.Lock()
					e.p.transfer = &released
					e.p.mu.Unlock()
				}()
			}
			got := e.dispatch("session-2")
			if !release {
				if got.State != im.IngressRejected || got.Reason != "transfer_busy" || len(e.calls()) != 0 {
					t.Fatalf("result=%+v calls=%v", got, e.calls())
				}
				return
			}
			if got.State != im.IngressSubmitted {
				t.Fatalf("result=%+v calls=%v", got, e.calls())
			}
			e.requireReplacedBy("session-2")
		})
	}
}

// A guard that ends while the source is checked leaves the chat free. Before,
// the stale replacement failed and reported transfer_guard_commit_unknown.
func TestTakeoverProceedsWhenGuardEndsDuringPreflight(t *testing.T) {
	e := newTakeoverGuardEnv(t, false)
	record := activatedTakeoverRecord()
	e.guard(record)
	e.preflight = func(req takeoverRequest) (TransferStatus, error) {
		if err := e.m.transfers.update(e.key, nil, record.Status.TransferID); err != nil {
			t.Error(err)
		}
		return TransferStatus{TransferID: req.TransferID, SessionID: req.SessionID, SourceRuntimeID: "source", SourceSessionEpoch: 3, Workspace: e.m.Config().Workspaces[0].Path, TargetKind: "gateway", TargetInstanceID: req.TargetInstanceID, State: transferStatePreflight}, nil
	}
	if got := e.dispatch("session-2"); got.State != im.IngressSubmitted {
		t.Fatalf("result=%+v calls=%v", got, e.calls())
	}
	e.requireReplacedBy("session-2")
}

// IM chats get the same idempotent reply as the console when the requested
// session already runs in this chat, including when a takeover completes while
// the repeated request is checked. A session in another chat is still refused.
func TestIngressTakeoverIsIdempotentForRunningSession(t *testing.T) {
	wrongOwner := func(req takeoverRequest) (TransferStatus, error) {
		status := TransferStatus{TransferID: req.TransferID, SessionID: req.SessionID, ErrorCode: "wrong_owner_kind", Message: "runtime is not gateway-managed"}
		return status, errors.New("wrong_owner_kind: runtime is not gateway-managed")
	}
	t.Run("ordinary session", func(t *testing.T) {
		e := newTakeoverGuardEnv(t, true)
		if got := e.dispatch("session-1"); got.State != im.IngressCompleted || len(e.calls()) != 0 {
			t.Fatalf("result=%+v calls=%v", got, e.calls())
		}
	})
	t.Run("activated session", func(t *testing.T) {
		e := newTakeoverGuardEnv(t, true)
		e.guard(activatedTakeoverRecord())
		if got := e.dispatch("session-1"); got.State != im.IngressCompleted || len(e.calls()) != 0 {
			t.Fatalf("result=%+v calls=%v", got, e.calls())
		}
	})
	t.Run("completed during preflight", func(t *testing.T) {
		e := newTakeoverGuardEnv(t, true)
		e.preflight = func(req takeoverRequest) (TransferStatus, error) {
			e.p.mu.Lock()
			e.p.state.SessionID = req.SessionID
			e.p.mu.Unlock()
			return wrongOwner(req)
		}
		if got := e.dispatch("session-2"); got.State != im.IngressCompleted {
			t.Fatalf("result=%+v calls=%v", got, e.calls())
		}
	})
	t.Run("another chat", func(t *testing.T) {
		e := newTakeoverGuardEnv(t, true)
		e.preflight = wrongOwner
		if got := e.dispatch("session-2"); got.State != im.IngressRejected || got.Reason != "takeover_wrong_owner_kind" {
			t.Fatalf("result=%+v calls=%v", got, e.calls())
		}
	})
}

// A chat whose transfer storage failed is blocked even if its process looks
// idle, so a failed preflight never reports the session as running here.
func TestTakeoverPreflightFailureRespectsBlockedStorage(t *testing.T) {
	e := newTakeoverGuardEnv(t, true)
	e.preflight = func(req takeoverRequest) (TransferStatus, error) {
		e.m.transfers.failClosed(errors.New("disk unavailable"))
		e.p.mu.Lock()
		e.p.state.SessionID = req.SessionID
		e.p.mu.Unlock()
		return TransferStatus{TransferID: req.TransferID, SessionID: req.SessionID, ErrorCode: "wrong_owner_kind"}, errors.New("wrong_owner_kind")
	}
	e.r.prepareIncomingTakeover(&e.m.Config().Workspaces[0], "chat", e.key, parseTakeoverCommand("session-2"), testChatOperation(t, e.m, e.key))
	if text := e.adapter.lastMessage().text; strings.Contains(text, "already running") {
		t.Fatalf("blocked chat reported the session as running: %q", text)
	}
}

func TestTransferGuardTextNeverAsksToInspectStatus(t *testing.T) {
	hint := plainCommandHint
	for _, direction := range []string{"outgoing", "incoming"} {
		for _, state := range []string{"preparing", "draining", "saving", "saved", "released", "save_failed", "waiting_source", "status_unknown", transferStatePrepareFailed} {
			for _, alive := range []bool{true, false} {
				record := takeoverTestRecord(state)
				record.Direction = direction
				text := transferGuardText(takeoverGuard{record: record, exists: true, stored: true, sourceAlive: alive}, hint)
				if strings.Contains(text, "/takeover status") || !strings.Contains(text, "/new") {
					t.Errorf("%s %s alive=%v: %q", direction, state, alive, text)
				}
			}
		}
	}
	released := transferGuardText(takeoverGuard{record: takeoverTestRecord("released"), exists: true, stored: true, sourceAlive: true}, hint)
	requireContains(t, released, "/takeover session-1")
}
