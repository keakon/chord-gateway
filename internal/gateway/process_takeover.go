package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord-gateway/internal/buildinfo"
	"github.com/keakon/chord-gateway/internal/im"
)

func resolveTakeoverWorkDir(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve workspace: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("resolve canonical workspace: %w", err)
	}
	return resolved, nil
}
func (m *ChordManager) transferBlocked(key string) bool { return m != nil && m.transfers.Blocked(key) }
func (p *ChordProcess) inputBlockedLocked() bool {
	return p.bindingGuard || p.transfer != nil || p.restoringTransferID != ""
}
func (p *ChordProcess) commandAllowedLocked(cmd map[string]any) bool {
	if !p.inputBlockedLocked() {
		return true
	}
	switch cmd["type"] {
	case "status", "subscribe", "session_transfer_prepared", "cancel":
		return true
	case "question":
		// Only existing answer/presentation operations may close an in-flight wait.
		q := p.state.Questions[fmt.Sprint(cmd["request_id"])]
		return p.restoringTransferID == "" && q != nil && q.Outcome == "" && (cmd["action"] == "answer" || cmd["action"] == "interact" || cmd["action"] == "presented")
	}
	return false
}
func sameTransferIdentity(a, b TransferStatus) bool {
	return a.TransferID == b.TransferID && a.SessionID == b.SessionID && a.SourceRuntimeID == b.SourceRuntimeID && a.SourceSessionEpoch == b.SourceSessionEpoch && a.Workspace == b.Workspace && a.TargetKind == b.TargetKind && a.TargetInstanceID == b.TargetInstanceID
}

// A status_unknown response may omit the source and target identity because
// the coordinator could not load the session. The transfer and session IDs,
// plus the workspace, still bind the diagnostic to the captured guard. Keep
// the last known evidence instead of replacing it with empty fields.
func mergeTakeoverDiagnosticStatus(previous, observed TransferStatus) (TransferStatus, bool) {
	if observed.State != "status_unknown" ||
		previous.TransferID == "" || previous.TransferID != observed.TransferID ||
		previous.SessionID == "" || previous.SessionID != observed.SessionID ||
		previous.Workspace == "" || previous.Workspace != observed.Workspace {
		return TransferStatus{}, false
	}
	if observed.SourceRuntimeID != "" && observed.SourceRuntimeID != previous.SourceRuntimeID ||
		observed.SourceSessionEpoch != 0 && observed.SourceSessionEpoch != previous.SourceSessionEpoch ||
		observed.BindingInstanceID != "" && observed.BindingInstanceID != previous.BindingInstanceID ||
		observed.TargetKind != "" && observed.TargetKind != previous.TargetKind ||
		observed.TargetInstanceID != "" && observed.TargetInstanceID != previous.TargetInstanceID {
		return TransferStatus{}, false
	}
	merged := previous
	merged.State = observed.State
	merged.ErrorCode = observed.ErrorCode
	merged.Message = observed.Message
	if observed.RecoverableAction != "" {
		merged.RecoverableAction = observed.RecoverableAction
	}
	return merged, true
}

func normalizeTakeoverStatus(previous, observed TransferStatus) (TransferStatus, bool) {
	if sameTransferIdentity(previous, observed) {
		return observed, true
	}
	return mergeTakeoverDiagnosticStatus(previous, observed)
}

func matchesTakeoverStatusBeforeSourceIdentity(previous, observed TransferStatus) bool {
	return previous.SourceRuntimeID == "" &&
		previous.TransferID == observed.TransferID &&
		previous.SessionID == observed.SessionID &&
		previous.Workspace == observed.Workspace &&
		previous.TargetKind == observed.TargetKind &&
		previous.TargetInstanceID == observed.TargetInstanceID
}

// Preparation closes input on the same mutex used for every stdin command.
// Persistence and lifecycle serialization finish before sending the ordered ACK.
func (p *ChordProcess) processTransferEnvelope(env *HeadlessEnvelope) {
	var status TransferStatus
	if err := json.Unmarshal(env.Payload, &status); err != nil {
		p.reportTransportError(fmt.Errorf("decode session transfer: %w", err), false)
		return
	}
	m := p.mgr
	if m == nil {
		return
	}
	var notification *ControlState
	var notificationErr error
	defer func() {
		if notificationErr != nil {
			p.reportTransportError(notificationErr, false)
		}
		if notification != nil && p.onEvent != nil {
			p.onEvent(p.key, env.Type, *notification)
		}
	}()
	m.lifecycleGate.RLock()
	defer m.lifecycleGate.RUnlock()
	release := m.acquireKeyLock(p.key)
	defer release()
	if m.GetProcessForKey(p.key) != p || m.shuttingDown.Load() {
		return
	}
	p.mu.Lock()
	valid := status.TransferID != "" && status.SessionID == p.state.SessionID && status.SourceRuntimeID != "" && status.SourceRuntimeID == p.runtimeID && status.SourceSessionEpoch == p.sessionEpoch && status.Workspace == p.workspacePath && status.TargetKind == "tui" && status.TargetInstanceID != "" && p.bindingInstanceID != "" && status.BindingInstanceID == p.bindingInstanceID
	if !valid {
		p.mu.Unlock()
		notificationErr = errors.New("stale_source: invalid session transfer identity")
		return
	}
	if env.Type == "session_transfer_preparing" {
		if p.stoppedByGateway || p.exited || p.stdin == nil {
			p.mu.Unlock()
			notificationErr = p.ackTransferPreparation(status, "target_not_ready")
			return
		}
		if p.transfer != nil {
			p.mu.Unlock()
			return
		}
		status.State = "preparing"
		p.transfer = &status
	} else if p.transfer == nil || !sameTransferIdentity(*p.transfer, status) {
		p.mu.Unlock()
		return
	} else {
		switch env.Type {
		case "session_transfer_status":
			switch status.State {
			case "preparing", transferStatePrepareFailed, "draining", "saving", "save_failed":
			default:
				p.mu.Unlock()
				notificationErr = errors.New("invalid session transfer progress state")
				return
			}
		case "session_transfer_saved":
			status.State = "saved"
		case "session_transfer_released":
			status.State = "released"
		default:
			p.mu.Unlock()
			return
		}
		terminal := status.State == "saved" || status.State == "released"
		if terminal && len(p.pendingInputs) != 0 {
			p.mu.Unlock()
			notificationErr = errors.New("session transfer has unconfirmed inputs; saved state not accepted")
			return
		}
		if p.transfer.State == "released" || p.transfer.State == "saved" && status.State != "released" {
			p.mu.Unlock()
			return
		}
		p.transfer = &status
	}
	p.autoRestart = false
	p.state.Transfer = &status
	p.mu.Unlock()
	value := sessionTransfer{Status: status, Direction: "outgoing", BindingInstanceID: p.bindingInstanceID}
	previous, exists, loadErr := m.transfers.Get(p.key)
	expected := ""
	if exists {
		expected = status.TransferID
	}
	persistErr := loadErr
	if persistErr == nil {
		if env.Type == "session_transfer_preparing" && previous.activated() && previous.BindingInstanceID == p.bindingInstanceID && previous.Status.SessionID == status.SessionID {
			value.PreviousActivation = &previous.Status
			persistErr = m.transfers.replace(p.key, value, previous.Status.TransferID)
		} else {
			persistErr = m.transfers.update(p.key, &value, expected)
		}
	}
	if env.Type == "session_transfer_preparing" {
		errorCode := ""
		if persistErr != nil {
			errorCode = "persistence_failed"
		}
		notificationErr = p.ackTransferPreparation(status, errorCode)
	} else if (status.State == "saved" || status.State == "released") && persistErr == nil && m.pins != nil {
		if err := m.pins.ClearIf(p.sessionPinKey(), status.SessionID); err != nil {
			persistErr = err
		}
	}
	if persistErr != nil {
		notificationErr = errors.Join(notificationErr, fmt.Errorf("save transfer guard: %w", persistErr))
	}
	snapshot := p.State()
	notification = &snapshot
}

func (p *ChordProcess) ackTransferPreparation(status TransferStatus, errorCode string) error {
	ack := map[string]any{"type": "session_transfer_prepared", "transfer_id": status.TransferID, "session_id": status.SessionID, "source_runtime_id": status.SourceRuntimeID, "source_session_epoch": status.SourceSessionEpoch, "binding_instance_id": p.bindingInstanceID, "accepted": errorCode == ""}
	if errorCode != "" {
		ack["error_code"] = errorCode
	}
	if err := p.SendCommand(ack); err != nil {
		return fmt.Errorf("send transfer preparation ACK: %w", err)
	}
	return nil
}

// Exit code 20 is sufficient to block restarts even if stdout events were lost.
// It proves no ready target or checkpoint on its own.
func (p *ChordProcess) recordTransferExit(code int) bool {
	if p.mgr != nil {
		release := p.mgr.acquireKeyLock(p.key)
		defer release()
	}
	if p.mgr != nil && p.mgr.GetProcessForKey(p.key) != p {
		return true
	}
	p.mu.Lock()
	guarded := p.inputBlockedLocked() || code == sessionTransferExitCode
	if !guarded {
		p.mu.Unlock()
		return false
	}
	var status TransferStatus
	if p.transfer != nil {
		status = *p.transfer
	} else {
		session := p.state.SessionID
		if session == "" && p.mgr != nil && p.mgr.pins != nil {
			session = p.mgr.pins.Get(p.sessionPinKey())
		}
		if session == "" {
			session = "unknown"
		}
		status = TransferStatus{TransferID: "exit-" + p.bindingInstanceID, SessionID: session, Workspace: p.workspacePath}
	}
	p.mu.Unlock()
	if p.mgr == nil || p.mgr.transfers == nil {
		return true
	}
	record, exists, err := p.mgr.transfers.Get(p.key)
	if err != nil {
		return true
	}
	expected := ""
	replaceActivated := record.activated() && code == sessionTransferExitCode && record.BindingInstanceID == p.bindingInstanceID && record.Status.SessionID == status.SessionID
	if exists {
		if !replaceActivated && (record.Direction != "outgoing" || record.BindingInstanceID != p.bindingInstanceID || !sameTransferIdentity(record.Status, status)) {
			return true
		}
		expected = record.Status.TransferID
		if replaceActivated {
			record = sessionTransfer{Direction: "outgoing", BindingInstanceID: p.bindingInstanceID}
		} else {
			status = record.Status
		}
	} else {
		record = sessionTransfer{Direction: "outgoing", BindingInstanceID: p.bindingInstanceID}
	}
	switch status.State {
	case "", "preparing", "draining", "saving":
		status.State, status.ErrorCode = "status_unknown", "status_unknown"
		status.Message = "Source exited before a saved checkpoint was confirmed. Check the session before resuming or resending input."
		status.RecoverableAction = transferActionManualRecovery
		status.Blockers, status.BlockerCount = nil, 0
		record.Interrupted = true
	default:
		if exists {
			return true
		}
	}
	record.Status = status
	if replaceActivated {
		err = p.mgr.transfers.replace(p.key, record, expected)
	} else {
		err = p.mgr.transfers.update(p.key, &record, expected)
	}
	if err != nil {
		p.mgr.transfers.failClosed(err)
		p.reportTransportError(fmt.Errorf("persist transfer exit guard: %w", err), false)
		if p.mgr.pins != nil {
			_ = p.mgr.pins.ClearIf(p.sessionPinKey(), status.SessionID)
		}
	}
	p.mu.Lock()
	p.transfer, p.state.Transfer = &status, &status
	p.mu.Unlock()
	return true
}

func (m *ChordManager) runTransferCLI(ctx context.Context, req takeoverRequest) (TransferStatus, error) {
	if m.takeoverCLI != nil {
		return m.takeoverCLI(ctx, m.Config().ChordBinary(), req)
	}
	return runTakeoverCLI(ctx, m.Config().ChordBinary(), req)
}

func (m *ChordManager) restoreTransferredSession(ctx context.Context, key string, record sessionTransfer, publishRoute func() error) (*ChordProcess, error) {
	m.lifecycleGate.RLock()
	defer m.lifecycleGate.RUnlock()
	release := m.acquireKeyLock(key)
	defer release()
	return m.restoreTransferredSessionLocked(ctx, key, record, publishRoute)
}

// The caller holds the lifecycle and binding locks, including on respawn.
func (m *ChordManager) restoreTransferredSessionLocked(ctx context.Context, key string, record sessionTransfer, publishRoute func() error) (*ChordProcess, error) {
	if m.shuttingDown.Load() {
		return nil, ErrManagerShuttingDown
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	current, ok, err := m.transfers.Get(key)
	if err != nil {
		return nil, err
	}
	if !ok || current.Status.TransferID != record.Status.TransferID {
		return nil, errors.New("stale transfer")
	}
	if current.Direction != "incoming" || current.Status.CheckpointID == "" || (current.Status.State != "released" && current.Status.State != "restoring" && !current.activated()) {
		return nil, errors.New("source has not released session")
	}
	record = current
	if record.activated() && !m.matchesActivatedPin(key, record) {
		return nil, fmt.Errorf("activated takeover no longer owns this binding: %w", ErrSessionTransferred)
	}
	p := m.GetProcessForKey(key)
	if p != nil && ingressTakeoverProcessActive(p) {
		p.mu.RLock()
		matches := p.restoringTransferID == record.Status.TransferID && p.bindingInstanceID == record.Status.TargetInstanceID
		alreadyConfirmed := record.activated() && !p.inputBlockedLocked() && p.stdin != nil && p.state.SessionID == record.Status.SessionID &&
			p.bindingInstanceID == record.BindingInstanceID && p.expectedCheckpointID == record.Status.CheckpointID
		p.mu.RUnlock()
		if alreadyConfirmed {
			if publishRoute != nil {
				if err = publishRoute(); err != nil {
					return nil, err
				}
			}
			return p, nil
		}
		if !matches {
			return nil, errors.New("target_not_ready: binding already owns another process")
		}
	} else {
		if p != nil && p.restoringTransferID != record.Status.TransferID {
			if err := p.guardedInputError(); err != nil {
				return nil, err
			}
		}
		if !record.activated() {
			record.Status.State = "restoring"
			record.BindingInstanceID = record.Status.TargetInstanceID
			if err = m.transfers.update(key, &record, record.Status.TransferID); err != nil {
				return nil, err
			}
		}
		p, err = m.spawnWithArgsForKeyLocked(key, "--resume", record.Status.SessionID, "--gateway-instance", record.Status.TargetInstanceID, "--gateway-transfer-id", record.Status.TransferID, gatewayCheckpointFlag, record.Status.CheckpointID)
		if err != nil {
			return nil, err
		}
	}
	// The read loop sets ready only after validating all three target identities.
	select {
	case <-p.readySignal:
	case <-m.shutdownSignal():
		return nil, ErrManagerShuttingDown
	case <-ctx.Done():
		return nil, fmt.Errorf("restore readiness unknown; check /takeover status: %w", ctx.Err())
	}
	// Readiness and cancellation can become observable together. Cancellation
	// must not publish a session or clear its durable transfer guard.
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if err = m.pinTransferredBinding(p, record); err != nil {
		return nil, err
	}
	activation, err := p.confirmTransferredBinding(ctx, record.Status)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	if !p.matchesTakeoverTargetLocked(activation) {
		p.mu.Unlock()
		return nil, errors.New("target changed after takeover confirmation")
	}
	if m.shuttingDown.Load() {
		p.mu.Unlock()
		return nil, ErrManagerShuttingDown
	}
	record.Status.State = transferStateActivated
	record.BindingInstanceID = record.Status.TargetInstanceID
	if err = m.transfers.update(key, &record, record.Status.TransferID); err != nil {
		p.mu.Unlock()
		return nil, err
	}
	p.restoringTransferID = ""
	p.bindingGuard = false
	p.autoRestart = true
	p.readyPaused = false
	if p.state.PausedInputs != nil {
		inputs := *p.state.PausedInputs
		inputs.Paused = false
		p.state.PausedInputs = &inputs
	}
	p.mu.Unlock()
	if publishRoute != nil {
		if err := publishRoute(); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func (m *ChordManager) matchesActivatedPin(key string, record sessionTransfer) bool {
	return record.activated() && record.BindingInstanceID != "" && record.BindingInstanceID == record.Status.TargetInstanceID &&
		m.pins != nil && m.pins.Get(pinKeyForBinding(key)) == record.Status.SessionID
}

func (m *ChordManager) pinTransferredBinding(p *ChordProcess, record sessionTransfer) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	status := record.Status
	if !p.matchesTakeoverTargetLocked(p.takeoverActivationLocked(status)) || !p.readyPaused || p.state.PausedInputs == nil {
		return errors.New("restore_failed: target did not report ready_paused")
	}
	return m.pinReadyBindingLocked(p, status.SessionID)
}

func (m *ChordManager) pinReadyBindingLocked(p *ChordProcess, session string) error {
	if m.shuttingDown.Load() {
		return ErrManagerShuttingDown
	}
	if p.stdin == nil || p.exited || p.stoppedByGateway || p.state.SessionID == "" || session != "" && p.state.SessionID != session {
		return errors.New("session readiness not confirmed: target disconnected")
	}
	if m.pins == nil {
		return errors.New("session pin store unavailable")
	}
	if err := m.pins.Set(p.sessionPinKey(), p.state.SessionID); err != nil {
		return fmt.Errorf("pin restored session: %w", err)
	}
	return nil
}

func (m *ChordManager) clearBindingGuardLocked(p *ChordProcess, record sessionTransfer) error {
	if m.shuttingDown.Load() {
		return ErrManagerShuttingDown
	}
	if err := m.transfers.update(p.key, nil, record.Status.TransferID); err != nil {
		return err
	}
	p.restoringTransferID = ""
	p.bindingGuard = false
	p.autoRestart = true
	return nil
}

func transferCommandBlocked(cmd im.IMCommand) bool {
	switch cmd.Type {
	case "status", "takeover", "new", "resume", "cancel", "question":
		return false
	}
	return true
}

func (p *ChordProcess) transferActive() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.inputBlockedLocked()
}

// takeoverReplaceError reports why an incoming takeover cannot replace p the
// way /resume would: its transfer, a busy turn, or unconfirmed input. Inputs
// Chord accepted stay in p's session.
func (p *ChordProcess) takeoverReplaceError() error {
	p.mu.RLock()
	defer p.mu.RUnlock()
	active := p.stdin != nil || p.cmd != nil && p.cmd.Process != nil && !p.exited
	switch {
	case active && p.inputBlockedLocked():
		return ErrSessionTransferred
	case p.hasUnconfirmedInputsLocked():
		return errUnresolvedInputs
	case active && p.state.Busy:
		return errProcessBusy
	}
	return nil
}

// takeoverAbandonError permits replacing this process's own transfer while
// retaining the input and busy checks required for an explicit session change.
func (p *ChordProcess) takeoverAbandonError() error {
	p.mu.RLock()
	defer p.mu.RUnlock()
	active := p.stdin != nil || p.cmd != nil && p.cmd.Process != nil && !p.exited
	if p.hasUnconfirmedInputsLocked() {
		return errUnresolvedInputs
	}
	if active && p.state.Busy {
		return errProcessBusy
	}
	return nil
}

// stopProcessForTakeoverLocked stops the binding's idle process before an
// incoming takeover installs its guard, and retires an exited one so the
// later restore does not inherit it. An abandoned process is the local side of
// the transfer the takeover replaces; it can stop the source only after the
// input and busy checks pass. The caller holds the lifecycle and binding locks.
func (m *ChordManager) stopProcessForTakeoverLocked(key string, p *ChordProcess, abandon bool) error {
	if p == nil {
		return nil
	}
	if abandon {
		if err := p.takeoverAbandonError(); err != nil {
			return err
		}
	} else {
		if err := p.takeoverReplaceError(); err != nil {
			return err
		}
	}
	m.removeProcessIfCurrent(key, p)
	p.TerminateGroup(2 * time.Second)
	return nil
}

// takeoverPreflightReason names a rejected preflight from Chord's error code.
// Chord checks the session directory before the running source: a missing
// directory is restore_failed, and a session no running process holds is
// status_unknown. The message only selects the category and is not shown.
func takeoverPreflightReason(status TransferStatus) string {
	switch status.ErrorCode {
	case "restore_failed":
		if strings.Contains(status.Message, "session directory unavailable") {
			return "takeover_session_not_found"
		}
		return "takeover_restore_blocked"
	case "target_not_ready":
		return "takeover_target_not_ready"
	case "status_unknown":
		return "takeover_source_not_found"
	case "wrong_workspace":
		return "takeover_wrong_workspace"
	case "wrong_owner_kind":
		return "takeover_wrong_owner_kind"
	}
	return "takeover_preflight_rejected"
}

// takeoverRejectText explains a refused takeover start. hint renders a
// command for the current chat.
func takeoverRejectText(reason, sessionID string, hint func(string) string) string {
	subject := "the requested session"
	if sessionID != "" {
		subject = "session " + sessionID
	}
	switch reason {
	case "transfer_busy":
		return "A session transfer already blocks this chat; no new transfer was started. Send " + hint("/new") + " or " + hint("/resume <id>") + " to abandon it."
	case "takeover_session_not_found":
		return "Chord found no " + subject + " in this workspace; no transfer was started. Use " + hint("/sessions") + " to list sessions."
	case "takeover_restore_blocked":
		return "Chord cannot restore " + subject + " here because its saved metadata or working directory is unavailable; no transfer was started."
	case "takeover_target_not_ready":
		return "Chord could not load this workspace's configuration or roles for the target; no transfer was started. Check them on the host."
	case "takeover_source_not_found":
		return "No running Chord process holds " + subject + " in this workspace; no transfer was started. Takeover only moves a running TUI session; use " + hint("/resume <id>") + " for a session that is not running."
	case "takeover_wrong_workspace":
		return "Chord runs " + subject + " in another workspace; no transfer was started. Take it over from a chat bound to that workspace."
	case "takeover_wrong_owner_kind":
		return "Chord does not run " + subject + " in a local TUI; no transfer was started. Takeover only moves a TUI session into a chat; it may already run in a gateway chat."
	case "takeover_preflight_rejected":
		return "Chord did not accept the takeover of " + subject + "; no transfer was started. Check the session on the host."
	}
	return ""
}

// ownsTransferLocked reports whether p is the local source or target of the
// transfer that guards its binding.
func (p *ChordProcess) ownsTransferLocked(record sessionTransfer) bool {
	switch record.Direction {
	case "incoming":
		return p.restoringTransferID != "" && p.restoringTransferID == record.Status.TransferID
	case "outgoing":
		return record.BindingInstanceID != "" && p.bindingInstanceID == record.BindingInstanceID
	}
	return false
}

func transferRestoreArgs(args []string) (id, instance string) {
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--gateway-transfer-id":
			id = args[i+1]
		case "--gateway-instance":
			instance = args[i+1]
		}
	}
	return
}

func (m *ChordManager) replaceBlockedBinding(ctx context.Context, key, session string, expectedID ...string) (retErr error) {
	m.lifecycleGate.RLock()
	defer m.lifecycleGate.RUnlock()
	release := m.acquireKeyLock(key)
	defer release()
	if m.shuttingDown.Load() {
		return ErrManagerShuttingDown
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	record, ok, err := m.transfers.Get(key)
	if err != nil {
		return err
	}
	// Queued IM commands own only the guard captured at reception. Check it
	// under the same key lock that serializes replacement and guard deletion.
	if len(expectedID) != 0 && (!ok || record.Status.TransferID != expectedID[0] || record.activated()) {
		return errIngressTargetExpired
	}
	if !ok {
		return ErrSessionTransferred
	}
	// An explicit session change outranks the transfer in every state. The
	// gateway abandons its side as if that side exited: it stops its own
	// source or target below and leaves the remote side and the session to
	// Chord, where the session stays resumable.
	if p := m.GetProcessForKey(key); p != nil {
		p.mu.RLock()
		owned := p.ownsTransferLocked(record)
		p.mu.RUnlock()
		// A persisted incoming guard cannot authorize discarding an unrelated
		// disconnected session's unconfirmed input evidence.
		if record.Direction == "incoming" && !owned {
			if err := p.unconfirmedInputError(); err != nil {
				return err
			}
		}
		if !owned && ingressTakeoverProcessActive(p) {
			return fmt.Errorf("another process owns this binding: %w", ErrSessionTransferred)
		}
	}
	args := []string{}
	if strings.TrimSpace(session) != "" {
		args = []string{"--resume", session}
	}
	p, err := m.spawnWithArgsForKeyLocked(key, args...)
	if err != nil {
		return err
	}
	// This is an explicit replacement, not an observer of source transfer work.
	// Failed replacements must release their own target so another explicit
	// /new or /resume can retry without deleting the transfer guard.
	defer func() {
		if retErr != nil {
			m.removeProcessIfCurrent(key, p)
			p.TerminateGroup(2 * time.Second)
		}
	}()
	select {
	case <-p.readySignal:
	case <-m.shutdownSignal():
		return ErrManagerShuttingDown
	case <-ctx.Done():
		return ctx.Err()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := m.pinReadyBindingLocked(p, session); err != nil {
		return err
	}
	return m.clearBindingGuardLocked(p, record)
}

var transferReadyTimeout = 10 * time.Second

func (m *ChordManager) gatewayManagedSupported() bool {
	if m.takeoverCLI != nil {
		return true
	}
	binary := m.Config().ChordBinary()
	meta := buildinfo.MetadataForPath(binary)
	identity := meta.Path + meta.MTime
	m.capabilityMu.Lock()
	defer m.capabilityMu.Unlock()
	if supported, ok := m.managedCapabilities[identity]; ok {
		return supported
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	supported := probeGatewayManaged(ctx, binary)
	if m.managedCapabilities == nil {
		m.managedCapabilities = make(map[string]bool)
	}
	m.managedCapabilities[identity] = supported
	return supported
}

// Independent termination is never reported as a natural transfer completion.
func (p *ChordProcess) markTransferInterrupted() {
	if p.mgr == nil || p.mgr.transfers == nil {
		return
	}
	record, ok, err := p.mgr.transfers.Get(p.key)
	if err != nil || !ok || record.activated() || record.BindingInstanceID != p.bindingInstanceID {
		return
	}
	record.Interrupted = true
	if err = p.mgr.transfers.update(p.key, &record, record.Status.TransferID); err != nil {
		p.mgr.transfers.failClosed(err)
	}
}

// errProcessBusy marks a replacement refused because the live process still
// runs a turn. Callers match it with errors.Is to report a distinct reason.
var errProcessBusy = errors.New("process is busy")

// Replace ordinary sessions under the same lifecycle boundary as preparation.
// An implicit reconnect cannot stop a source that has begun transferring.
// It also returns the pin it replaced, so a session change that fails to
// start can hand the binding back to its previous session. An explicit change
// leaves inputs Chord accepted in the old session and refuses only input whose
// outcome is unconfirmed; an automatic one keeps every input in place.
func (m *ChordManager) replaceOrdinarySession(key, session string, explicit bool) (*ChordProcess, string, error) {
	if p := m.GetProcessForKey(key); p != nil && !explicit {
		if err := p.refreshPendingInputStatus(context.Background()); err != nil {
			return nil, "", err
		}
	}
	m.lifecycleGate.RLock()
	defer m.lifecycleGate.RUnlock()
	release := m.acquireKeyLock(key)
	defer release()
	if m.shuttingDown.Load() {
		return nil, "", ErrManagerShuttingDown
	}
	if m.transferBlocked(key) {
		return nil, "", ErrSessionTransferred
	}
	if p := m.GetProcessForKey(key); p != nil {
		p.mu.RLock()
		blocked := p.inputBlockedLocked()
		busy := p.state.Busy
		guarded := p.hasGuardedInputsLocked()
		if explicit {
			guarded = p.hasUnconfirmedInputsLocked()
		}
		p.mu.RUnlock()
		if blocked {
			return nil, "", ErrSessionTransferred
		}
		if guarded {
			return nil, "", errUnresolvedInputs
		}
		if busy {
			return nil, "", errProcessBusy
		}
	}
	if err := m.retireActivatedTransferLocked(key); err != nil {
		return nil, "", err
	}
	previous := ""
	if m.pins != nil {
		previous = m.pins.Get(pinKeyForBinding(key))
	}
	if session != "" {
		if m.pins != nil {
			if err := m.pins.Set(pinKeyForBinding(key), session); err != nil {
				return nil, "", err
			}
		}
		p, err := m.spawnWithArgsForKeyLocked(key, "--resume", session)
		if err != nil {
			if rollbackErr := m.rollbackSessionPin(key, session, previous); rollbackErr != nil {
				err = errors.Join(err, rollbackErr)
			}
			return nil, previous, err
		}
		return p, previous, nil
	}
	if err := m.clearSessionPinForKey(key); err != nil {
		return nil, "", err
	}
	p, err := m.spawnWithArgsForKeyLocked(key)
	if err != nil {
		if rollbackErr := m.rollbackSessionPin(key, "", previous); rollbackErr != nil {
			err = errors.Join(err, rollbackErr)
		}
		return nil, previous, err
	}
	return p, previous, nil
}

// rollbackSessionPin restores the pin only while the binding still holds the
// attempted value, so a newer session switch is never overwritten.
func (m *ChordManager) rollbackSessionPin(key, attempted, previous string) error {
	if m.pins == nil || attempted == previous {
		return nil
	}
	if err := m.pins.SetIf(pinKeyForBinding(key), attempted, previous); err != nil {
		return fmt.Errorf("restore session pin after failed spawn: %w", err)
	}
	return nil
}
func (m *ChordManager) publishSessionPin(p *ChordProcess, session string) error {
	release := m.acquireKeyLock(p.key)
	defer release()
	if m.GetProcessForKey(p.key) != p || m.transferBlocked(p.key) || p.transferActive() {
		return nil
	}
	if m.pins.Get(p.sessionPinKey()) != session {
		if err := m.retireActivatedTransferLocked(p.key); err != nil {
			return err
		}
	}
	return m.pins.Set(p.sessionPinKey(), session)
}

func (m *ChordManager) retireActivatedTransferLocked(key string) error {
	record, _, err := m.transfers.Get(key)
	if err != nil || !record.activated() {
		return err
	}
	return m.transfers.update(key, nil, record.Status.TransferID)
}

// Failure cleanup applies only to the exact process that failed the session
// change. The binding returns to the pin it had before the change, unless a
// newer session switch has already replaced the attempted pin.
func (m *ChordManager) discardFailedSessionChange(key string, p *ChordProcess, attempted, previous string) {
	m.lifecycleGate.RLock()
	defer m.lifecycleGate.RUnlock()
	release := m.acquireKeyLock(key)
	defer release()
	if m.GetProcessForKey(key) != p || m.transferBlocked(key) || p.transferActive() {
		return
	}
	m.removeProcessIfCurrent(key, p)
	p.TerminateGroup(2 * time.Second)
	if m.pins != nil && m.pins.Get(pinKeyForBinding(key)) == attempted {
		if err := m.pins.Set(pinKeyForBinding(key), previous); err != nil {
			log.Warnf("restore pin after failed session change: %v", err)
		}
	}
}

// Only an authoritative source reply that confirms admission is still open
// can undo a failed preparation. Observer timeouts never take this path.
func (m *ChordManager) reopenUnfrozenSource(key string, status TransferStatus) error {
	release := m.acquireKeyLock(key)
	defer release()
	p := m.GetProcessForKey(key)
	if p == nil {
		return errors.New("source no longer available")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	matches := p.transfer != nil && sameTransferIdentity(*p.transfer, status) && p.transfer.BindingInstanceID == p.bindingInstanceID && p.runtimeID == status.SourceRuntimeID && p.sessionEpoch == status.SourceSessionEpoch && p.workspacePath == status.Workspace && p.state.SessionID == status.SessionID && p.stdin != nil && !p.exited && !p.stoppedByGateway
	if !matches || status.State != transferStatePrepareFailed {
		return errors.New("source has not confirmed open admission")
	}
	record, ok, err := m.transfers.Get(key)
	if err != nil {
		return err
	}
	if ok {
		switch {
		case record.activated() && record.BindingInstanceID == p.bindingInstanceID && record.Status.SessionID == status.SessionID:
			// The preparing write may have failed after replacing the file.
			err = m.transfers.update(key, &record, record.Status.TransferID)
		case record.Status.TransferID == status.TransferID && record.PreviousActivation != nil:
			previous := sessionTransfer{Status: *record.PreviousActivation, Direction: "incoming", BindingInstanceID: record.BindingInstanceID}
			err = m.transfers.replace(key, previous, status.TransferID)
		default:
			err = m.transfers.update(key, nil, status.TransferID)
		}
		if err != nil {
			return err
		}
	}
	p.transfer = nil
	p.state.Transfer = nil
	p.autoRestart = true
	return nil
}

// Observer replies cannot recreate guards cleared by a successful replacement.
func (m *ChordManager) persistObservedTransfer(key string, record sessionTransfer, localPreparation bool) error {
	release := m.acquireKeyLock(key)
	defer release()
	current, exists, err := m.transfers.Get(key)
	if err != nil {
		return err
	}
	expected := record.Status.TransferID
	if exists {
		if current.Status.TransferID != expected {
			return errors.New("stale transfer")
		}
		// A source observer cannot undo target restoration already in progress.
		if current.activated() || current.Direction == "incoming" && current.Status.State == "restoring" {
			return nil
		}
		current.Status = record.Status
		record = current
	} else if localPreparation {
		p := m.GetProcessForKey(key)
		if p == nil {
			return errors.New("stale source binding")
		}
		p.mu.RLock()
		matches := p.bindingInstanceID == record.BindingInstanceID && p.transfer != nil && sameTransferIdentity(*p.transfer, record.Status)
		p.mu.RUnlock()
		if !matches {
			return errors.New("stale source preparation")
		}
		expected = ""
	} else {
		return errors.New("transfer no longer owns this binding")
	}
	return m.transfers.update(key, &record, expected)
}
