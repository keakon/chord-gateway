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

// routeChangeSettle makes the finish closure from beginIngressRouteChange
// idempotent and guarantees it runs exactly once. A pending transfer may
// intentionally leave its route in "changing" until activation is durable.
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

// call settles the change once and replays the same result afterwards, so an
// explicit finish followed by the deferred safety net is not reported twice.
func (s *routeChangeSettle) call() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.done {
		s.done = true
		s.err = s.finish()
	}
	return s.err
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
	return r.dispatchIngressTakeoverStep(parent, msg, key, cmd, target, false, recordIDs...)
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

func (r *NotificationRouter) dispatchIngressTakeoverStep(parent context.Context, msg im.IncomingMessage, key string, cmd im.IMCommand, target *im.IngressControlTarget, refreshed bool, recordIDs ...string) (result DispatchResult) {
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
				r.dispatchIngressTakeoverStep(parent, msg, key, im.IMCommand{Type: "takeover", Action: "status"}, &im.IngressControlTarget{TransferID: guard.record.Status.TransferID}, true)
			}
			if ctx.Err() != nil {
				return reject("authorization_changed")
			}
			return r.dispatchIngressTakeoverStep(parent, msg, key, cmd, r.takeoverRefreshTarget(key), true, recordIDs...)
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
		status, cliErr = r.queryIngressTakeover(ctx, ws.Path, record, "start")
		if ctx.Err() != nil || !r.ingressTakeoverAuthorized(ticket, lease) {
			return unknown("takeover_outcome_unknown")
		}
		if status.TransferID == "" {
			return unknown("takeover_receipt_identity_mismatch")
		}
		var statusMatches bool
		status, statusMatches = normalizeTakeoverStatus(record.Status, status)
		if !statusMatches {
			return unknown("takeover_receipt_identity_mismatch")
		}
		// A zero observation budget never waits for target startup. The
		// confirmed release is durable for the next explicit status.
		if cmd.Timeout != nil && *cmd.Timeout == 0 && status.State == "released" && cliErr == nil {
			record.Status = status
			if err := m.persistObservedTransfer(key, record, false); err != nil {
				return unknown("transfer_status_commit_unknown")
			}
			r.enqueueIngressReply(msg, formatTransferStatus(status))
			return DispatchResult{"submitted", "transfer_pending"}
		}
		if cmd.Timeout != nil && *cmd.Timeout > 0 && status.State == "released" {
			var stop context.CancelFunc
			ctx, stop = context.WithTimeout(ctx, *cmd.Timeout)
			defer stop()
		}
		result = r.applyIngressTakeoverStatus(ctx, msg, key, record, status, cliErr, false, settle, "", false)
		if cmd.Timeout != nil && status.State == "released" && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			status.WaitExpired = true
			r.enqueueIngressReply(msg, formatTransferStatus(status))
		}
		if result.State != im.IngressCompleted || !ingressTakeoverPending(status.State) {
			return result
		}
		if cmd.Timeout == nil || *cmd.Timeout > 0 {
			record.Status = status
			// Snapshot the budget; the observer outlives this dispatch.
			var deadline time.Time
			if cmd.Timeout != nil {
				deadline = time.Now().Add(*cmd.Timeout)
			}
			next := settle.transfer()
			observerOwnsRoute = true
			observe := func() { r.observeIngressTakeover(parent, msg, lease, key, ws.Path, revision, record, deadline, next) }
			if r.ingress != nil {
				// Started by an active dispatch worker. Close cancels parent and
				// waits for the observer to settle before closing its store.
				r.ingress.wg.Go(observe)
			} else {
				go observe()
			}
		} else if settle.call() != nil {
			return unknown("route_change_incomplete")
		}
		return DispatchResult{"submitted", "transfer_pending"}
	}
	// Status is a query unless it must finish a previously released restoration.
	if record.activated() {
		finish, e := r.beginIngressRecoveryChange(ctx, ticket.Identity, record.Status.TransferID)
		if e != nil {
			return reject("undelivered_inputs")
		}
		return r.restoreIngressTakeover(ctx, msg, key, record, r.newTakeoverRouteSettle(key, finish))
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
		return r.restoreIngressTakeover(ctx, msg, key, record, r.newTakeoverRouteSettle(key, finish))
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
	return r.applyIngressTakeoverStatus(ctx, msg, key, record, status, cliErr, localPreparation, settle, "", true)
}

func (r *NotificationRouter) queryIngressTakeover(ctx context.Context, workDir string, record sessionTransfer, action string) (TransferStatus, error) {
	req := takeoverRequest{Action: action, TransferID: record.Status.TransferID, SessionID: record.Status.SessionID, TargetInstanceID: gatewayTargetInstance(record), Workspace: record.Status.Workspace, WorkDir: workDir, StateDir: config.Expand(r.mgr.Config().ChordStateDir)}
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return r.mgr.runTransferCLI(wait, req)
}

func (r *NotificationRouter) applyIngressTakeoverStatus(ctx context.Context, msg im.IncomingMessage, key string, record sessionTransfer, status TransferStatus, cliErr error, localPreparation bool, settle *routeChangeSettle, lastText string, readOnly bool) DispatchResult {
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
		if settle != nil && r.ingressTakeoverHasPendingEvidence(msg.AdmissionTicket().Identity) {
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
		return r.restoreIngressTakeover(ctx, msg, key, record, next)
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

func (r *NotificationRouter) ingressTakeoverHasPendingEvidence(id im.ChatIdentity) bool {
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
	records := r.ingressStore.ListRoutePendingMetadata(id)
	for _, record := range records {
		if record.State == im.IngressUnknown || record.State == im.IngressDispatching ||
			record.Kind == "task" && record.State == im.IngressReceived {
			return true
		}
	}
	return false
}

func ingressUnknownTakeover(rec IngressRecord, transferID string) bool {
	return transferID != "" && rec.Kind == "control" && rec.State == im.IngressUnknown && rec.ControlTarget != nil && rec.ControlTarget.TransferID == transferID &&
		(rec.Reason == "takeover_receipt_identity_mismatch" || rec.Reason == "takeover_outcome_unknown" || rec.Reason == "target_restore_unconfirmed" || rec.Reason == "target_activation_unconfirmed" || rec.Reason == "transfer_status_commit_unknown")
}

func ingressUnknownTakeoverActivation(rec IngressRecord, transferID string) bool {
	return ingressUnknownTakeover(rec, transferID) && (rec.Reason == "target_activation_unconfirmed" || rec.Reason == "target_restore_unconfirmed")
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
// revision, lease and durable transfer, none of which can be recaptured.
func (r *NotificationRouter) observeIngressTakeover(parent context.Context, msg im.IncomingMessage, lease *im.BindingLease, key, workDir, revision string, record sessionTransfer, deadline time.Time, settle *routeChangeSettle) {
	ticket := *msg.AdmissionTicket()
	ctx, cancel := ingressTakeoverContext(parent, lease, r.mgr.shutdownSignal())
	defer cancel()
	wait := ctx
	if !deadline.IsZero() {
		var stop context.CancelFunc
		wait, stop = context.WithDeadline(ctx, deadline)
		defer stop()
	}
	current := func() bool {
		if revision != "" {
			route, err := r.ingressStore.GetRoute(ticket.Identity)
			if err != nil || route.Revision != revision || route.Phase != "changing" {
				return false
			}
		}
		ws, err := r.getConfig().ResolveWorkspace(msg.IMType, msg.ChatID)
		if err != nil || ws == nil || ws.Path != workDir || key != (processKey{workspaceID: ws.ID, imType: msg.IMType, chatID: msg.ChatID}).String() {
			return false
		}
		latest, ok, err := r.mgr.transfers.Get(key)
		return err == nil && ok && latest.Direction == "incoming" &&
			(ingressTakeoverPending(latest.Status.State) || ingressTakeoverDiagnostic(latest.Status.State)) &&
			sameTransferIdentity(record.Status, latest.Status)
	}
	defer func() {
		r.clearTakeoverRouteOwner(key, revision, record.Status.TransferID)
		if err := settle.call(); err != nil && !errors.Is(err, errIngressBlocked) {
			log.Warnf("could not settle takeover route key=%s transfer=%s: %v", key, record.Status.TransferID, err)
		}
	}()
	recovery := "\nUse " + r.ingressCommandHint(msg, "/takeover status") + " to check this transfer; do not resend start."
	last := formatTransferRecordStatus(record)
	check := func() bool {
		unlock, err := r.lockIngressTakeover(wait, ticket, lease)
		if err != nil {
			return false
		}
		valid := current()
		unlock()
		if !valid {
			return false
		}
		// Only the read-only CLI query runs outside the admission gate. A
		// replacement can proceed while it is in flight.
		status, cliErr := r.queryIngressTakeover(wait, workDir, record, "status")
		unlock, err = r.lockIngressTakeover(wait, ticket, lease)
		if err != nil {
			return false
		}
		defer unlock()
		if !current() {
			return false
		}
		if status.TransferID == "" {
			r.enqueueIngressReply(msg, last+"\nTransfer outcome could not be confirmed."+recovery)
			return false
		}
		var statusMatches bool
		status, statusMatches = normalizeTakeoverStatus(record.Status, status)
		if !statusMatches {
			r.enqueueIngressReply(msg, last+"\nTransfer outcome could not be confirmed."+recovery)
			return false
		}
		// Recheck the route's current input evidence before restoration,
		// including unknown controls recorded since the observer started.
		result := r.applyIngressTakeoverStatus(wait, msg, key, record, status, cliErr, false, settle, last, false)
		record.Status = status
		last = formatTransferRecordStatus(record)
		// A later query may still settle a diagnostic, so observation goes on,
		// except when Chord says only manual recovery can. Stopping clears the
		// route owner, so an explicit status query can release the barrier.
		diagnostic := ingressTakeoverDiagnostic(status.State)
		terminal := diagnostic && status.RecoverableAction == transferActionManualRecovery
		switch {
		case result.State == im.IngressUnknown && status.State == "released" && errors.Is(wait.Err(), context.DeadlineExceeded) && ctx.Err() == nil:
			status.WaitExpired = true
			record.Status = status
			r.enqueueIngressReply(msg, formatTransferRecordStatus(record))
		case result.State == im.IngressUnknown && wait.Err() == nil:
			if !diagnostic || terminal || result.Reason != "takeover_outcome_unknown" {
				r.enqueueIngressReply(msg, "Transfer outcome could not be confirmed."+recovery)
			}
		case result.Reason == "undelivered_inputs":
			r.enqueueIngressReply(msg, "Undelivered inputs block restoration. Inspect the local inbox first."+recovery)
		}
		return result.State == im.IngressCompleted && ingressTakeoverPending(status.State) ||
			result.State == im.IngressUnknown && diagnostic && !terminal
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for wait.Err() == nil {
		select {
		case <-wait.Done():
		case <-ticker.C:
			if check() {
				continue
			}
		}
		break
	}
	if errors.Is(wait.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		// Do not tell a replacement binding that its predecessor timed out.
		cleanup, stop := context.WithTimeout(ctx, 2*time.Second)
		defer stop()
		unlock, err := r.lockIngressTakeover(cleanup, ticket, lease)
		if err == nil {
			defer unlock()
			if current() {
				if settle.call() == nil {
					record.Status.WaitExpired = true
					r.enqueueIngressReply(msg, formatTransferRecordStatus(record))
				}
			}
		}
	}
}

func (r *NotificationRouter) restoreIngressTakeover(ctx context.Context, msg im.IncomingMessage, key string, record sessionTransfer, settle *routeChangeSettle) (result DispatchResult) {
	// Restoration failing must still settle the route, or the chat keeps
	// refusing every later task with route_changing.
	defer func() {
		if settle.call() != nil && result.Reason != "route_change_incomplete" {
			result = DispatchResult{"unknown", "route_change_incomplete"}
		}
	}()
	wait, cancel := context.WithTimeout(ctx, transferReadyTimeout)
	defer cancel()
	var publishRoute func() error
	if settle != nil {
		publishRoute = settle.call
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
