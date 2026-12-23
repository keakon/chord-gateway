package gateway

import (
	"context"
	"time"
)

// takeoverGuardVerdict says what an explicit /takeover start may do with the
// transfer that currently guards its binding. The first transfer wins while it
// is still in progress. Once it completed, failed or was interrupted, a new
// takeover may replace it.
type takeoverGuardVerdict int

const (
	// No transfer guards the binding.
	takeoverGuardFree takeoverGuardVerdict = iota
	// The guard belongs to a finished, failed or interrupted transfer.
	takeoverGuardReplace
	// The guard belongs to a transfer that is still in progress.
	takeoverGuardBusy
	// The local source saved the session and releases it next.
	takeoverGuardSettling
	// Only the remote source knows whether an incoming transfer finished.
	takeoverGuardQuery
)

// takeoverSettleTimeout bounds how long a takeover waits for a source that
// already saved the session to release it. Chord releases right after saving.
func (m *ChordManager) takeoverSettleTimeout() time.Duration {
	if m.takeoverSettleWait > 0 {
		return m.takeoverSettleWait
	}
	return 5 * time.Second
}

// takeoverGuard is the binding's transfer guard as an explicit takeover sees
// it, including a local source preparation not yet persisted.
type takeoverGuard struct {
	record sessionTransfer
	// exists reports a guard, stored or local; stored only the persisted one.
	// storedID names the persisted guard, which a local preparation can hide
	// in record, so replacing the guard must expect storedID.
	exists   bool
	stored   bool
	storedID string
	// sourceAlive reports that the local process of an outgoing guard still
	// runs and owns that transfer.
	sourceAlive bool
	verdict     takeoverGuardVerdict
}

// takeoverGuardLocked reads the guard for an explicit takeover. The caller
// holds the binding lock, or accepts that the result is advisory.
func (m *ChordManager) takeoverGuardLocked(key string, p *ChordProcess) (takeoverGuard, error) {
	record, stored, err := m.transfers.Get(key)
	if err != nil {
		return takeoverGuard{}, err
	}
	g := takeoverGuard{record: record, exists: stored, stored: stored}
	if stored {
		g.storedID = record.Status.TransferID
	}
	if p != nil && (!stored || record.activated()) {
		state := p.State()
		if record.observesLocalSource(state.Transfer, state.BindingInstanceID) {
			g.record = sessionTransfer{Status: *state.Transfer, Direction: "outgoing", BindingInstanceID: state.BindingInstanceID}
			g.exists = true
		}
	}
	if g.exists && g.record.Direction == "outgoing" && p != nil {
		g.record.Status.State, g.sourceAlive = p.outgoingSourceState(g.record)
	}
	g.verdict = takeoverGuardVerdictFor(g)
	return g, nil
}

// takeoverGuardSnapshot reads the guard under the binding lock.
func (m *ChordManager) takeoverGuardSnapshot(key string) (takeoverGuard, *ChordProcess, error) {
	m.lifecycleGate.RLock()
	defer m.lifecycleGate.RUnlock()
	release := m.acquireKeyLock(key)
	defer release()
	p := m.GetProcessForKey(key)
	g, err := m.takeoverGuardLocked(key, p)
	return g, p, err
}

// outgoingSourceState returns the latest state the local source reported for
// record and whether that source still runs. The process reports progress
// before the store persists it.
func (p *ChordProcess) outgoingSourceState(record sessionTransfer) (string, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	state := record.Status.State
	if p.transfer != nil && p.transfer.TransferID == record.Status.TransferID {
		state = p.transfer.State
	}
	active := p.stdin != nil || p.cmd != nil && p.cmd.Process != nil && !p.exited
	owned := record.BindingInstanceID != "" && p.bindingInstanceID == record.BindingInstanceID
	return state, active && owned && !p.stoppedByGateway
}

func takeoverGuardVerdictFor(g takeoverGuard) takeoverGuardVerdict {
	if !g.exists {
		return takeoverGuardFree
	}
	record := g.record
	if record.activated() {
		return takeoverGuardReplace
	}
	switch record.Direction {
	case "outgoing":
		if !g.sourceAlive {
			return takeoverGuardReplace
		}
		switch record.Status.State {
		case "released", transferStatePrepareFailed:
			return takeoverGuardReplace
		case "saved":
			return takeoverGuardSettling
		}
		return takeoverGuardBusy
	case "incoming":
		if record.Status.State == transferStatePrepareFailed ||
			ingressTakeoverDiagnostic(record.Status.State) && record.Status.RecoverableAction == transferActionManualRecovery {
			return takeoverGuardReplace
		}
		return takeoverGuardQuery
	}
	return takeoverGuardBusy
}

// takeoverAbandonsProcess reports that replacing the guard stops p as the
// local side of the replaced transfer, the way /new and /resume abandon it.
// Unconfirmed inputs still prevent abandoning the process.
func takeoverAbandonsProcess(g takeoverGuard, p *ChordProcess) bool {
	if p == nil || g.verdict != takeoverGuardReplace || g.record.activated() {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.ownsTransferLocked(g.record)
}

// takeoverPrecheckError reports why takeover cannot replace p before the
// preflight. A transfer the gateway refreshes first is decided afterwards.
func takeoverPrecheckError(g takeoverGuard, p *ChordProcess) error {
	if p == nil {
		return nil
	}
	if takeoverAbandonsProcess(g, p) {
		return p.takeoverAbandonError()
	}
	if g.verdict == takeoverGuardSettling || g.verdict == takeoverGuardQuery {
		return nil
	}
	return p.takeoverReplaceError()
}

// waitTakeoverGuardSettled gives a source that saved the session time to
// release it, so the user does not have to retry a takeover that would
// succeed a moment later.
func (m *ChordManager) waitTakeoverGuardSettled(ctx context.Context, key string) {
	deadline := time.NewTimer(m.takeoverSettleTimeout())
	defer deadline.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		g, _, err := m.takeoverGuardSnapshot(key)
		if err != nil || g.verdict != takeoverGuardSettling {
			return
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			return
		case <-ctx.Done():
			return
		case <-m.shutdownSignal():
			return
		}
	}
}

// transferGuardText describes the transfer that blocks this chat and what
// happens next, so the user does not have to inspect it first.
func transferGuardText(g takeoverGuard, hint func(string) string) string {
	session := g.record.Status.SessionID
	if session == "" {
		session = "the session"
	}
	other := hint("/new") + " or " + hint("/resume <id>")
	if !g.exists {
		return "A session transfer blocks this chat. Send " + other + " to continue here."
	}
	record := g.record
	switch record.Direction {
	case "outgoing":
		switch {
		case record.Status.State == "released":
			return "Session " + session + " moved to another Chord process. Send " + hint("/takeover "+session) + " to bring it back, or " + other + " to continue here."
		case record.Status.State == "save_failed":
			if g.sourceAlive {
				return "Moving session " + session + " to another Chord process failed because the session could not be saved. The source can retry saving it; use " + other + " to continue here without it."
			}
			return "Moving session " + session + " to another Chord process failed because the session could not be saved. Send " + other + " or " + hint("/takeover <session-id>") + " to continue here."
		case !g.sourceAlive:
			return "Moving session " + session + " to another Chord process was interrupted when its process exited. Send " + other + " or " + hint("/takeover <session-id>") + " to continue here."
		}
		return "Session " + session + " is moving to another Chord process (" + transferProgressText(record.Status.State) + "). This chat is notified when it finishes. Send " + other + " to cancel the move here."
	case "incoming":
		if record.activated() {
			return "Session " + session + " was taken over into this chat."
		}
		if record.Status.State == transferStatePrepareFailed || ingressTakeoverDiagnostic(record.Status.State) {
			text := "Taking over session " + session + " stopped at " + record.Status.State
			if record.Status.ErrorCode != "" {
				text += " (" + record.Status.ErrorCode + ")"
			}
			return text + ". Send " + other + " to continue with another session."
		}
		return "This chat is taking over session " + session + " (" + transferProgressText(record.Status.State) + "). This chat is notified when it finishes. Send " + other + " to cancel the takeover."
	}
	return "A session transfer blocks this chat. Send " + other + " to continue here."
}

func transferProgressText(state string) string {
	switch state {
	case "waiting_source":
		return "waiting for the source"
	case "preparing":
		return "preparing"
	case "draining":
		return "waiting for running work to finish"
	case "saving":
		return "saving the session"
	case "saved":
		return "releasing the session"
	case "released", "restoring":
		return "restoring the session"
	case "occupied":
		return "waiting for the session to become free"
	}
	return "state: " + state
}

// takeoverBusyText explains why a new takeover waits for the current one.
func takeoverBusyText(g takeoverGuard, hint func(string) string) string {
	return "No new transfer was started. " + transferGuardText(g, hint)
}
