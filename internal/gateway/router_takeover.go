package gateway

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/keakon/chord-gateway/config"
	"github.com/keakon/chord-gateway/internal/im"
)

func parseTakeoverCommand(rest string) im.IMCommand {
	c := im.IMCommand{Type: "takeover"}
	fields := strings.Fields(rest)
	if len(fields) == 1 && fields[0] == "status" {
		c.Action = "status"
		return c
	}
	if len(fields) != 1 && len(fields) != 3 {
		c.Invalid = true
		return c
	}
	if len(fields) == 0 || strings.HasPrefix(fields[0], "-") || fields[0] == "status" {
		c.Invalid = true
		return c
	}
	c.SessionID = fields[0]
	c.Action = "start"
	if len(fields) == 3 {
		d, err := time.ParseDuration(fields[2])
		if fields[1] != "--timeout" || err != nil || d < 0 {
			c.Invalid = true
			return c
		}
		c.Timeout = &d
	}
	return c
}

func (r *NotificationRouter) handleTakeover(ws *config.Workspace, chat, key string, cmd im.IMCommand) {
	if cmd.Invalid {
		r.sendTextForKey(key, chat, "⚠️ Usage: /takeover <session-id> [--timeout <duration>] or /takeover status.")
		return
	}
	if r.mgr == nil {
		r.sendTextForKey(key, chat, "❌ Process manager not available.")
		return
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		r.sendTextForKey(key, chat, "⚠️ Session takeover requires macOS or Linux.")
		return
	}
	operation, err := r.mgr.captureChatOperation(key)
	if err != nil {
		return
	}
	if cmd.Action == "status" {
		go r.observeTakeover(ws, chat, key, false, nil, operation)
		return
	}
	m := r.mgr
	m.lifecycleGate.RLock()
	release := m.acquireKeyLock(key)
	if m.shuttingDown.Load() {
		release()
		m.lifecycleGate.RUnlock()
		r.sendTextForKey(key, chat, "⚠️ Gateway is shutting down.")
		return
	}
	p := m.GetProcessForKey(key)
	guard, err := m.takeoverGuardLocked(key, p)
	if err != nil {
		release()
		m.lifecycleGate.RUnlock()
		r.sendTextForKey(key, chat, "❌ Transfer storage could not be loaded; automatic input remains blocked.")
		return
	}
	if (guard.verdict == takeoverGuardFree || guard.record.activated()) && takeoverAlreadyRunning(p, cmd.SessionID) {
		release()
		m.lifecycleGate.RUnlock()
		r.sendTextForKey(key, chat, takeoverAlreadyRunningText)
		return
	}
	if guard.verdict == takeoverGuardBusy {
		release()
		m.lifecycleGate.RUnlock()
		r.sendTextForKey(key, chat, "⚠️ "+takeoverBusyText(guard, plainCommandHint))
		return
	}
	if err := takeoverPrecheckError(guard, p); err != nil {
		release()
		m.lifecycleGate.RUnlock()
		r.sendTextForKey(key, chat, r.takeoverReplaceErrorText(key, err, plainCommandHint))
		return
	}
	release()
	m.lifecycleGate.RUnlock()
	if !m.gatewayManagedSupported() {
		r.sendTextForKey(key, chat, "⚠️ The configured Chord binary does not support session takeover. Ordinary sessions remain available.")
		return
	}
	go r.prepareIncomingTakeover(ws, chat, key, cmd, operation)
}

const takeoverAlreadyRunningText = "✅ Session is already running in this chat; no transfer is needed."

func plainCommandHint(command string) string { return command }

// takeoverReplaceErrorText explains why takeover cannot replace the chat's
// current process.
func (r *NotificationRouter) takeoverReplaceErrorText(key string, err error, hint func(string) string) string {
	switch {
	case errors.Is(err, errProcessBusy):
		return "⚠️ The process is busy. Send " + hint("/cancel") + " before changing the session."
	case errors.Is(err, ErrSessionTransferred):
		return "⚠️ " + r.transferGuardTextForKey(key, hint)
	}
	return err.Error()
}

// transferGuardTextForKey describes the binding's current transfer guard.
func (r *NotificationRouter) transferGuardTextForKey(key string, hint func(string) string) string {
	if r.mgr == nil || r.mgr.transfers == nil {
		return ErrSessionTransferred.Error()
	}
	guard, _, err := r.mgr.takeoverGuardSnapshot(key)
	if err != nil {
		return "Transfer storage could not be loaded; automatic input remains blocked."
	}
	return transferGuardText(guard, hint)
}

func takeoverAlreadyRunning(p *ChordProcess, sessionID string) bool {
	if p == nil || sessionID == "" {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.readySignal != nil {
		select {
		case <-p.readySignal:
		default:
			return false
		}
	}
	// A process the gateway is stopping, or one that exited, no longer runs it.
	active := p.stdin != nil && !p.exited && !p.stoppedByGateway
	return active && !p.inputBlockedLocked() && p.state.SessionID == sessionID && p.expectedSessionID == "" && !p.readyPaused
}

// Workspace identity comes from Chord. Resolve it without holding lifecycle
// locks, then recheck the binding before persisting the guard and contacting
// the source with a mutating start request.
func (r *NotificationRouter) prepareIncomingTakeover(ws *config.Workspace, chat, key string, cmd im.IMCommand, operation *chatOperation) {
	m := r.mgr
	// Settle a guard the gateway can resolve itself before deciding: a source
	// that already saved the session releases it next, and only the source
	// knows whether an incoming transfer finished.
	guard, _, err := m.takeoverGuardSnapshot(key)
	if err == nil && guard.verdict == takeoverGuardSettling {
		m.waitTakeoverGuardSettled(operation.context(), key)
	} else if err == nil && guard.verdict == takeoverGuardQuery {
		r.observeTakeover(ws, chat, key, false, nil, operation)
	}
	guard, existing, err := m.takeoverGuardSnapshot(key)
	if err != nil {
		r.sendTextForKey(key, chat, "❌ Transfer storage could not be loaded; automatic input remains blocked.")
		return
	}
	if (guard.verdict == takeoverGuardFree || guard.record.activated()) && takeoverAlreadyRunning(existing, cmd.SessionID) {
		r.sendTextForKey(key, chat, takeoverAlreadyRunningText)
		return
	}
	if guard.verdict != takeoverGuardFree && guard.verdict != takeoverGuardReplace {
		r.sendTextForKey(key, chat, "⚠️ "+takeoverBusyText(guard, plainCommandHint))
		return
	}
	// Only the process that existed before preflight may be replaced. One
	// started while the source was checked belongs to newer input.
	guardID := ""
	if guard.exists {
		guardID = guard.record.Status.TransferID
	}
	req := takeoverRequest{Action: transferStatePreflight, TransferID: "transfer-" + rand.Text(), SessionID: cmd.SessionID, TargetInstanceID: "binding-" + rand.Text(), Workspace: ws.Path, WorkDir: ws.Path, StateDir: config.Expand(m.Config().ChordStateDir)}
	ctx, cancel := context.WithTimeout(operation.context(), 10*time.Second)
	done := make(chan struct{})
	go func() {
		select {
		case <-m.shutdownSignal():
			cancel()
		case <-done:
		}
	}()
	status, err := m.runTransferCLI(ctx, req)
	close(done)
	cancel()
	releaseChat, gateErr := operation.acquire()
	if gateErr != nil {
		return
	}
	defer releaseChat()
	if err != nil {
		// A takeover that completed while this one was checked already runs
		// the session here; Chord then reports this chat as its owner.
		current, _, getErr := m.takeoverGuardSnapshot(key)
		alreadyRunning := getErr == nil && (current.verdict == takeoverGuardFree || current.record.activated()) && takeoverAlreadyRunning(m.GetProcessForKey(key), cmd.SessionID)
		if alreadyRunning {
			r.sendTextForKey(key, chat, takeoverAlreadyRunningText)
			return
		}
		r.sendTextForKey(key, chat, "⚠️ "+takeoverRejectText(takeoverPreflightReason(status), cmd.SessionID, plainCommandHint))
		return
	}
	if status.State != transferStatePreflight || status.Workspace == "" || status.SourceRuntimeID == "" || status.TransferID != req.TransferID || status.SessionID != req.SessionID || status.TargetKind != "gateway" || status.TargetInstanceID != req.TargetInstanceID {
		r.sendTextForKey(key, chat, "⚠️ Source preflight identity was not confirmed; no transfer was started.")
		return
	}
	m.lifecycleGate.RLock()
	release := m.acquireKeyLock(key)
	releaseBinding := func() { release(); m.lifecycleGate.RUnlock() }
	if m.shuttingDown.Load() {
		releaseBinding()
		r.sendTextForKey(key, chat, "⚠️ Gateway is shutting down.")
		return
	}
	current := m.GetProcessForKey(key)
	latest, storeErr := m.takeoverGuardLocked(key, current)
	if storeErr != nil {
		releaseBinding()
		r.sendTextForKey(key, chat, "❌ Transfer storage could not be loaded; automatic input remains blocked.")
		return
	}
	// A guard that ended while the source was checked leaves the binding free.
	// A different or newer guard means another transfer started meanwhile.
	if latest.exists && latest.record.Status.TransferID != guardID || latest.verdict != takeoverGuardFree && latest.verdict != takeoverGuardReplace {
		releaseBinding()
		r.sendTextForKey(key, chat, "⚠️ "+takeoverBusyText(latest, plainCommandHint))
		return
	}
	if current != existing {
		releaseBinding()
		r.sendTextForKey(key, chat, "⚠️ target_not_ready: this chat started another Chord process while the source was checked; no transfer was started. Send /takeover again once it is idle.")
		return
	}
	if err := m.stopProcessForTakeoverLocked(key, current, takeoverAbandonsProcess(latest, current)); err != nil {
		releaseBinding()
		r.sendTextForKey(key, chat, r.takeoverReplaceErrorText(key, err, plainCommandHint))
		return
	}
	status.State = "waiting_source"
	status.SourceRuntimeID = ""
	status.SourceSessionEpoch = 0
	record := sessionTransfer{Status: status, Direction: "incoming"}
	// Reserve following before the guard exists, so the resumer never starts
	// a second observer for this transfer.
	releaseFollow, _ := r.claimTakeoverFollow(key, record.Status.TransferID)
	var persistErr error
	if latest.stored {
		persistErr = m.transfers.replace(key, record, latest.storedID)
	} else {
		persistErr = m.transfers.update(key, &record, "")
	}
	releaseBinding()
	if persistErr != nil {
		releaseFollow()
		r.sendTextForKey(key, chat, "❌ Could not persist the transfer guard; no transfer was started.")
		return
	}
	r.stopReminder(key)
	go r.followTakeover(ws, chat, key, true, cmd.Timeout, operation, releaseFollow, record.Status.TransferID)
	r.sendTextForKey(key, chat, "⏳ Transfer recorded: "+record.Status.TransferID+". Progress is reported here.")
}

func formatTransferStatus(status TransferStatus) string {
	var b strings.Builder
	// Bound individual fields so even unusually long metadata cannot displace
	// the error, wait outcome or recovery action from the notification.
	fmt.Fprintf(&b, "Session transfer %s\nSession: %s\nState: %s", truncateLine(status.TransferID, 128), truncateLine(status.SessionID, 128), truncateLine(status.State, 32))
	if status.StartedAt != "" {
		fmt.Fprintf(&b, "\nStarted: %s", truncateLine(status.StartedAt, 32))
	}
	fmt.Fprintf(&b, "\nPending inputs: %d", status.PendingInputs)
	if status.ErrorCode != "" {
		fmt.Fprintf(&b, "\n%s: %s", truncateLine(status.ErrorCode, 64), truncateLine(status.Message, 160))
	}
	if status.WaitExpired {
		b.WriteString("\nWait budget expired. Source work continues; the result is reported here.")
	}
	if status.State == "released" || status.State == "saved" {
		b.WriteString("\nSession saved. Resume explicitly if target restoration fails.")
	}
	if status.State == "ready_paused" {
		b.WriteString("\nRestored; waiting for takeover confirmation before continuing.")
	}
	if status.State == transferStateActivated {
		b.WriteString("\nTakeover confirmed. Work that was running continues automatically.")
	}
	if status.RecoverableAction != "" {
		fmt.Fprintf(&b, "\nNext: %s", truncateLine(status.RecoverableAction, 128))
	}
	total := max(status.BlockerCount, len(status.Blockers))
	if total > 0 {
		fmt.Fprintf(&b, "\nBlockers: %d", total)
		footer := func(remaining int) string {
			if remaining == 0 {
				return ""
			}
			return fmt.Sprintf("\n… %d more blockers; inspect full status on the host.", remaining)
		}
		used := utf8.RuneCountInString(b.String())
		shown := 0
		for _, blocker := range status.Blockers[:min(3, len(status.Blockers))] {
			row := "\nWaiting: " + truncateLine(blocker.OwnerTaskID, 32) + " " + truncateLine(blocker.Type, 32) + " — " + truncateLine(blocker.Description, 96)
			n := utf8.RuneCountInString(row)
			if used+n+utf8.RuneCountInString(footer(total-shown-1)) > maxNotificationRunes {
				break
			}
			b.WriteString(row)
			used += n
			shown++
		}
		b.WriteString(footer(total - shown))
	}
	return b.String()
}

func formatTransferRecordStatus(record sessionTransfer) string {
	text := formatTransferStatus(record.Status)
	if record.Interrupted {
		text += "\nTransfer interrupted by independent process termination. Binding remains blocked; verify the saved session before resuming."
	}
	return text
}

// observeTakeover checks the binding's transfer once for a status query, or
// repeatedly after a start until the wait budget ends. Each CLI subprocess is
// short-lived; ending observation never sends cancel/stop to the source or
// clears guards.
func (r *NotificationRouter) observeTakeover(ws *config.Workspace, chat, key string, start bool, budget *time.Duration, operation *chatOperation) {
	r.runTakeoverObserver(ws, chat, key, start, false, budget, operation, "")
}

// followTakeover observes the binding's transfer until it settles. The wait
// budget only decides when the chat hears that the transfer is still running,
// and a check that could not be confirmed is retried with backoff.
func (r *NotificationRouter) followTakeover(ws *config.Workspace, chat, key string, start bool, budget *time.Duration, operation *chatOperation, releaseFollow func(), expectedTransferID string) {
	if releaseFollow != nil {
		defer releaseFollow()
	}
	r.runTakeoverObserver(ws, chat, key, start, true, budget, operation, expectedTransferID)
}

func (r *NotificationRouter) runTakeoverObserver(ws *config.Workspace, chat, key string, start, follow bool, budget *time.Duration, operation *chatOperation, expectedTransferID string) {
	m := r.mgr
	began := time.Now()
	last := ""
	notified := ""
	notify := func(text string) {
		if text != notified {
			notified = text
			r.sendTextForKey(key, chat, text)
		}
	}
	observe := start || follow
	expectedCurrent := func() bool {
		if expectedTransferID == "" {
			return true
		}
		current, ok, err := m.transfers.Get(key)
		return err == nil && ok && current.Status.TransferID == expectedTransferID
	}
	expired := false
	first := true
	// budgetLeft bounds a wait by what remains of the budget, until it expired.
	budgetLeft := func(wait time.Duration) time.Duration {
		if !observe || budget == nil || expired {
			return wait
		}
		return min(wait, *budget-time.Since(began))
	}
	// expire tells the chat once that the budget ended and reports whether
	// that ends observation.
	expire := func(record sessionTransfer) bool {
		if !observe || budget == nil || expired || time.Since(began) < *budget {
			return false
		}
		expired = true
		record.Status.WaitExpired = true
		r.sendTextForKey(key, chat, formatTransferRecordStatus(record))
		return !follow
	}
	restoreFailed := func(prefix string) {
		text := prefix + "⚠️ Target restore is not confirmed yet. " + takeoverFollowingText
		if follow {
			notify(text)
		} else {
			r.sendTextForKey(key, chat, text)
		}
	}
	// Each bounded step owns the original gate through CLI completion and
	// persistence/restoration. Release it before sleeping between observations.
	// It reports whether to keep observing and whether this check failed.
	step := func(start bool) (bool, bool) {
		releaseChat, err := operation.acquire()
		if err != nil {
			return false, false
		}
		defer releaseChat()

		record, ok, err := m.transfers.Get(key)
		localPreparation := false
		if err != nil {
			r.sendTextForKey(key, chat, "❌ Transfer storage could not be loaded; automatic input remains blocked.")
			return false, false
		}
		if expectedTransferID != "" && (!ok || record.Status.TransferID != expectedTransferID) {
			return false, false
		}
		if !ok || !start && record.activated() {
			if p := m.GetProcessForKey(key); p != nil {
				state := p.State()
				if record.observesLocalSource(state.Transfer, state.BindingInstanceID) {
					local := sessionTransfer{Status: *state.Transfer, Direction: "outgoing", BindingInstanceID: state.BindingInstanceID}
					if expectedTransferID != "" && local.Status.TransferID != expectedTransferID {
						return false, false
					}
					record = local
					ok = true
					localPreparation = true
				}
			}
			if !ok {
				// A followed transfer that ended elsewhere needs no reply.
				if first {
					r.sendTextForKey(key, chat, "ℹ️ No pending transfer for this binding.")
				}
				return false, false
			}
		}
		// A previously started target may become ready after the caller stopped waiting.
		if record.activated() || record.Direction == "incoming" && record.Status.State == "restoring" {
			ctx, cancel := context.WithTimeout(operation.context(), max(budgetLeft(transferReadyTimeout), 0))
			var target *ChordProcess
			target, err = m.restoreTransferredSession(ctx, key, record, nil)
			cancel()
			if !expectedCurrent() {
				return false, false
			}
			if err != nil {
				restoreFailed("")
				if expire(record) {
					return false, false
				}
				return follow && !record.activated(), true
			}
			record.Status.State = transferStateActivated
			r.clearTransferCards(key)
			r.sendTextForKey(key, chat, formatPausedTargetStatus(record.Status, target.State()))
			return false, false
		}
		wait := 10 * time.Second
		if !start {
			wait = budgetLeft(wait)
			if wait <= 0 {
				if expire(record) {
					return false, false
				}
				wait = 10 * time.Second
			}
		}
		ctx, cancel := context.WithTimeout(operation.context(), wait)
		done := make(chan struct{})
		go func() {
			select {
			case <-m.shutdownSignal():
				cancel()
			case <-done:
			}
		}()
		action := "status"
		if start {
			action = "start"
		}
		req := takeoverRequest{Action: action, TransferID: record.Status.TransferID, SessionID: record.Status.SessionID, TargetInstanceID: gatewayTargetInstance(record), Workspace: record.Status.Workspace, WorkDir: ws.Path, StateDir: config.Expand(m.Config().ChordStateDir)}
		status, cliErr := m.runTransferCLI(ctx, req)
		close(done)
		cancel()
		if !operation.validLocked() {
			return false, false
		}
		if !expectedCurrent() {
			return false, false
		}
		if status.TransferID != "" {
			normalized, statusMatches := normalizeTakeoverStatus(record.Status, status)
			if !statusMatches && matchesTakeoverStatusBeforeSourceIdentity(record.Status, status) {
				normalized, statusMatches = status, true
			}
			if !statusMatches {
				r.sendTextForKey(key, chat, "⚠️ stale_source: transfer identity changed. Binding remains blocked.")
				return false, false
			}
			status = normalized
			record.Status = status
			if record.Direction == "outgoing" && status.State == transferStatePrepareFailed {
				if err = m.reopenUnfrozenSource(key, status); err != nil {
					r.sendTextForKey(key, chat, "⚠️ Could not confirm open source admission. Binding remains blocked.")
				} else {
					r.sendTextForKey(key, chat, "ℹ️ Source confirmed transfer was not accepted; input routing reopened.")
				}
				return false, false
			}
			if record.Direction == "incoming" && (status.State == transferStatePrepareFailed || start && status.State == transferStatePreflight && cliErr != nil) {
				if err = m.transfers.update(key, nil, record.Status.TransferID); err != nil {
					r.sendTextForKey(key, chat, "❌ Source did not accept transfer; clearing the guard failed.")
				} else {
					r.sendTextForKey(key, chat, formatTransferStatus(status)+"\nℹ️ Transfer was not accepted; ordinary chat remains available.")
				}
				return false, false
			}
			if err = m.persistObservedTransfer(key, record, localPreparation); err != nil {
				r.sendTextForKey(key, chat, "⚠️ Transfer binding changed or status could not be persisted. The current binding was preserved.")
				return false, false
			}
		}
		if cliErr != nil {
			if expire(record) {
				return false, false
			}
			text := formatTransferRecordStatus(record) + "\n⚠️ Outcome not confirmed yet."
			if record.Direction == "incoming" {
				text += " " + takeoverFollowingText
			}
			if follow {
				notify(text)
				return true, true
			}
			r.sendTextForKey(key, chat, text)
			return false, false
		}
		if expire(record) {
			return false, false
		}
		if record.Direction == "incoming" && status.State == "released" {
			if !expectedCurrent() {
				return false, false
			}
			ctx, cancel := context.WithTimeout(operation.context(), max(budgetLeft(transferReadyTimeout), 0))
			var target *ChordProcess
			target, err = m.restoreTransferredSession(ctx, key, record, nil)
			cancel()
			if !expectedCurrent() {
				return false, false
			}
			if err != nil {
				restoreFailed(formatTransferStatus(status) + "\n")
				return follow, true
			}
			status.State = transferStateActivated
			r.clearTransferCards(key)
			r.sendTextForKey(key, chat, formatPausedTargetStatus(status, target.State()))
			return false, false
		}
		text := formatTransferRecordStatus(record)
		if text != last {
			r.sendTextForKey(key, chat, text)
			last = text
		}
		if follow {
			// Only manual recovery ends following; Chord says no later query
			// can resolve it.
			if !takeoverNeedsFollow(record) {
				return false, false
			}
		} else if !observe || status.State == "save_failed" || status.State == "restore_failed" || status.State == "released" || status.State == "status_unknown" {
			return false, false
		}
		if expire(record) {
			return false, false
		}
		return true, ingressTakeoverDiagnostic(status.State)
	}
	delay := r.mgr.takeoverFollowBaseDelay()
	for {
		more, failed := step(start)
		first = false
		if !more {
			return
		}
		delay = max(budgetLeft(takeoverFollowDelay(r.mgr.takeoverFollowBaseDelay(), delay, began, failed)), 0)
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-operation.context().Done():
			timer.Stop()
			return
		case <-m.shutdownSignal():
			timer.Stop()
			return
		case <-r.followStop:
			timer.Stop()
			return
		}
		start = false
	}
}

func (r *NotificationRouter) clearTransferCards(key string) {
	r.stopReminder(key)
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.expiredPending, key)
	delete(r.shownQuestions, key)
	delete(r.deliveredPrompts, key)
	delete(r.transferNotices, key)
	for operationKey := range r.questionOperations {
		if strings.HasPrefix(operationKey, key+"|") {
			delete(r.questionOperations, operationKey)
		}
	}
	for cardKey := range r.cardHandles {
		if strings.HasPrefix(cardKey, key+"|") {
			delete(r.cardHandles, cardKey)
		}
	}
}

func (r *NotificationRouter) routeTransferGuard(ws *config.Workspace, chat, key string, cmd im.IMCommand, msg im.IncomingMessage) bool {
	p := r.mgr.GetProcessForKey(key)
	if !r.mgr.transferBlocked(key) && (p == nil || !p.transferActive()) {
		return false
	}
	if cmd.Type == "takeover" {
		return false
	}
	if cmd.Type == "status" {
		r.handleTakeover(ws, chat, key, im.IMCommand{Type: "takeover", Action: "status"})
		return true
	}
	if cmd.Type == "new" || cmd.Type == "resume" {
		if cmd.Type == "resume" && cmd.SessionID == "" {
			r.sendTextForKey(key, chat, "⚠️ Use /resume <session-id>.")
			return true
		}
		ctx, cancel := context.WithTimeout(context.Background(), transferReadyTimeout)
		defer cancel()
		finish := func() error { return nil }
		if r.ingressStore != nil && msg.AdmissionTicket() != nil {
			var err error
			finish, err = r.beginIngressRouteChange(ctx, msg.AdmissionTicket().Identity)
			if err != nil {
				r.sendTextForKey(key, chat, "⚠️ Undelivered inputs block this session change. Inspect the local inbox first.")
				return true
			}
		}
		// Settle the route on every exit: a route left in "changing" refuses
		// every later task for this chat with route_changing and never
		// recovers on its own.
		replaceErr := r.mgr.replaceBlockedBinding(ctx, key, cmd.SessionID)
		settleErr := finish()
		switch {
		case replaceErr != nil && settleErr != nil:
			r.sendTextForKey(key, chat, "❌ Session change was not confirmed and the route commit is unconfirmed; inspect the local inbox.")
		case replaceErr != nil:
			r.sendTextForKey(key, chat, "❌ Session change was not confirmed. The transfer guard remains in place.")
		case settleErr != nil:
			r.sendTextForKey(key, chat, "⚠️ Session changed but the route commit is unconfirmed; inspect the local inbox.")
		default:
			r.clearTransferCards(key)
			r.sendTextForKey(key, chat, "✅ Session loaded; binding reopened.")
		}
		return true
	}
	// A source's existing interaction can still finish naturally. Old callbacks
	// never spawn, and cannot become a late ordinary input during a transfer.
	if !transferCommandBlocked(cmd) {
		if p := r.mgr.GetProcessForKey(key); p != nil && p.transferActive() && p.Alive() {
			if cmd.Type == "cancel" {
				r.handleCancelCommand(ws, chat, key, p)
				return true
			}
			if cmd.Type == "question" {
				state := p.State()
				q := state.Questions[cmd.RequestID]
				if cmd.RequestID == "" {
					q = state.uniquePendingQuestion()
				}
				if q != nil && q.Outcome == "" {
					r.handleQuestionCommand(ws, chat, cmd, msg, key, p)
					return true
				}
			}
		}
	}
	r.sendTextForKey(key, chat, "⚠️ "+r.transferGuardTextForKey(key, plainCommandHint))
	return true
}

// Cards are scoped to a runtime binding; stale approvals and late answers
// cannot turn into instructions in a replacement process.
func (r *NotificationRouter) rejectStaleCard(key string, msg im.IncomingMessage) bool {
	if msg.InternalAction == nil {
		return false
	}
	p := r.mgr.GetProcessForKey(key)
	if p == nil {
		return true
	}
	instance := p.BindingInstanceID()
	return instance != "" && msg.InternalAction.BindingInstanceID != instance
}
func stampCardBinding(value any, instance string) {
	switch v := value.(type) {
	case map[string]any:
		if _, ok := v["request_id"]; ok {
			v["binding_instance_id"] = instance
		}
		for _, child := range v {
			stampCardBinding(child, instance)
		}
	case []any:
		for _, child := range v {
			stampCardBinding(child, instance)
		}
	}
}

func gatewayTargetInstance(record sessionTransfer) string {
	if record.Direction == "incoming" {
		return record.Status.TargetInstanceID
	}
	return ""
}
