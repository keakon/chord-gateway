package gateway

import (
	"context"
	"crypto/rand"
	"errors"
	"reflect"
	"runtime"
	"sync"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord-gateway/config"
	"github.com/keakon/chord-gateway/internal/im"
)

// routeChangeSettle retries a failed finish and makes a successful finish
// idempotent. A pending transfer may intentionally leave its route in
// "changing" until activation is durable.
//
// settle re-derives the route identity from live configuration, so settling
// after a failure republishes whatever session and binding are actually
// current rather than the state the abandoned change was heading towards.
type routeChangeSettle struct {
	mu     sync.Mutex
	finish func() error
	done   bool
	err    error
}

type takeoverRouteOwner struct {
	revision   string
	transferID string
}

func newRouteChangeSettle(finish func() error) *routeChangeSettle {
	if finish == nil {
		return nil
	}
	return &routeChangeSettle{finish: finish}
}

// call settles the change once; failed attempts remain retryable.
func (s *routeChangeSettle) call() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return nil
	}
	s.err = s.finish()
	s.done = s.err == nil
	return s.err
}

// settled reports whether the change already settled or was handed on.
func (s *routeChangeSettle) settled() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done && s.err == nil
}

// transfer hands ownership of the route barrier to the next step.
func (s *routeChangeSettle) transfer() *routeChangeSettle {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return nil
	}
	s.done = true
	next := &routeChangeSettle{finish: s.finish}
	s.finish = nil
	return next
}

func (r *NotificationRouter) setTakeoverRouteOwner(key, revision, transferID string) {
	if revision == "" {
		return
	}
	r.mu.Lock()
	if r.takeoverRouteOwners == nil {
		r.takeoverRouteOwners = make(map[string]takeoverRouteOwner)
	}
	r.takeoverRouteOwners[key] = takeoverRouteOwner{revision: revision, transferID: transferID}
	r.mu.Unlock()
}

func (r *NotificationRouter) takeoverRouteOwned(key, revision, transferID string) bool {
	r.mu.RLock()
	owner, ok := r.takeoverRouteOwners[key]
	r.mu.RUnlock()
	return ok && owner.revision == revision && owner.transferID == transferID
}

// takeoverRouteHasOwner reports whether any live takeover owns revision.
func (r *NotificationRouter) takeoverRouteHasOwner(key, revision string) bool {
	r.mu.RLock()
	owner, ok := r.takeoverRouteOwners[key]
	r.mu.RUnlock()
	return ok && owner.revision == revision
}

func (r *NotificationRouter) clearTakeoverRouteOwner(key, revision, transferID string) {
	r.mu.Lock()
	owner, ok := r.takeoverRouteOwners[key]
	if ok && owner.revision == revision && owner.transferID == transferID {
		delete(r.takeoverRouteOwners, key)
	}
	r.mu.Unlock()
}

// dispatchIngressTakeover returns evidence from this exact transfer operation.
// DispatchAccepted releases the gate before calling it.
func (r *NotificationRouter) dispatchIngressTakeover(parent context.Context, msg im.IncomingMessage, key string, cmd im.IMCommand, target *im.IngressControlTarget, recordIDs ...string) (result DispatchResult) {
	var observerDeadline time.Time
	if cmd.Timeout != nil && *cmd.Timeout > 0 {
		observerDeadline = time.Now().Add(*cmd.Timeout)
	}
	return r.dispatchIngressTakeoverStep(parent, msg, key, cmd, target, false, observerDeadline, recordIDs...)
}

// takeoverRefreshTarget recaptures the binding after the gateway itself
// settled the transfer guard on behalf of the same /takeover request.
func (r *NotificationRouter) takeoverRefreshTarget(key string) *im.IngressControlTarget {
	record, _, _ := r.mgr.transfers.Get(key)
	target := &im.IngressControlTarget{TransferID: record.Status.TransferID}
	p := r.mgr.GetProcessForKey(key)
	if p == nil {
		return target
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	target.RuntimeID, target.SessionEpoch, target.SessionID, target.BindingInstanceID = p.runtimeID, p.sessionEpoch, p.state.SessionID, p.bindingInstanceID
	if record.Status.TransferID == "" && record.observesLocalSource(p.state.Transfer, p.bindingInstanceID) {
		target.TransferID = p.state.Transfer.TransferID
	}
	return target
}

func (r *NotificationRouter) dispatchIngressTakeoverStep(parent context.Context, msg im.IncomingMessage, key string, cmd im.IMCommand, target *im.IngressControlTarget, refreshed bool, observerDeadline time.Time, recordIDs ...string) (result DispatchResult) {
	reject := func(reason string) DispatchResult { return DispatchResult{"rejected", reason} }
	unknown := func(reason string) DispatchResult { return DispatchResult{"unknown", reason} }
	m := r.mgr
	if cmd.Invalid || m == nil || (runtime.GOOS != "darwin" && runtime.GOOS != "linux") {
		return reject("invalid_takeover")
	}
	if msg.AdmissionTicket() == nil {
		return reject("authorization_changed")
	}
	ticket := *msg.AdmissionTicket()
	msg.SetAdmissionTicket(&ticket)
	var lease *im.BindingLease
	if ticket.Gate != nil {
		lease, _, _ = ticket.Gate.Snapshot()
	}
	ctx, cancel := ingressTakeoverContext(parent, lease, m.shutdownSignal())
	defer cancel()
	releaseGate, err := r.lockIngressTakeover(ctx, ticket, lease)
	if err != nil {
		return reject("authorization_changed")
	}
	defer func() { releaseGate() }()
	ws, err := r.getConfig().ResolveWorkspace(msg.IMType, msg.ChatID)
	if err != nil || ws == nil {
		return reject("chat_unbound")
	}
	p := m.GetProcessForKey(key)
	record, exists, err := m.transfers.Get(key)
	if err != nil {
		return reject("transfer_storage_unavailable")
	}
	storedRecord, storedExists := record, exists
	// A status for the exact incoming transfer may finish a target that
	// appeared after the request was captured, including during startup.
	incomingStatus := cmd.Action == "status" && exists && record.Direction == "incoming" && target != nil && target.TransferID == record.Status.TransferID
	if !incomingStatus {
		if target != nil && target.RuntimeID != "" {
			if p == nil {
				return reject("control_target_expired")
			}
			identity := p.InputReceiptIdentity()
			if identity.RuntimeID != target.RuntimeID || identity.SessionEpoch != target.SessionEpoch {
				return reject("control_target_expired")
			}
		} else if p != nil && ingressTakeoverProcessActive(p) {
			return reject("control_target_expired")
		}
	}
	localPreparation := false
	if p != nil && (!exists || cmd.Action == "status" && record.activated()) {
		state := p.State()
		if record.observesLocalSource(state.Transfer, state.BindingInstanceID) {
			record = sessionTransfer{Status: *state.Transfer, Direction: "outgoing", BindingInstanceID: state.BindingInstanceID}
			exists = true
			localPreparation = true
		}
	}
	if cmd.Action == "status" {
		if !exists {
			if target != nil && target.TransferID != "" {
				return reject("control_target_expired")
			}
			r.enqueueIngressReply(msg, "No pending transfer for this binding.")
			return DispatchResult{"completed", ""}
		}
		if target == nil || target.TransferID == "" || target.TransferID != record.Status.TransferID {
			return reject("control_target_expired")
		}
	} else {
		if cmd.Action != "start" || cmd.SessionID == "" {
			return reject("invalid_takeover")
		}
		if target != nil && (exists && target.TransferID != record.Status.TransferID || !exists && target.TransferID != "") {
			return reject("control_target_expired")
		}
		guard, guardErr := m.takeoverGuardLocked(key, p)
		if guardErr != nil {
			return reject("transfer_storage_unavailable")
		}
		if (guard.verdict == takeoverGuardFree || guard.record.activated()) && takeoverAlreadyRunning(p, cmd.SessionID) {
			r.enqueueIngressReply(msg, takeoverAlreadyRunningText)
			return DispatchResult{"completed", ""}
		}
		// Settle a guard the gateway can resolve itself, then decide this same
		// request once more: a source that saved the session releases it next,
		// and only the source knows whether an incoming transfer finished.
		if !refreshed && (guard.verdict == takeoverGuardSettling || guard.verdict == takeoverGuardQuery) {
			releaseGate()
			releaseGate = func() {}
			if guard.verdict == takeoverGuardSettling {
				m.waitTakeoverGuardSettled(ctx, key)
			} else {
				r.dispatchIngressTakeoverStep(parent, msg, key, im.IMCommand{Type: "takeover", Action: "status"}, &im.IngressControlTarget{TransferID: guard.record.Status.TransferID}, true, observerDeadline)
			}
			if ctx.Err() != nil {
				return reject("authorization_changed")
			}
			return r.dispatchIngressTakeoverStep(parent, msg, key, cmd, r.takeoverRefreshTarget(key), true, observerDeadline, recordIDs...)
		}
		if guard.verdict != takeoverGuardFree && guard.verdict != takeoverGuardReplace {
			return reject("transfer_busy")
		}
		// Like /resume, takeover replaces the chat's idle process. A busy turn
		// or unconfirmed input on that process still refuses it, unless it is
		// the local side of the transfer this takeover replaces.
		if err = takeoverPrecheckError(guard, p); err != nil {
			return reject(sessionChangeRejectReason(err))
		}
		if !m.gatewayManagedSupported() {
			return reject("takeover_unsupported")
		}
		req := takeoverRequest{Action: transferStatePreflight, TransferID: "transfer-" + rand.Text(), SessionID: cmd.SessionID, TargetInstanceID: "binding-" + rand.Text(), Workspace: ws.Path, WorkDir: ws.Path, StateDir: config.Expand(m.Config().ChordStateDir)}
		releaseGate()
		releaseGate = func() {}
		wait, cancel := context.WithTimeout(ctx, 10*time.Second)
		status, cliErr := m.runTransferCLI(wait, req)
		cancel()
		if cliErr != nil {
			// A takeover that completed while this one was checked already runs
			// the session here; Chord then reports this chat as its owner.
			if unlock, e := r.lockIngressTakeover(ctx, ticket, lease); e == nil {
				current := m.GetProcessForKey(key)
				latest, getErr := m.takeoverGuardLocked(key, current)
				alreadyRunning := getErr == nil && (latest.verdict == takeoverGuardFree || latest.record.activated()) && takeoverAlreadyRunning(current, cmd.SessionID)
				unlock()
				if alreadyRunning {
					r.enqueueIngressReply(msg, takeoverAlreadyRunningText)
					return DispatchResult{"completed", ""}
				}
			}
			return reject(takeoverPreflightReason(status))
		}
		if status.State != transferStatePreflight || status.Workspace == "" || status.SourceRuntimeID == "" || status.TransferID != req.TransferID || status.SessionID != req.SessionID || status.TargetKind != "gateway" || status.TargetInstanceID != req.TargetInstanceID {
			return reject("takeover_preflight_identity_mismatch")
		}
		unlock, e := r.lockIngressTakeover(ctx, ticket, lease)
		if e != nil {
			return reject("authorization_changed")
		}
		releaseGate = unlock
		revision, finish, e := r.beginIngressRouteChangeWithRevision(ctx, ticket.Identity, "")
		if e != nil {
			return reject("undelivered_inputs")
		}
		settle := r.newTakeoverRouteSettle(key, finish)
		r.setTakeoverRouteOwner(key, revision, req.TransferID)
		observerOwnsRoute := false
		defer func() {
			if !observerOwnsRoute {
				r.clearTakeoverRouteOwner(key, revision, req.TransferID)
			}
		}()
		// The barrier is raised from here on. Settlement opens it only after the
		// transfer guard is durably gone or activated; pending transfers retain
		// the barrier for an explicit status retry.
		defer func() {
			if settle.call() != nil && result.Reason != "route_change_incomplete" {
				result = unknown("route_change_incomplete")
			}
		}()
		// Capture and persist the exact source identity before the mutating request.
		status.State = "waiting_source"
		guardID := ""
		if guard.exists {
			guardID = guard.record.Status.TransferID
		}
		record = sessionTransfer{Status: status, Direction: "incoming"}
		m.lifecycleGate.RLock()
		release := m.acquireKeyLock(key)
		current := m.GetProcessForKey(key)
		// A guard that ended while the source was checked leaves the binding
		// free. A different or unfinished guard means the binding changed after
		// the preflight validated it.
		latest, latestErr := m.takeoverGuardLocked(key, current)
		guardBlocks := latestErr != nil || latest.exists && latest.record.Status.TransferID != guardID ||
			latest.verdict != takeoverGuardFree && latest.verdict != takeoverGuardReplace
		if m.shuttingDown.Load() || guardBlocks || current != p {
			release()
			m.lifecycleGate.RUnlock()
			if settle.call() != nil {
				return unknown("route_change_incomplete")
			}
			return reject("control_target_expired")
		}
		if err = m.stopProcessForTakeoverLocked(key, current, takeoverAbandonsProcess(latest, current)); err != nil {
			release()
			m.lifecycleGate.RUnlock()
			if settle.call() != nil {
				return unknown("route_change_incomplete")
			}
			return reject(sessionChangeRejectReason(err))
		}
		// Reserve following before the guard exists, so the resumer never starts
		// a second observer for this transfer.
		followRelease, _ := r.claimTakeoverFollow(key, req.TransferID)
		defer func() {
			if followRelease != nil {
				followRelease()
			}
		}()
		if latest.stored {
			err = m.transfers.replace(key, record, latest.storedID)
		} else {
			err = m.transfers.update(key, &record, "")
		}
		release()
		m.lifecycleGate.RUnlock()
		if err != nil {
			return unknown("transfer_guard_commit_unknown")
		}
		if len(recordIDs) > 0 {
			err = r.ingressStore.UpdateRecord(ctx, recordIDs[0], []im.IngressState{im.IngressReceived}, func(rec *IngressRecord) error {
				rec.ControlTarget = &im.IngressControlTarget{TransferID: req.TransferID}
				return nil
			})
			if err != nil {
				return unknown("transfer_status_commit_unknown")
			}
		}
		r.stopReminder(key)
		// Every outcome a later status query can still change is handed to an
		// observer that follows the transfer until it settles. The wait budget
		// only bounds how long this request waits before it replies.
		handoff := func(record sessionTransfer, res DispatchResult) DispatchResult {
			waitExpiredNotified := false
			if !observerDeadline.IsZero() && !time.Now().Before(observerDeadline) {
				record.Status.WaitExpired = true
				r.enqueueIngressReply(msg, formatTransferStatus(record.Status))
				waitExpiredNotified = true
			}
			next := settle.transfer()
			observedRevision := ""
			if next != nil || record.activated() {
				observedRevision = revision
				observerOwnsRoute = true
			}
			releaseFollow := followRelease
			followRelease = nil
			observe := func(parent context.Context) {
				r.observeIngressTakeover(parent, msg, lease, key, ws.Path, observedRevision, record, observerDeadline, waitExpiredNotified, next, releaseFollow)
			}
			if r.ingress != nil {
				// Close cancels parent and waits for the observer to settle
				// before closing its store.
				if !r.ingress.goObserver(observe) {
					releaseFollow()
					if next.call() != nil {
						return unknown("route_change_incomplete")
					}
				}
			} else {
				go observe(parent)
			}
			return res
		}
		status, cliErr = r.queryIngressTakeover(ctx, ws.Path, record, "start")
		if ctx.Err() != nil || !r.ingressTakeoverAuthorized(ticket, lease) {
			return unknown("takeover_outcome_unknown")
		}
		var statusMatches bool
		if status.TransferID != "" {
			status, statusMatches = normalizeTakeoverStatus(record.Status, status)
		}
		if !statusMatches {
			return handoff(record, unknown("takeover_receipt_identity_mismatch"))
		}
		// A zero wait budget never waits for target startup; the observer
		// restores the released session.
		if cmd.Timeout != nil && *cmd.Timeout == 0 && status.State == "released" && cliErr == nil {
			record.Status = status
			if err := m.persistObservedTransfer(key, record, false); err != nil {
				return unknown("transfer_status_commit_unknown")
			}
			r.enqueueIngressReply(msg, formatTransferStatus(status))
			return handoff(record, DispatchResult{"submitted", "transfer_pending"})
		}
		applyCtx := ctx
		if cmd.Timeout != nil && *cmd.Timeout > 0 && status.State == "released" {
			var stop context.CancelFunc
			applyCtx, stop = context.WithDeadline(ctx, observerDeadline)
			defer stop()
		}
		result = r.applyIngressTakeoverStatus(applyCtx, msg, key, record, status, cliErr, false, settle, "", false, observerDeadline)
		record.Status = status
		if latest, ok, getErr := m.transfers.Get(key); getErr == nil && ok && sameTransferIdentity(record.Status, latest.Status) {
			record = latest
		}
		if record.activated() && settle != nil && (!settle.settled() || result.State == im.IngressUnknown) {
			return handoff(record, result)
		}
		switch {
		case result.State == im.IngressRejected || !takeoverNeedsFollow(record):
			return result
		case result.State == im.IngressCompleted && !ingressTakeoverPending(status.State):
			return result
		case result.State == im.IngressCompleted:
			return handoff(record, DispatchResult{"submitted", "transfer_pending"})
		}
		return handoff(record, result)
	}
	// Status is a query unless it must finish a previously released restoration.
	if record.activated() {
		finish, e := r.beginIngressRecoveryChange(ctx, ticket.Identity, record.Status.TransferID)
		if e != nil {
			return reject("undelivered_inputs")
		}
		return r.restoreIngressTakeover(ctx, msg, key, record, r.newTakeoverRouteSettle(key, finish), observerDeadline)
	}
	if record.Direction == "incoming" && (record.Status.State == "released" || record.Status.State == "restoring") {
		if err := r.resolveIngressTakeoverUnknown(ctx, msg, record.Status.TransferID, im.IngressSubmitted); err != nil {
			return unknown("transfer_status_commit_unknown")
		}
		finish, e := r.beginIngressRecoveryChange(ctx, ticket.Identity, record.Status.TransferID)
		if e != nil {
			r.enqueueIngressReply(msg, formatTransferRecordStatus(record))
			return reject("undelivered_inputs")
		}
		return r.restoreIngressTakeover(ctx, msg, key, record, r.newTakeoverRouteSettle(key, finish), observerDeadline)
	}
	routeRevision, routePhase := "", ""
	routeExists := false
	if r.ingressStore != nil {
		route, routeErr := r.ingressStore.GetRoute(ticket.Identity)
		switch {
		case routeErr == nil:
			routeRevision, routePhase, routeExists = route.Revision, route.Phase, true
		case errors.Is(routeErr, errIngressMissing):
		default:
			return unknown("transfer_status_commit_unknown")
		}
	}
	releaseForQuery := routeExists && routePhase == "changing"
	var querySettle *routeChangeSettle
	// An incoming transfer waiting on its source, or one that a status query
	// resolves into a diagnostic state, owns the barrier during the query. Any
	// other guard keeps routeMayOpen false, so the barrier would leave the
	// route changing with no settle path; keep those queries serialized on the
	// gate instead. A changing route keeps its current owner unless the result
	// is diagnostic and no start observer still owns its revision.
	if routeExists && routePhase == "active" && record.Direction == "incoming" && ingressTakeoverPending(record.Status.State) {
		if revision, finish, changeErr := r.beginIngressRouteChangeWithRevision(ctx, ticket.Identity, ""); changeErr == nil {
			routeRevision, routePhase = revision, "changing"
			querySettle = r.newTakeoverStatusQuerySettle(key, finish)
			releaseForQuery = true
			defer func() {
				if querySettle.call() != nil && result.Reason != "route_change_incomplete" {
					result = unknown("route_change_incomplete")
				}
			}()
		}
	}
	if releaseForQuery {
		// Keep a changing route as the admission barrier while the read-only
		// source query runs without holding the chat operation gate.
		releaseGate()
		releaseGate = func() {}
	}
	status, cliErr := r.queryIngressTakeover(ctx, ws.Path, record, "status")
	if releaseForQuery {
		unlock, lockErr := r.lockIngressTakeover(ctx, ticket, lease)
		if lockErr != nil {
			return reject("authorization_changed")
		}
		releaseGate = unlock
	}
	currentRecord, currentExists, getErr := m.transfers.Get(key)
	if getErr != nil {
		return unknown("transfer_status_commit_unknown")
	}
	if currentExists != storedExists || currentExists && !reflect.DeepEqual(currentRecord, storedRecord) {
		return reject("control_target_expired")
	}
	if r.ingressStore != nil {
		currentRoute, routeErr := r.ingressStore.GetRoute(ticket.Identity)
		if routeExists && (routeErr != nil || currentRoute.Revision != routeRevision) ||
			!routeExists && !errors.Is(routeErr, errIngressMissing) {
			return reject("control_target_expired")
		}
	}
	if ctx.Err() != nil || !r.ingressTakeoverAuthorized(ticket, lease) {
		return reject("authorization_changed")
	}
	if status.TransferID == "" {
		r.enqueueIngressReply(msg, formatTransferRecordStatus(record)+"\nSource status is unavailable. Showing the last locally recorded state.")
		return DispatchResult{"completed", ""}
	}
	var statusMatches bool
	status, statusMatches = normalizeTakeoverStatus(record.Status, status)
	if !statusMatches {
		r.enqueueIngressReply(msg, formatTransferRecordStatus(record)+"\nSource status did not match this transfer. Showing the last locally recorded state.")
		return DispatchResult{"completed", ""}
	}
	settle := querySettle
	if querySettle != nil && record.Direction == "incoming" && cliErr == nil &&
		(ingressTakeoverPending(status.State) || status.State == "released") {
		if err := r.resolveIngressTakeoverUnknown(ctx, msg, status.TransferID, im.IngressSubmitted); err != nil {
			return unknown("transfer_status_commit_unknown")
		}
	}
	if settle == nil && status.State == transferStatePrepareFailed && record.Direction == "incoming" && routeExists && routePhase == "changing" {
		finish, e := r.beginIngressRecoveryChange(ctx, ticket.Identity, status.TransferID)
		if e != nil {
			return reject("undelivered_inputs")
		}
		settle = r.newTakeoverRouteSettle(key, finish)
	}
	if settle == nil && ingressTakeoverDiagnostic(status.State) && record.Direction == "incoming" &&
		(ingressTakeoverPending(record.Status.State) || ingressTakeoverDiagnostic(record.Status.State)) &&
		routeExists && routePhase == "changing" &&
		!r.takeoverRouteOwned(key, routeRevision, status.TransferID) {
		// A live start/observer owner keeps the current revision to continue
		// checking the source. Take over an orphaned diagnostic barrier.
		finish, e := r.beginIngressRecoveryChange(ctx, ticket.Identity, status.TransferID)
		if e != nil {
			return reject("undelivered_inputs")
		}
		settle = r.newTakeoverStatusQuerySettle(key, finish)
		defer func() {
			if settle.call() != nil && result.Reason != "route_change_incomplete" {
				result = unknown("route_change_incomplete")
			}
		}()
	}
	// The CLI also returns an error for a valid diagnostic snapshot with an
	// error code. Only a successful source receipt can trigger restoration.
	if !ingressTakeoverDiagnostic(status.State) && status.State != transferStatePrepareFailed && (cliErr != nil || !ingressTakeoverPending(status.State) && status.State != "released") {
		r.enqueueIngressReply(msg, formatTransferRecordStatus(record)+"\nSource status could not be confirmed. Showing the last locally recorded state.")
		return DispatchResult{"completed", ""}
	}
	return r.applyIngressTakeoverStatus(ctx, msg, key, record, status, cliErr, localPreparation, settle, "", true, time.Time{})
}

func (r *NotificationRouter) queryIngressTakeover(ctx context.Context, workDir string, record sessionTransfer, action string) (TransferStatus, error) {
	req := takeoverRequest{Action: action, TransferID: record.Status.TransferID, SessionID: record.Status.SessionID, TargetInstanceID: gatewayTargetInstance(record), Workspace: record.Status.Workspace, WorkDir: workDir, StateDir: config.Expand(r.mgr.Config().ChordStateDir)}
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return r.mgr.runTransferCLI(wait, req)
}

func (r *NotificationRouter) applyIngressTakeoverStatus(ctx context.Context, msg im.IncomingMessage, key string, record sessionTransfer, status TransferStatus, cliErr error, localPreparation bool, settle *routeChangeSettle, lastText string, readOnly bool, observerDeadline time.Time) DispatchResult {
	if record.Direction == "incoming" && status.State == "released" && cliErr != nil {
		return DispatchResult{"unknown", "takeover_outcome_unknown"}
	}
	record.Status = status
	if record.Direction == "outgoing" && status.State == transferStatePrepareFailed {
		if e := r.mgr.reopenUnfrozenSource(key, status); e != nil {
			return DispatchResult{"unknown", "source_reopen_unconfirmed"}
		}
	} else {
		if e := r.mgr.persistObservedTransfer(key, record, localPreparation); e != nil {
			return DispatchResult{"unknown", "transfer_status_commit_unknown"}
		}
	}
	if settle == nil && record.Direction == "incoming" && cliErr == nil && (ingressTakeoverPending(status.State) || status.State == "released") {
		if e := r.resolveIngressTakeoverUnknown(ctx, msg, status.TransferID, im.IngressSubmitted); e != nil {
			return DispatchResult{"unknown", "transfer_status_commit_unknown"}
		}
	}
	if text := formatTransferRecordStatus(record); text != lastText {
		r.enqueueIngressReply(msg, text)
	}
	if status.State == transferStatePrepareFailed {
		if record.Direction == "incoming" {
			if e := r.mgr.transfers.update(key, nil, status.TransferID); e != nil {
				return DispatchResult{"unknown", "transfer_guard_clear_failed"}
			}
		}
		if settle.call() != nil {
			return DispatchResult{"unknown", "route_change_incomplete"}
		}
		return DispatchResult{"rejected", "takeover_not_accepted"}
	}
	if cliErr != nil || ingressTakeoverDiagnostic(status.State) {
		if readOnly {
			return DispatchResult{"completed", ""}
		}
		return DispatchResult{"unknown", "takeover_outcome_unknown"}
	}
	if record.Direction == "incoming" && status.State == "released" {
		if settle != nil && r.ingressTakeoverHasPendingEvidence(msg.AdmissionTicket().Identity, status.TransferID) {
			return DispatchResult{"rejected", "undelivered_inputs"}
		}
		next := settle
		if next == nil {
			finish, e := r.beginIngressRecoveryChange(ctx, msg.AdmissionTicket().Identity, status.TransferID)
			if e != nil {
				return DispatchResult{"rejected", "undelivered_inputs"}
			}
			next = r.newTakeoverRouteSettle(key, finish)
		}
		return r.restoreIngressTakeover(ctx, msg, key, record, next, observerDeadline)
	}
	if record.Direction == "incoming" && !ingressTakeoverPending(status.State) {
		return DispatchResult{"unknown", "takeover_outcome_unknown"}
	}
	return DispatchResult{"completed", ""}
}

func (r *NotificationRouter) newTakeoverRouteSettle(key string, finish func() error) *routeChangeSettle {
	if finish == nil {
		return nil
	}
	return newRouteChangeSettle(func() error {
		if r.mgr == nil || r.mgr.transfers == nil || !r.mgr.transfers.routeMayOpen(key) {
			return nil
		}
		return finish()
	})
}

func (r *NotificationRouter) newTakeoverStatusQuerySettle(key string, finish func() error) *routeChangeSettle {
	if finish == nil {
		return nil
	}
	return newRouteChangeSettle(func() error {
		if r.mgr == nil || r.mgr.transfers == nil {
			return nil
		}
		if !r.mgr.transfers.routeMayOpen(key) {
			record, ok, err := r.mgr.transfers.Get(key)
			if err != nil || !ok || record.Direction != "incoming" || !ingressTakeoverDiagnostic(record.Status.State) {
				return nil
			}
		}
		return finish()
	})
}

func ingressTakeoverPending(state string) bool {
	switch state {
	case "waiting_source", "preparing", "draining", "saving", "saved", "occupied":
		return true
	default:
		return false
	}
}

func ingressTakeoverDiagnostic(state string) bool {
	return state == "save_failed" || state == "status_unknown" || state == "restore_failed"
}

func (r *NotificationRouter) ingressTakeoverHasPendingEvidence(id im.ChatIdentity, transferID string) bool {
	if r.ingress != nil {
		r.ingress.mu.Lock()
		blocked := r.ingress.routeBlockedLocked(id)
		r.ingress.mu.Unlock()
		if blocked {
			return true
		}
	}
	if r.ingressStore == nil {
		return false
	}
	digest, _, _, err := r.ingressRouteIdentity(id)
	if err != nil {
		return true
	}
	records := r.ingressStore.ListRoutePendingMetadata(id)
	for _, record := range records {
		if (record.State == im.IngressUnknown || record.State == im.IngressDispatching) &&
			!(ingressTakeoverControlFor(record, transferID) && record.AuthorizationDigest == digest) ||
			record.Kind == "task" && record.State == im.IngressReceived {
			return true
		}
	}
	return false
}

func ingressTakeoverControlFor(record IngressRecord, transferID string) bool {
	return transferID != "" && record.Kind == "control" && record.ControlTarget != nil && record.ControlTarget.TransferID == transferID
}

func ingressUnknownTakeover(rec IngressRecord, transferID string) bool {
	return transferID != "" && rec.Kind == "control" && rec.State == im.IngressUnknown && rec.ControlTarget != nil && rec.ControlTarget.TransferID == transferID &&
		(rec.Reason == "takeover_receipt_identity_mismatch" || rec.Reason == "takeover_outcome_unknown" || rec.Reason == "target_restore_unconfirmed" || rec.Reason == "target_activation_unconfirmed" || rec.Reason == "transfer_status_commit_unknown" || rec.Reason == "route_change_incomplete")
}

func ingressUnknownTakeoverActivation(rec IngressRecord, transferID string) bool {
	return ingressUnknownTakeover(rec, transferID) && (rec.Reason == "target_activation_unconfirmed" || rec.Reason == "target_restore_unconfirmed" || rec.Reason == "route_change_incomplete")
}

func (s *IngressService) canRecoverIngressTakeover(rec IngressRecord, transferID string, records []IngressRecord) bool {
	s.mu.Lock()
	blocked := s.routeBlockedLocked(rec.Identity())
	s.mu.Unlock()
	if blocked {
		return false
	}
	matched := false
	for _, other := range records {
		if other.State == im.IngressUnknown {
			if !ingressUnknownTakeover(other, transferID) || other.AuthorizationDigest != rec.AuthorizationDigest {
				return false
			}
			matched = true
		}
	}
	return matched
}

func (r *NotificationRouter) resolveIngressTakeoverUnknown(ctx context.Context, msg im.IncomingMessage, transferID string, outcome im.IngressState) error {
	if r.ingressStore == nil {
		return nil
	}
	id := msg.AdmissionTicket().Identity
	digest, _, _, err := r.ingressRouteIdentity(id)
	if err != nil {
		return err
	}
	for _, rec := range r.ingressStore.ListRoutePendingMetadata(id) {
		if !ingressUnknownTakeover(rec, transferID) || rec.AuthorizationDigest != digest {
			continue
		}
		state, reason := im.IngressSubmitted, "transfer_confirmed"
		if ingressUnknownTakeoverActivation(rec, transferID) {
			switch outcome {
			case im.IngressCompleted:
				state, reason = outcome, "target_activation_confirmed"
			case im.IngressQuarantined:
				state, reason = outcome, "transfer_replaced"
			default:
				continue
			}
		} else if outcome == im.IngressQuarantined {
			state, reason = outcome, "transfer_replaced"
		}
		if err := r.ingressStore.UpdateRecord(ctx, rec.RecordID, []im.IngressState{im.IngressUnknown}, func(rec *IngressRecord) error {
			rec.State, rec.Reason = state, reason
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func ingressTakeoverContext(parent context.Context, lease *im.BindingLease, shutdown <-chan struct{}) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	var leaseDone <-chan struct{}
	if lease != nil {
		leaseDone = lease.Context().Done()
	}
	go func() {
		select {
		case <-leaseDone:
			cancel()
		case <-shutdown:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

func (r *NotificationRouter) ingressTakeoverAuthorized(ticket im.AdmissionTicket, lease *im.BindingLease) bool {
	if r.mgr.shuttingDown.Load() {
		return false
	}
	if ticket.Gate == nil {
		return r.admission == nil
	}
	current, generation, phase := ticket.Gate.Snapshot()
	return phase == "active" && current != nil && current == lease && lease.Context().Err() == nil &&
		generation == ticket.BindingGeneration && r.admission != nil && r.admission.Valid(ticket)
}

func (r *NotificationRouter) lockIngressTakeover(ctx context.Context, ticket im.AdmissionTicket, lease *im.BindingLease) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	unlock := func() {}
	if ticket.Gate != nil {
		if err := lockIngressMutex(ctx, &ticket.Gate.OpMu); err != nil {
			return nil, err
		}
		unlock = ticket.Gate.OpMu.Unlock
	}
	if !r.ingressTakeoverAuthorized(ticket, lease) {
		unlock()
		return nil, im.ErrPairingDenied
	}
	return unlock, nil
}

// The observer never issues a mutating start. It owns the original route
// revision, lease and durable transfer, none of which can be recaptured. It
// follows the transfer until it settles: a wait budget only decides when the
// user hears that the transfer is still running, and a check that could not
// be confirmed is retried with backoff instead of ending observation. An
// empty revision follows a transfer without owning a route barrier.
func (r *NotificationRouter) observeIngressTakeover(parent context.Context, msg im.IncomingMessage, lease *im.BindingLease, key, workDir, revision string, record sessionTransfer, deadline time.Time, waitExpiredNotified bool, settle *routeChangeSettle, releaseFollow func()) {
	if releaseFollow != nil {
		defer releaseFollow()
	}
	ticket := *msg.AdmissionTicket()
	ctx, cancel := ingressTakeoverContext(parent, lease, r.mgr.shutdownSignal())
	defer cancel()
	current := func() bool {
		if revision != "" {
			route, err := r.ingressStore.GetRoute(ticket.Identity)
			owned := r.takeoverRouteOwned(key, revision, record.Status.TransferID)
			if err != nil || route.Revision != revision || route.Phase != "changing" && !(route.Phase == "active" && owned) {
				return false
			}
		}
		ws, err := r.getConfig().ResolveWorkspace(msg.IMType, msg.ChatID)
		if err != nil || ws == nil || ws.Path != workDir || key != (processKey{workspaceID: ws.ID, imType: msg.IMType, chatID: msg.ChatID}).String() {
			return false
		}
		latest, ok, err := r.mgr.transfers.Get(key)
		if err != nil || !ok || !sameTransferIdentity(record.Status, latest.Status) {
			return false
		}
		return takeoverNeedsFollow(latest) || revision != "" && r.takeoverRouteOwned(key, revision, record.Status.TransferID)
	}
	ownedRevision := revision
	defer func() {
		r.clearTakeoverRouteOwner(key, ownedRevision, record.Status.TransferID)
		if err := settle.call(); err != nil && !errors.Is(err, errIngressBlocked) {
			log.Warnf("could not settle takeover route key=%s transfer=%s: %v", key, record.Status.TransferID, err)
		}
	}()
	following := "\n" + takeoverFollowingText
	expired := !deadline.IsZero() && !time.Now().Before(deadline)
	last := formatTransferRecordStatus(record)
	notified := ""
	notify := func(text string) {
		if text != notified {
			notified = text
			r.enqueueIngressReply(msg, text)
		}
	}
	notifyWaitExpired := func() {
		if waitExpiredNotified || deadline.IsZero() || time.Now().Before(deadline) {
			return
		}
		unlock, err := r.lockIngressTakeover(ctx, ticket, lease)
		if err != nil {
			return
		}
		if current() {
			status := record.Status
			status.WaitExpired = true
			r.enqueueIngressReply(msg, formatTransferRecordStatus(sessionTransfer{Status: status, Interrupted: record.Interrupted}))
			waitExpiredNotified = true
		}
		unlock()
	}
	// check reports whether to keep following and whether this check failed.
	check := func() (bool, bool) {
		unlock, err := r.lockIngressTakeover(ctx, ticket, lease)
		if err != nil {
			return false, false
		}
		valid := current()
		latest, latestOK, latestErr := r.mgr.transfers.Get(key)
		if valid && latestErr == nil && latestOK && latest.activated() && (settle != nil || revision != "") {
			if settle != nil {
				if !r.mgr.transfers.routeMayOpen(key) {
					unlock()
					return true, true
				}
				if err := settle.call(); err != nil {
					unlock()
					return true, true
				}
			}
			if revision != "" {
				route, routeErr := r.ingressStore.GetRoute(ticket.Identity)
				if routeErr != nil || route.Revision != revision || route.Phase != "active" {
					unlock()
					return true, true
				}
			}
			if err := r.resolveIngressTakeoverUnknown(ctx, msg, latest.Status.TransferID, im.IngressCompleted); err != nil {
				unlock()
				return true, true
			}
			settle = nil
			r.clearTransferCards(key)
			r.enqueueIngressReply(msg, formatTransferRecordStatus(latest))
			r.clearTakeoverRouteOwner(key, ownedRevision, record.Status.TransferID)
			revision, ownedRevision = "", ""
			unlock()
			return false, false
		}
		unlock()
		if !valid {
			return false, false
		}
		// Only the read-only CLI query runs outside the admission gate. A
		// replacement can proceed while it is in flight.
		// Until the budget expires, a query ends with it, so the chat hears
		// on time that the transfer is still running.
		queryCtx := ctx
		if !expired {
			var stop context.CancelFunc
			queryCtx, stop = context.WithDeadline(ctx, deadline)
			defer stop()
		}
		status, cliErr := r.queryIngressTakeover(queryCtx, workDir, record, "status")
		unlock, err = r.lockIngressTakeover(ctx, ticket, lease)
		if err != nil {
			return false, false
		}
		defer unlock()
		if !current() {
			return false, false
		}
		if status.TransferID == "" {
			if errors.Is(queryCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
				return true, false
			}
			notify(last + "\nTransfer outcome could not be confirmed yet." + following)
			return true, true
		}
		var statusMatches bool
		status, statusMatches = normalizeTakeoverStatus(record.Status, status)
		if !statusMatches {
			// Another source claims this transfer; no later query can fix that.
			r.enqueueIngressReply(msg, last+"\nThe source no longer matches this transfer, so the binding stays blocked. Send "+r.ingressCommandHint(msg, "/new")+" or "+r.ingressCommandHint(msg, "/resume <id>")+" to continue here.")
			return false, false
		}
		// A confirmed receipt settles the unknown start this observer follows,
		// so restoration is not refused for that evidence.
		if cliErr == nil && (ingressTakeoverPending(status.State) || status.State == "released") {
			if err := r.resolveIngressTakeoverUnknown(ctx, msg, status.TransferID, im.IngressSubmitted); err != nil {
				return true, true
			}
		}
		// A follower without a barrier adopts one its previous owner left
		// behind, so settling the transfer also reopens the route.
		if settle == nil && revision == "" && r.ingressStore != nil {
			if route, routeErr := r.ingressStore.GetRoute(ticket.Identity); routeErr == nil && route.Phase == "changing" && !r.takeoverRouteHasOwner(key, route.Revision) {
				if adopted, finish, changeErr := r.beginIngressRouteChangeWithRevision(ctx, ticket.Identity, status.TransferID); changeErr == nil {
					settle = r.newTakeoverRouteSettle(key, finish)
					revision, ownedRevision = adopted, adopted
					r.setTakeoverRouteOwner(key, adopted, status.TransferID)
				}
			}
		}
		applyCtx := ctx
		var stop context.CancelFunc
		if !expired && !deadline.IsZero() {
			applyCtx, stop = context.WithDeadline(ctx, deadline)
		}
		result := r.applyIngressTakeoverStatus(applyCtx, msg, key, record, status, cliErr, false, settle, last, false, deadline)
		if stop != nil {
			stop()
		}
		record.Status = status
		last = formatTransferRecordStatus(record)
		if settle.settled() {
			// A restore attempt settles the barrier this observer owned. A
			// retry opens its own recovery change instead.
			settle = nil
			r.clearTakeoverRouteOwner(key, ownedRevision, record.Status.TransferID)
			revision, ownedRevision = "", ""
		}
		diagnostic := ingressTakeoverDiagnostic(status.State)
		// Only manual recovery ends observation of a diagnostic; Chord says no
		// later query can resolve it, and the status reply shows that.
		if diagnostic && status.RecoverableAction == transferActionManualRecovery {
			r.enqueueIngressReply(msg, "Chord reports that this transfer needs manual recovery. Send "+r.ingressCommandHint(msg, "/new")+" or "+r.ingressCommandHint(msg, "/resume <id>")+" to continue here.")
			return false, false
		}
		switch {
		case result.State == im.IngressUnknown:
			if !diagnostic {
				notify("Transfer outcome could not be confirmed yet." + following)
			}
			return true, true
		case result.Reason == "undelivered_inputs":
			notify("Undelivered inputs delay restoring the session; the gateway retries after they are delivered or expire.")
			return true, true
		}
		return result.State == im.IngressCompleted && ingressTakeoverPending(status.State), false
	}
	began := time.Now()
	delay := r.mgr.takeoverFollowBaseDelay()
	if expired {
		notifyWaitExpired()
	} else if !deadline.IsZero() {
		delay = min(delay, max(time.Until(deadline), 0))
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.followStop:
			return
		case <-timer.C:
		}
		more, failed := check()
		if !more {
			return
		}
		if !expired && !time.Now().Before(deadline) {
			expired = true
			notifyWaitExpired()
		}
		delay = takeoverFollowDelay(r.mgr.takeoverFollowBaseDelay(), delay, began, failed)
		if !expired && !deadline.IsZero() {
			delay = min(delay, max(time.Until(deadline), 0))
		}
		timer.Reset(delay)
	}
}

func (r *NotificationRouter) restoreIngressTakeover(ctx context.Context, msg im.IncomingMessage, key string, record sessionTransfer, settle *routeChangeSettle, observerDeadline time.Time) (result DispatchResult) {
	// Restoration failing must still settle the route, or the chat keeps
	// refusing every later task with route_changing.
	publishRouteAttempted := false
	defer func() {
		if publishRouteAttempted || settle == nil || record.activated() || !r.mgr.transfers.routeMayOpen(key) {
			return
		}
		if settle.call() != nil && result.Reason != "route_change_incomplete" {
			result = DispatchResult{"unknown", "route_change_incomplete"}
		}
	}()
	waitBudget := transferReadyTimeout
	if !observerDeadline.IsZero() && time.Now().Before(observerDeadline) {
		waitBudget = min(waitBudget, max(time.Until(observerDeadline), 0))
	}
	wait, cancel := context.WithTimeout(ctx, waitBudget)
	defer cancel()
	var publishRoute func() error
	if settle != nil {
		publishRoute = func() error {
			publishRouteAttempted = true
			return settle.call()
		}
	}
	p, err := r.mgr.restoreTransferredSession(wait, key, record, publishRoute)
	if err != nil {
		return DispatchResult{"unknown", "target_activation_unconfirmed"}
	}
	if err := r.resolveIngressTakeoverUnknown(ctx, msg, record.Status.TransferID, im.IngressCompleted); err != nil {
		return DispatchResult{"unknown", "transfer_status_commit_unknown"}
	}
	r.clearTransferCards(key)
	record.Status.State = transferStateActivated
	r.enqueueIngressReply(msg, formatPausedTargetStatus(record.Status, p.State()))
	return DispatchResult{"completed", ""}
}

func ingressTakeoverProcessActive(p *ChordProcess) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.stdin != nil || p.cmd != nil && p.cmd.Process != nil && !p.exited
}
