package gateway

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/keakon/chord-gateway/internal/im"
)

func fastTakeoverFollow(m *ChordManager) { m.takeoverFollowBase = 5 * time.Millisecond }

func incomingTakeoverRecord(state string) sessionTransfer {
	record := takeoverTestRecord(state)
	record.Direction, record.Status.TargetKind = "incoming", "gateway"
	return record
}

func countMessages(messages []sentMessage, text string) int {
	n := 0
	for _, message := range messages {
		if strings.Contains(message.text, text) {
			n++
		}
	}
	return n
}

// A wait budget only decides when the chat hears that the transfer is still
// running; the gateway keeps following it and retries a check it could not
// confirm, so the user never has to ask for status.
func TestTakeoverFollowContinuesAfterBudget(t *testing.T) {
	e := newTakeoverGuardEnv(t, false)
	fastTakeoverFollow(e.m)
	record := incomingTakeoverRecord("waiting_source")
	e.guard(record)
	var queries atomic.Int32
	e.m.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
		status := record.Status
		if req.Action == "start" {
			status.State = "draining"
			return status, nil
		}
		switch queries.Add(1) {
		case 1:
			return TransferStatus{}, errors.New("coordinator disconnected")
		case 2:
			status.State = "draining"
			return status, nil
		}
		status.State = transferStatePrepareFailed
		return status, nil
	}
	e.r.followTakeover(&e.m.Config().Workspaces[0], "chat", e.key, true, new(time.Duration), testChatOperation(t, e.m, e.key), nil, record.Status.TransferID)
	messages := e.adapter.sentMessages()
	if queries.Load() != 3 || countMessages(messages, "Wait budget expired") != 1 || countMessages(messages, "Outcome not confirmed yet") != 1 {
		t.Fatalf("queries=%d messages=%#v", queries.Load(), messages)
	}
	requireContains(t, messages[len(messages)-1].text, "Transfer was not accepted")
	if _, ok, _ := e.m.transfers.Get(e.key); ok {
		t.Fatal("settled transfer kept its guard")
	}
}

// An unresolved start is followed until its outcome is known. Before, the
// chat had to send /takeover status to learn it.
func TestIngressTakeoverFollowsUnknownStart(t *testing.T) {
	r, msg, key := ingressTakeoverFixture(t)
	m := r.mgr
	fastTakeoverFollow(m)
	var original TransferStatus
	var queries atomic.Int32
	m.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
		switch req.Action {
		case transferStatePreflight:
			original = TransferStatus{TransferID: req.TransferID, SessionID: req.SessionID, TargetInstanceID: req.TargetInstanceID, SourceRuntimeID: "source", SourceSessionEpoch: 2, Workspace: req.Workspace, TargetKind: "gateway", State: req.Action}
			return original, nil
		case "start":
			return TransferStatus{}, errors.New("disconnected")
		}
		status := original
		status.State = "draining"
		if queries.Add(1) > 1 {
			status.State = transferStatePrepareFailed
		}
		return status, nil
	}
	start := im.IMCommand{Type: "takeover", Action: "start", SessionID: "session", Timeout: new(time.Duration)}
	if result := r.dispatchIngressTakeover(t.Context(), msg, key, start, nil); result.State != im.IngressUnknown {
		t.Fatal(result)
	}
	waitIngressCondition(t, func() bool {
		_, ok, _ := m.transfers.Get(key)
		route, _ := r.ingressStore.GetRoute(msg.AdmissionTicket().Identity)
		return !ok && route.Phase == "active"
	})
	waitIngressCondition(t, func() bool { return ingressTakeoverNotice(r, "State: prepare_failed") })
}

// A zero wait budget replies at once; the gateway still restores the session
// the source released, without waiting for a status query.
func TestIngressTakeoverZeroBudgetRestoresReleasedSession(t *testing.T) {
	r, msg, key := ingressTakeoverFixture(t)
	m := r.mgr
	fastTakeoverFollow(m)
	var original TransferStatus
	m.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
		if req.Action == transferStatePreflight {
			original = TransferStatus{TransferID: req.TransferID, SessionID: req.SessionID, TargetInstanceID: req.TargetInstanceID, SourceRuntimeID: "source", SourceSessionEpoch: 2, Workspace: req.Workspace, TargetKind: "gateway", State: req.Action}
			return original, nil
		}
		status := original
		status.State, status.CheckpointID = "released", "checkpoint-sample"
		if req.Action == "status" && m.GetProcessForKey(key) == nil {
			installIngressPausedTarget(m, key, status)
		}
		return status, nil
	}
	start := im.IMCommand{Type: "takeover", Action: "start", SessionID: "session", Timeout: new(time.Duration)}
	if result := r.dispatchIngressTakeover(t.Context(), msg, key, start, nil); result.State != im.IngressSubmitted {
		t.Fatal(result)
	}
	waitIngressCondition(t, func() bool { return ingressTakeoverNotice(r, "State: activated") })
	waitIngressCondition(t, func() bool {
		route, _ := r.ingressStore.GetRoute(msg.AdmissionTicket().Identity)
		return route.Phase == "active" && !m.transferBlocked(key)
	})
}

// A transfer no observer follows, such as one recorded before a restart, is
// picked up by the resumer once; a transfer already followed is left alone and
// one that needs manual recovery is not polled.
func TestTakeoverResumerFollowsUnobservedTransfer(t *testing.T) {
	for _, tc := range []struct {
		name    string
		claimed bool
		manual  bool
	}{
		{name: "unobserved"},
		{name: "already followed", claimed: true},
		{name: "manual recovery", manual: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTakeoverGuardEnv(t, false)
			fastTakeoverFollow(e.m)
			record := incomingTakeoverRecord("waiting_source")
			if tc.manual {
				record.Status.State, record.Status.RecoverableAction = "status_unknown", transferActionManualRecovery
			}
			e.guard(record)
			var queries atomic.Int32
			e.m.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
				queries.Add(1)
				status := record.Status
				status.State = transferStatePrepareFailed
				return status, nil
			}
			if tc.claimed {
				release, ok := e.r.claimTakeoverFollow(e.key, record.Status.TransferID)
				if !ok {
					t.Fatal("claim failed")
				}
				defer release()
			}
			e.r.resumeTakeoverFollowers()
			if tc.claimed || tc.manual {
				time.Sleep(50 * time.Millisecond)
				if queries.Load() != 0 {
					t.Fatalf("resumer queried %d times", queries.Load())
				}
				return
			}
			waitIngressCondition(t, func() bool {
				_, ok, _ := e.m.transfers.Get(e.key)
				return !ok
			})
			if queries.Load() != 1 {
				t.Fatalf("queries=%d", queries.Load())
			}
		})
	}
}

func TestTakeoverFollowerStopsWhenTransferIsReplaced(t *testing.T) {
	e := newTakeoverGuardEnv(t, false)
	fastTakeoverFollow(e.m)
	record := incomingTakeoverRecord("waiting_source")
	e.guard(record)
	started := make(chan struct{})
	releaseStart := make(chan struct{})
	var queries atomic.Int32
	e.m.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
		if req.Action == "start" {
			close(started)
			<-releaseStart
			return record.Status, nil
		}
		if queries.Add(1) == 1 {
			return record.Status, nil
		}
		return record.Status, nil
	}
	release, ok := e.r.claimTakeoverFollow(e.key, record.Status.TransferID)
	if !ok {
		t.Fatal("claim failed")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.r.followTakeover(&e.m.Config().Workspaces[0], "chat", e.key, true, nil, testChatOperation(t, e.m, e.key), release, record.Status.TransferID)
	}()
	<-started
	replacement := record
	replacement.Status.TransferID = "transfer-2"
	replacement.Status.State = "waiting_source"
	if err := e.m.transfers.replace(e.key, replacement, record.Status.TransferID); err != nil {
		t.Fatal(err)
	}
	close(releaseStart)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("old follower did not stop after transfer replacement")
	}
	if queries.Load() != 0 {
		t.Fatalf("old follower queried replacement transfer: queries=%d", queries.Load())
	}
}

func TestTakeoverFollowerStopsWhenLocalTransferIsReplacedBeforePersistence(t *testing.T) {
	m, p, _ := newTakeoverTestProcess(t)
	r := NewNotificationRouter(m)
	t.Cleanup(r.Close)
	record := takeoverTestRecord(transferStateActivated)
	record.Direction = "incoming"
	record.BindingInstanceID = p.bindingInstanceID
	record.Status.TargetKind = "gateway"
	record.Status.TargetInstanceID = p.bindingInstanceID
	record.Status.SessionID = p.state.SessionID
	if err := m.transfers.update(p.key, &record, ""); err != nil {
		t.Fatal(err)
	}
	local := record.Status
	local.TransferID = "transfer-2"
	local.State = "preparing"
	p.mu.Lock()
	p.transfer = &local
	p.state.Transfer = &local
	p.mu.Unlock()
	var queries atomic.Int32
	m.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
		queries.Add(1)
		return local, nil
	}
	release, ok := r.claimTakeoverFollow(p.key, record.Status.TransferID)
	if !ok {
		t.Fatal("claim failed")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.followTakeover(&m.Config().Workspaces[0], "chat", p.key, false, nil, testChatOperation(t, m, p.key), release, record.Status.TransferID)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("old follower did not stop after local transfer replacement")
	}
	stored, ok, err := m.transfers.Get(p.key)
	if err != nil || !ok || stored.Status.TransferID != record.Status.TransferID || queries.Load() != 0 {
		t.Fatalf("old follower touched the replacement: stored=%+v queries=%d err=%v", stored, queries.Load(), err)
	}
	if state := p.State(); state.Transfer == nil || state.Transfer.TransferID != local.TransferID {
		t.Fatalf("local replacement was changed: %+v", state.Transfer)
	}
}

// After a restart the IM chat gets its released session restored without
// asking, through the same route recovery an explicit status query uses.
func TestIngressTakeoverResumerRestoresAfterRestart(t *testing.T) {
	r, msg, key := ingressTakeoverFixture(t)
	m := r.mgr
	fastTakeoverFollow(m)
	service := NewIngressService(r.ingressStore, r)
	if err := service.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(service.Close)
	ws, err := r.getConfig().ResolveWorkspace(msg.IMType, msg.ChatID)
	if err != nil {
		t.Fatal(err)
	}
	record := incomingTakeoverRecord("released")
	record.Status.Workspace, record.Status.SessionID = ws.Path, "session"
	if err := m.transfers.update(key, &record, ""); err != nil {
		t.Fatal(err)
	}
	m.takeoverCLI = func(_ context.Context, _ string, req takeoverRequest) (TransferStatus, error) {
		status := record.Status
		if m.GetProcessForKey(key) == nil {
			installIngressPausedTarget(m, key, status)
		}
		return status, nil
	}
	r.resumeTakeoverFollowers()
	waitIngressCondition(t, func() bool { return ingressTakeoverNotice(r, "State: activated") })
	waitIngressCondition(t, func() bool { return !m.transferBlocked(key) && !r.takeoverFollowed(key) })
}

// A follower that resumes a transfer adopts the route barrier its previous
// observer left behind, so the chat accepts messages again once the transfer
// ends instead of refusing them as route_changing.
func TestIngressTakeoverResumerReopensOrphanedBarrier(t *testing.T) {
	r, msg, key := ingressTakeoverFixture(t)
	m := r.mgr
	fastTakeoverFollow(m)
	service := NewIngressService(r.ingressStore, r)
	if err := service.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(service.Close)
	id := msg.AdmissionTicket().Identity
	if _, err := r.ingressStore.BeginRouteChange(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	record := incomingTakeoverRecord("waiting_source")
	if err := m.transfers.update(key, &record, ""); err != nil {
		t.Fatal(err)
	}
	m.takeoverCLI = func(context.Context, string, takeoverRequest) (TransferStatus, error) {
		status := record.Status
		status.State = transferStatePrepareFailed
		return status, nil
	}
	r.resumeTakeoverFollowers()
	waitIngressCondition(t, func() bool {
		_, ok, _ := m.transfers.Get(key)
		route, _ := r.ingressStore.GetRoute(id)
		return !ok && route.Phase == "active"
	})
}
